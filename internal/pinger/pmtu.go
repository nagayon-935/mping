package pinger

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"syscall"
	"time"

	"github.com/nagayon-935/mping/internal/stats"
	"golang.org/x/net/icmp"
	"golang.org/x/net/ipv4"
)

const (
	icmpEchoHeaderLen    = 8
	ipv4EchoOverhead     = ipv4.HeaderLen + icmpEchoHeaderLen
	pmtuDiscoveryTimeout = 3 * time.Second
	pmtuSourceProbe      = "probe"
	pmtuStatusProbed     = "probed"
	// pmtuRechecks is how many more times an unexplained failure that limits
	// the IPv4 result is probed.
	pmtuRechecks = 2
)

// PathMTUResult separates an IP packet's MTU from its ICMP payload budget.
// An OS estimate is confirmed only by an unfragmented echo of that size.
type PathMTUResult = stats.PathMTUInfo

// DiscoverPathMTU uses kernel PMTUD for IPv6 and the DF binary search for IPv4.
func (p *Pinger) DiscoverPathMTU(ctx context.Context, dest string, start, minPayload int, logf func(string)) (PathMTUResult, error) {
	dst, err := p.resolveIPAddrContext(ctx, "ip", dest)
	if err != nil {
		return PathMTUResult{}, err
	}
	if dst.IP.To4() != nil {
		payload, hop, err := p.discoverIPv4MaxPayload(ctx, dst, start, minPayload, logf)
		if err != nil {
			return PathMTUResult{}, err
		}
		return PathMTUResult{IP: dst.String(), MTU: payload + ipv4EchoOverhead, Payload: payload, Source: pmtuSourceProbe, Status: pmtuStatusProbed, BottleneckIP: hop}, nil
	}
	ctx, cancel := p.lookupContext(ctx, pmtuDiscoveryTimeout)
	defer cancel()
	c, err := openIPv6PMTUSocket(ctx, p, dst)
	if err != nil {
		return PathMTUResult{}, err
	}
	defer func() { _ = c.Close() }()
	defer closeOnCancel(ctx, func() { _ = c.Close() })()
	return p.discoverIPv6PathMTU(ctx, c, dst, logf)
}

// errPMTUNoReply means the baseline echo did not confirm a reachable path.
var errPMTUNoReply = errors.New("PMTU baseline received no echo reply")

// canSendPayloadFn is a variable holding canSendPayload to allow overriding in tests.
var canSendPayloadFn = func(ctx context.Context, p *Pinger, dst *net.IPAddr, payloadLen, id int) (bool, string, error) {
	return p.canSendPayload(ctx, dst, payloadLen, id)
}

// pmtuRawConn is the subset of *ipv4.RawConn that canSendPayload uses.
type pmtuRawConn interface {
	WriteTo(h *ipv4.Header, p []byte, cm *ipv4.ControlMessage) error
	SetReadDeadline(t time.Time) error
	ReadFrom(b []byte) (*ipv4.Header, []byte, *ipv4.ControlMessage, error)
}

// newRawConnFn wraps canSendPayload's socket for header-included writes; a
// variable so tests can substitute a fake, since a real one needs a raw socket.
var newRawConnFn = func(c net.PacketConn) (pmtuRawConn, error) {
	rc, err := ipv4.NewRawConn(c)
	if err != nil {
		return nil, err
	}
	return rc, nil
}

