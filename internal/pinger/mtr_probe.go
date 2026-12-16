package pinger

import (
	"context"
	"encoding/binary"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"time"

	"golang.org/x/net/icmp"
	"golang.org/x/net/ipv4"
	"golang.org/x/net/ipv6"
)

// HopReply is the result of a single TTL-limited probe.
type HopReply struct {
	SrcIP             string
	RTT               time.Duration
	ReachedDest       bool   // true on an echo reply
	Responded         bool   // false on timeout
	UnreachableReason string // diagnostic from a matching ICMP Destination Unreachable
}

// hopSendConnV4 is the subset of *ipv4.PacketConn methods used by ProbeHop.
type hopSendConnV4 interface {
	SetTTL(ttl int) error
	WriteTo(b []byte, cm *ipv4.ControlMessage, dst net.Addr) (int, error)
	SetReadDeadline(t time.Time) error
	ReadFrom(b []byte) (int, *ipv4.ControlMessage, net.Addr, error)
	Close() error
}

// hopSendConnV6 is the subset of *ipv6.PacketConn methods used by ProbeHop.
type hopSendConnV6 interface {
	SetHopLimit(ttl int) error
	WriteTo(b []byte, cm *ipv6.ControlMessage, dst net.Addr) (int, error)
	SetReadDeadline(t time.Time) error
	ReadFrom(b []byte) (int, *ipv6.ControlMessage, net.Addr, error)
	Close() error
	SetICMPFilter(f *ipv6.ICMPFilter) error
}

// HopSocket holds the send socket for MTR probing.
// Call Close when done to release resources.
type HopSocket struct {
	sendV4  hopSendConnV4
	sendV6  hopSendConnV6
	isV4    bool
	dest    string
	dstAddr *net.IPAddr

	// sendMu serializes IPv4 SetTTL+WriteTo pairs. Unlike IPv6 (which sets
	// HopLimit per packet via an ipv6.ControlMessage), IPv4's TTL can only be
	// set as connection-wide socket state (ipv4.ControlMessage.TTL is
	// receiving-only in golang.org/x/net/ipv4) — so when one HopSocket is
	// shared across concurrent probes (mtr.fanOut fires one goroutine
	// per hop), an unsynchronized SetTTL(ttl) followed by WriteTo can race
	// against another goroutine's SetTTL, sending the packet with the wrong
	// TTL. Without this lock, MTR hop discovery observes the same near-hop
	// answering for every TTL and falsely reports the destination reached
	// after 2-3 hops.
	sendMu sync.Mutex
}

// Addr is the address the socket probes, as the pinger records a resolved
// target's IP.
func (s *HopSocket) Addr() string {
	if s.dstAddr == nil {
		return ""
	}
	return s.dstAddr.String()
}

// Close releases the socket.
func (s *HopSocket) Close() {
	if s.isV4 && s.sendV4 != nil {
		_ = s.sendV4.Close()
	} else if !s.isV4 && s.sendV6 != nil {
		_ = s.sendV6.Close()
	}
}

// registerTraceChan adds a trace channel keyed by traceID to the pinger's map and returns it.
func (p *Pinger) registerTraceChan(traceID int) chan traceMsg {
	ch := make(chan traceMsg, traceChanBuffer)
	p.traceChansMu.Lock()
	if p.traceChans == nil {
		p.traceChans = make(map[int]chan traceMsg)
	}
	if _, existed := p.traceChans[traceID]; !existed {
		p.activeTraces.Add(1)
	}
	p.traceChans[traceID] = ch
	p.traceChansMu.Unlock()
	return ch
}

// unregisterTraceChan removes the trace channel for the given traceID from the pinger's map.
// The channel is deliberately left open: broadcastTrace sends to it after
// releasing traceChansMu, so closing it here could panic a concurrent send.
func (p *Pinger) unregisterTraceChan(traceID int) {
	p.traceChansMu.Lock()
	if _, existed := p.traceChans[traceID]; existed {
		delete(p.traceChans, traceID)
		p.activeTraces.Add(-1)
	}
	p.traceChansMu.Unlock()
}