// Use the already selected destination throughout the IPv4 search. In
// particular, never perform a second DNS lookup after deciding the family.
func (p *Pinger) discoverIPv4MaxPayload(ctx context.Context, dstAddr *net.IPAddr, start, minPayload int, logf func(string)) (int, string, error) {
	if start <= 0 {
		return 0, "", fmt.Errorf("start MTU must be > 0")
	}
	low := max(minPayload, 0)
	if low > start {
		low = start
	}
	if err := ctx.Err(); err != nil {
		return 0, "", err
	}
	id, release := p.acquireTraceID()
	if id < 0 {
		return 0, "", fmt.Errorf("PMTU probe IDs exhausted")
	}
	defer release()
	ok, hop, err := canSendPayloadFn(ctx, p, dstAddr, low, id)
	// Cancellation closes the socket; report it rather than the read error.
	if cerr := ctx.Err(); cerr != nil {
		return 0, hop, cerr
	}
	if err != nil {
		return 0, hop, err
	}
	if !ok {
		if hop != "" {
			return 0, hop, fmt.Errorf("PMTU %s (bottleneck %s): %w", dstAddr, hop, errPMTUNoReply)
		}
		return 0, "", fmt.Errorf("PMTU %s: %w", dstAddr, errPMTUNoReply)
	}
	high := start
	var bottleneckIP string
	try := func(size int) (ok bool, hopIP string, err error) {
		if err := ctx.Err(); err != nil {
			return false, "", err
		}
		ok, hopIP, err = canSendPayloadFn(ctx, p, dstAddr, size, id)
		if cerr := ctx.Err(); cerr != nil {
			return false, "", cerr
		}
		if err != nil {
			return false, "", err
		}
		if hopIP != "" {
			bottleneckIP = hopIP
		}
		if logf != nil {
			switch {
			case ok:
				logf(fmt.Sprintf("[PMTU] payload=%d OK", size))
			case bottleneckIP != "":
				logf(fmt.Sprintf("[PMTU] payload=%d FAIL (mtu mismatch: %s)", size, bottleneckIP))
			default:
				logf(fmt.Sprintf("[PMTU] payload=%d FAIL", size))
			}
		}
		return ok, hopIP, nil
	}
	// A size that failed without a router reporting it may just have lost a
	// packet. Repeating every such probe would triple the search time on a
	// path that drops large packets silently, so only the failure the result
	// rests on, the smallest one, is repeated before it is believed.
	type doubt struct{ size, high int } // high: the upper bound before size failed
	var doubts []doubt
	for {
		for low < high {
			mid := (low + high + 1) / 2
			ok, hopIP, err := try(mid)
			if err != nil {
				return 0, "", err
			}
			switch {
			case ok:
				low = mid
				continue
			case hopIP != "":
				doubts = nil // every larger size is ruled out too
			default:
				doubts = append(doubts, doubt{size: mid, high: high})
			}
			high = mid - 1
		}
		if len(doubts) == 0 {
			break
		}
		last := doubts[len(doubts)-1]
		doubts = doubts[:len(doubts)-1]
		fits := false
		for range pmtuRechecks {
			ok, hopIP, err := try(last.size)
			if err != nil {
				return 0, "", err
			}
			if fits = ok; ok || hopIP != "" {
				break
			}
		}
		if !fits {
			break
		}
		low, high = last.size, last.high
	}
	if bottleneckIP != "" && logf != nil {
		logf(fmt.Sprintf("[PMTU] mtu mismatch at: %s", bottleneckIP))
	}
	return low, bottleneckIP, nil
}

// canSendPayload sends a single ICMP Echo with the given payload length and
// DF bit set. Returns true if an Echo Reply is received, false if the packet
// is too large (EMSGSIZE or ICMP Fragmentation Needed), the bottleneck router
// IP if an ICMP Fragmentation Needed response was received, and an error for
// unexpected failures.
func (p *Pinger) canSendPayload(ctx context.Context, dstAddr *net.IPAddr, payloadLen, id int) (bool, string, error) {
	if payloadLen < 0 {
		payloadLen = 0
	}

	payload := buildPayload(payloadLen)
	msg := icmp.Message{
		Type: ipv4.ICMPTypeEcho,
		Code: 0,
		Body: &icmp.Echo{
			ID:   id,
			Seq:  pmtuProbeSeq(payloadLen),
			Data: payload,
		},
	}
	b, err := marshalProbe(&msg)
	if err != nil {
		return false, "", err
	}

	c, source, err := p.openIPv4PMTUSocket()
	if err != nil {
		return false, "", err
	}
	defer func() { _ = c.Close() }()
	if err := bindToInterfaceFn(c, p.Interface, false); err != nil {
		return false, "", err
	}
	defer closeOnCancel(ctx, func() { _ = c.Close() })()

	rc, err := newRawConnFn(c)
	if err != nil {
		return false, "", err
	}

	// On macOS, setting the DF bit in the IP header via IP_HDRINCL is not
	// sufficient — the kernel silently fragments the packet anyway. We must
	// also set the IP_DONTFRAG socket option to prevent this.
	if err := setSocketDontFragment(c); err != nil {
		return false, "", fmt.Errorf("set IP_DONTFRAG: %w", err)
	}

	h := &ipv4.Header{
		Version:  4,
		Len:      ipv4.HeaderLen,
		TotalLen: ipv4.HeaderLen + len(b),
		TTL:      64,
		Protocol: protoICMP,
		Dst:      dstAddr.IP,
		Flags:    ipv4.DontFragment,
	}
	if source != "" {
		h.Src = net.ParseIP(source)
	}

	if err := rc.WriteTo(h, b, nil); err != nil {
		if isMTUTooLarge(err) {
			return false, "", nil
		}
		return false, "", err
	}

	return waitIPv4PMTUReply(rc, unmappedAddr(dstAddr), id, payloadLen)
}