// NextTraceID reserves an ID for one probe, or returns -1 on exhaustion.
// Pass it to ProbeHop, which releases it before returning.
func (p *Pinger) NextTraceID() int {
	id, _ := p.acquireTraceID()
	return id
}

// acquireTraceID reserves a probe ID and returns its release function. A
// negative ID signals exhaustion; releasing it is a no-op.
func (p *Pinger) acquireTraceID() (int, func()) {
	var id int
	if p.ids != nil {
		id = p.ids.traceID()
	} else {
		id = (p.baseID + 0x1234 + int(p.traceCounter.Add(1))) & 0xffff
	}
	return id, func() { p.releaseTraceID(id) }
}

func (p *Pinger) releaseTraceID(id int) {
	if id >= 0 && p.ids != nil {
		p.ids.releaseTrace(id)
	}
}

// GetASNInfoForContext returns ASN metadata when enabled, honoring ctx cancellation.
func (p *Pinger) GetASNInfoForContext(ctx context.Context, ip string) ASNInfo {
	if !p.AsnEnabled {
		return ASNInfo{}
	}
	return p.getASNInfoContext(ctx, ip)
}

// GetPTRForContext returns the reverse DNS name when enabled, honoring ctx cancellation.
func (p *Pinger) GetPTRForContext(ctx context.Context, ip string) string {
	if !p.PtrEnabled {
		return ""
	}
	return p.getPTRContext(ctx, ip)
}

// OpenHopSocketContext opens a send socket for TTL-limited probes to dest,
// cancelling DNS resolution with the MTR engine's context.
// The caller must call HopSocket.Close() when done.
func (p *Pinger) OpenHopSocketContext(ctx context.Context, dest string) (*HopSocket, error) {
	dstAddr, err := p.resolveIPAddrContext(ctx, "ip", dest)
	if err != nil {
		return nil, fmt.Errorf("resolve %s: %w", dest, err)
	}
	sock, err := p.openHopSocketAddr(dstAddr)
	if err != nil {
		return nil, err
	}
	sock.dest = dest
	return sock, nil
}

func (p *Pinger) openHopSocketAddr(dstAddr *net.IPAddr) (*HopSocket, error) {
	isV4 := dstAddr.IP.To4() != nil

	sock := &HopSocket{isV4: isV4, dstAddr: dstAddr}

	if isV4 {
		c, err := p.listenICMP(false)
		if err != nil {
			return nil, fmt.Errorf("open MTR send socket (v4): %w", err)
		}
		if err := bindToInterfaceFn(c, p.Interface, false); err != nil {
			_ = c.Close()
			return nil, fmt.Errorf("open MTR send socket (v4): %w", err)
		}
		sock.sendV4 = ipv4.NewPacketConn(c)
	} else {
		c, err := p.listenICMP(true)
		if err != nil {
			return nil, fmt.Errorf("open MTR send socket (v6): %w", err)
		}
		if err := bindToInterfaceFn(c, p.Interface, true); err != nil {
			_ = c.Close()
			return nil, fmt.Errorf("open MTR send socket (v6): %w", err)
		}
		v6conn := ipv6.NewPacketConn(c)
		// Non-fatal: hop limit control message may not be available on all platforms.
		_ = v6conn.SetControlMessage(ipv6.FlagHopLimit, true)
		// Same kernel-side filter as the main receiver socket (see
		// applyICMPv6Filter in receiver.go). This conn is used for both the
		// standalone read path (receiveViaSocket, when no Pinger.connV6 is
		// running) and the send-only path when a Pinger is running
		// (replies are read via the shared trace channel instead) - the
		// filter is applied unconditionally since it is a strict superset
		// of the ICMP types acceptHopPacket matches on (EchoReply,
		// TimeExceeded, DestinationUnreachable) and is harmless when unused.
		applyICMPv6Filter(v6conn)
		sock.sendV6 = v6conn
	}

	return sock, nil
}

// ProbeHop sends a single TTL-limited ICMP echo probe to dest at the given ttl
// using a previously opened HopSocket, and waits for a reply.
// If setting the IPv4 TTL fails, it returns the error without sending a probe.
//
// traceID must be unique per probe (use p.NextTraceID()). ProbeHop takes
// ownership of the reservation and releases it on every return path.
// Returns HopReply with Responded=false on timeout.
// Other socket read failures are returned as errors.
func (p *Pinger) ProbeHop(ctx context.Context, sock *HopSocket, dest string, ttl, traceID int, timeout time.Duration) (HopReply, error) {
	if traceID < 0 {
		return HopReply{}, fmt.Errorf("route-probe IDs exhausted")
	}
	defer p.releaseTraceID(traceID)
	var dstAddr *net.IPAddr
	if sock != nil && sock.dstAddr != nil && sock.dest == dest {
		dstAddr = sock.dstAddr
	} else {
		var err error
		dstAddr, err = p.resolveIPAddrContext(ctx, "ip", dest)
		if err != nil {
			return HopReply{}, fmt.Errorf("resolve %s: %w", dest, err)
		}
	}
	return p.probeHopAddr(ctx, sock, dstAddr, ttl, traceID, timeout)
}

// probeHopAddr is ProbeHop's core logic operating on an already-resolved
// address.
func (p *Pinger) probeHopAddr(ctx context.Context, sock *HopSocket, dstAddr *net.IPAddr, ttl, traceID int, timeout time.Duration) (HopReply, error) {
	payload := make([]byte, 8)
	copy(payload[0:4], traceSignature)
	binary.BigEndian.PutUint16(payload[4:6], uint16(traceID))
	binary.BigEndian.PutUint16(payload[6:8], uint16(ttl))

	var echoType icmp.Type = ipv4.ICMPTypeEcho
	if !sock.isV4 {
		echoType = ipv6.ICMPTypeEchoRequest
	}
	probeMsg := icmp.Message{
		Type: echoType, Code: 0,
		Body: &icmp.Echo{ID: traceID, Seq: ttl, Data: payload},
	}
	b, err := marshalProbe(&probeMsg)
	if err != nil {
		return HopReply{}, fmt.Errorf("marshal probe: %w", err)
	}

	// The shared receiver can dispatch a reply before WriteTo returns.
	// Register first so fast responses are buffered rather than discarded.
	var traceCh chan traceMsg
	if (sock.isV4 && p.connV4 != nil) || (!sock.isV4 && p.connV6 != nil) {
		traceCh = p.registerTraceChan(traceID)
		defer p.unregisterTraceChan(traceID)
	}

	var sent time.Time
	if sock.isV4 {
		// sent is stamped after acquiring sendMu (not before) so a queued
		// probe's RTT reflects time-on-wire, not time spent waiting for
		// concurrent siblings sharing this HopSocket to finish their send.
		sock.sendMu.Lock()
		if err := sock.sendV4.SetTTL(ttl); err != nil {
			sock.sendMu.Unlock()
			return HopReply{}, fmt.Errorf("set probe ttl=%d: %w", ttl, err)
		}
		sent = time.Now()
		_, err := sock.sendV4.WriteTo(b, nil, dstAddr)
		sock.sendMu.Unlock()
		if err != nil {
			return HopReply{}, fmt.Errorf("send probe ttl=%d: %w", ttl, err)
		}
	} else {
		sent = time.Now()
		cm := &ipv6.ControlMessage{HopLimit: ttl}
		if _, err := sock.sendV6.WriteTo(b, cm, dstAddr); err != nil {
			return HopReply{}, fmt.Errorf("send probe ttl=%d: %w", ttl, err)
		}
	}

	accept := func(msg *icmp.Message, src net.Addr) (HopReply, bool) {
		return acceptHopPacket(msg, src, unmappedAddr(dstAddr), traceID, ttl)
	}

	if traceCh != nil {
		return receiveViaTraceChan(ctx, traceCh, accept, sent, timeout)
	}
	return receiveViaSocket(ctx, sock, accept, sent, timeout)
}