// openIPv4PMTUSocket selects the source and opens a socket for header-included
// DF probes. The caller owns interface binding, cancellation, and closing.
func (p *Pinger) openIPv4PMTUSocket() (net.PacketConn, string, error) {
	// Header-included IPv4 probes bind both the requested interface and its
	// IPv4 source on every OS, measuring the same path as regular ping.
	source := p.Source
	if source == "" && p.Interface != "" {
		var err error
		source, err = p.interfaceSource(false)
		if err != nil {
			return nil, "", err
		}
	}
	c, err := p.listenICMPSource(false, source)
	return c, source, err
}

// waitIPv4PMTUReply accepts a matching echo or fragmentation-needed response.
// Every probe of one discovery shares its ID, so each carries its payload
// size as Seq (sizes never repeat within a discovery): a late echo or
// Fragmentation Needed for an earlier probe must not count for this one.
// An echo must also carry this probe's payload size and come from dst (the
// socket is unconnected: another program's ping can match). A read timeout is no reply;
// any other read or deadline failure is returned, not mistaken for a path
// that drops the size.
func waitIPv4PMTUReply(rc pmtuRawConn, dst netip.Addr, id, payloadLen int) (bool, string, error) {
	deadline := time.Now().Add(pmtuProbeTimeout)
	// The receive buffer must be large enough to hold a full ICMP Echo Reply
	// for any probe size we send. Using probeBufferSize (1500) would cause
	// truncated reads for large payloads, making the ID/Seq still parseable
	// and producing false-positive OK results.
	buf := make([]byte, receiverBufferSize)
	for time.Now().Before(deadline) {
		if err := rc.SetReadDeadline(deadline); err != nil {
			return false, "", fmt.Errorf("PMTU read deadline: %w", err)
		}
		hdr, pld, _, err := rc.ReadFrom(buf)
		if err != nil {
			if isTimeout(err) {
				return false, "", nil
			}
			return false, "", fmt.Errorf("PMTU read: %w", err)
		}
		parsed, err := icmp.ParseMessage(protoICMP, pld)
		if err != nil {
			continue
		}
		switch parsed.Type {
		case ipv4.ICMPTypeEchoReply:
			if echo, ok := parsed.Body.(*icmp.Echo); ok {
				if echo.ID == id && echo.Seq == pmtuProbeSeq(payloadLen) && len(echo.Data) == payloadLen && replyFromProbedHost(headerSrc(hdr), dst) {
					return true, "", nil
				}
			}
		case ipv4.ICMPTypeDestinationUnreachable:
			if parsed.Code == 4 { // Fragmentation Needed
				replyID, seq, ok := extractEchoIDSeq(parsed)
				if ok && replyID == id && seq == pmtuProbeSeq(payloadLen) && replyFromProbedHost(quotedDst(parsed), dst) {
					var srcIP string
					if hdr != nil && hdr.Src != nil {
						srcIP = hdr.Src.String()
					}
					return false, srcIP, nil
				}
			}
		}
	}
	// Deadline exceeded with no matching reply.
	return false, "", nil
}

func isMTUTooLarge(err error) bool {
	if errors.Is(err, syscall.EMSGSIZE) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "message too long") || strings.Contains(msg, "EMSGSIZE")
}

// pmtuProbeSeq is the Seq of the IPv4 PMTU probe with payloadLen bytes.
func pmtuProbeSeq(payloadLen int) int { return payloadLen & 0xffff }

// headerSrc is hdr's source address, unmapped, or the zero Addr when the
// header is missing (which replyFromProbedHost does not hold against it).
func headerSrc(hdr *ipv4.Header) netip.Addr {
	if hdr == nil {
		return netip.Addr{}
	}
	a, _ := netip.AddrFromSlice(hdr.Src)
	return a.Unmap()
}