// acceptHopPacket checks whether msg is a valid reply for traceID/ttl. The
// socket is unconnected, and another program's probes can reuse the ID and
// sequence, so an echo reply must also come from dst and an error must quote
// a packet sent to dst.
func acceptHopPacket(msg *icmp.Message, src net.Addr, dst netip.Addr, traceID, ttl int) (HopReply, bool) {
	srcIP := extractSrcIP(src)
	switch msg.Type {
	case ipv4.ICMPTypeEchoReply, ipv6.ICMPTypeEchoReply:
		if echo, ok := msg.Body.(*icmp.Echo); ok && echo.ID == traceID && echo.Seq == ttl && replyFromProbedHost(addrOf(src), dst) {
			return HopReply{SrcIP: srcIP, Responded: true, ReachedDest: true}, true
		}
	case ipv4.ICMPTypeTimeExceeded, ipv6.ICMPTypeTimeExceeded,
		ipv4.ICMPTypeDestinationUnreachable, ipv6.ICMPTypeDestinationUnreachable:
		id, seq, ok := extractEchoIDSeq(msg)
		if !ok || id != traceID || seq != ttl || !replyFromProbedHost(quotedDst(msg), dst) {
			return HopReply{}, false
		}
		reply := HopReply{SrcIP: srcIP, Responded: true}
		switch msg.Type {
		case ipv4.ICMPTypeDestinationUnreachable:
			reply.UnreachableReason = icmpErrorString(msg.Type, msg.Code)
		case ipv6.ICMPTypeDestinationUnreachable:
			reply.UnreachableReason = icmpV6ErrorString(msg.Type, msg.Code)
		}
		return reply, true
	}
	return HopReply{}, false
}

func extractSrcIP(src net.Addr) string {
	if src == nil {
		return ""
	}
	switch a := src.(type) {
	case *net.IPAddr:
		return a.IP.String()
	case *net.UDPAddr:
		return a.IP.String()
	default:
		return src.String()
	}
}

func receiveViaTraceChan(ctx context.Context, traceCh chan traceMsg, accept func(*icmp.Message, net.Addr) (HopReply, bool), sent time.Time, timeout time.Duration) (HopReply, error) {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return HopReply{}, ctx.Err()
		case tm, ok := <-traceCh:
			if !ok { // see unregisterTraceChan: never closed today
				return HopReply{Responded: false}, nil
			}
			if r, matched := accept(tm.parsed, tm.src); matched {
				r.RTT = replyRTT(time.Since(sent))
				return r, nil
			}
		case <-timer.C:
			return HopReply{Responded: false}, nil
		}
	}
}

func receiveViaSocket(ctx context.Context, sock *HopSocket, accept func(*icmp.Message, net.Addr) (HopReply, bool), sent time.Time, timeout time.Duration) (HopReply, error) {
	deadline := time.Now().Add(timeout)
	buf := make([]byte, probeBufferSize)
	proto := protoICMPv6
	if sock.isV4 {
		proto = protoICMP
		if err := sock.sendV4.SetReadDeadline(deadline); err != nil {
			return HopReply{}, fmt.Errorf("set read deadline: %w", err)
		}
	} else {
		if err := sock.sendV6.SetReadDeadline(deadline); err != nil {
			return HopReply{}, fmt.Errorf("set read deadline: %w", err)
		}
	}
	for {
		select {
		case <-ctx.Done():
			return HopReply{}, ctx.Err()
		default:
		}
		var n int
		var src net.Addr
		var err error
		if sock.isV4 {
			n, _, src, err = sock.sendV4.ReadFrom(buf)
		} else {
			n, _, src, err = sock.sendV6.ReadFrom(buf)
		}
		if err != nil {
			if isTimeout(err) {
				return HopReply{Responded: false}, nil
			}
			return HopReply{}, fmt.Errorf("read probe reply: %w", err)
		}
		parsed, err := icmp.ParseMessage(proto, buf[:n])
		if err != nil {
			continue
		}
		if r, matched := accept(parsed, src); matched {
			r.RTT = replyRTT(time.Since(sent))
			return r, nil
		}
	}
}
