package pinger

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/net/icmp"
	"golang.org/x/net/ipv4"
)

// stubCanSendPayload swaps canSendPayloadFn for the duration of the test.
func stubCanSendPayload(t *testing.T, fn func(payloadLen int) (bool, string, error)) {
	t.Helper()
	orig := canSendPayloadFn
	t.Cleanup(func() { canSendPayloadFn = orig })
	canSendPayloadFn = func(_ context.Context, _ *Pinger, _ *net.IPAddr, payloadLen, id int) (bool, string, error) {
		return fn(payloadLen)
	}
}

// discoverMaxPayloadForTest retains the removed IPv4-only API's input
// validation for legacy assertions, delegating searches to the production core.
// start is the upper bound to probe; minPayload is the lower bound (usually the
// configured packet size). IPv6 destinations are not supported.
// Returns the max payload size, the bottleneck router IP (if detected), and any error.
func (p *Pinger) discoverMaxPayloadForTest(ctx context.Context, dest string, start int, minPayload int, logf func(string)) (int, string, error) {
	if dest == "" {
		return 0, "", fmt.Errorf("destination is empty")
	}
	if start <= 0 {
		return 0, "", fmt.Errorf("start MTU must be > 0")
	}
	if minPayload < 0 {
		minPayload = 0
	}

	dstAddr, err := p.resolveIPAddrContext(ctx, "ip", dest)
	if err != nil {
		return 0, "", fmt.Errorf("resolve %s: %w", dest, err)
	}

	// PMTU currently only supported for IPv4
	if dstAddr.IP.To4() == nil {
		return p.Size, "", fmt.Errorf("PMTU discovery not supported for IPv6")
	}
	return p.discoverIPv4MaxPayload(ctx, dstAddr, start, minPayload, logf)
}

func TestLegacyIPv4PMTUInputValidation(t *testing.T) {
	tests := []struct {
		name    string
		resolve func(network, address string) (*net.IPAddr, error)
		dest    string
		start   int
	}{
		{"empty destination", resolveTo("1.1.1.1"), "", 1},
		{"non-positive start", resolveTo("1.1.1.1"), "example.com", 0},
		{"resolve failure", func(string, string) (*net.IPAddr, error) { return nil, errors.New("dns fail") }, "example.com", 100},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := NewPingerWithOptions(nil, Options{ResolveIPAddr: tt.resolve})
			if _, _, err := p.discoverMaxPayloadForTest(context.Background(), tt.dest, tt.start, 0, nil); err == nil {
				t.Fatal("expected error")
			}
		})
	}
}

func TestLegacyIPv4PMTURejectsIPv6(t *testing.T) {
	p := NewPingerWithOptions(nil, Options{ResolveIPAddr: resolveTo("2001:db8::1")})
	size, _, err := p.discoverMaxPayloadForTest(context.Background(), "example.com", 100, 0, nil)
	if err == nil {
		t.Fatal("expected error for ipv6")
	}
	if size != p.Size {
		t.Fatalf("expected size %d, got %d", p.Size, size)
	}
}

func TestDiscoverIPv4MaxPayload_BinarySearch(t *testing.T) {
	tests := []struct {
		name       string
		limit      int // largest payload the stubbed path accepts
		start, min int
		want       int
	}{
		{"limit below start", 100, 200, 0, 100},
		// Start well above a typical Ethernet limit so the search crosses it.
		{"ethernet limit far below start", 1472, 9872, 0, 1472},
		{"everything fits", 1 << 20, 50, 0, 50},
		{"negative min is clamped to zero", 1 << 20, 50, -1, 50},
		// min (200) > start (100): low is clamped to start, so no search runs.
		{"min above start", 1 << 20, 100, 200, 100},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stubCanSendPayload(t, func(n int) (bool, string, error) { return n <= tt.limit, "", nil })
			p := NewPingerWithOptions(nil, Options{ResolveIPAddr: resolveTo("1.1.1.1")})

			got, _, err := p.discoverIPv4MaxPayload(context.Background(), &net.IPAddr{IP: net.ParseIP("1.1.1.1")}, tt.start, tt.min, nil)

			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tt.want {
				t.Fatalf("expected %d, got %d", tt.want, got)
			}
		})
	}
}

// TestDiscoverIPv4MaxPayload_LostProbes checks that a lost probe does not pass
// for a size the path drops, and that a path dropping large packets silently
// costs only the rechecks of its limit.
func TestDiscoverIPv4MaxPayload_LostProbes(t *testing.T) {
	tests := []struct {
		name  string
		limit int         // largest payload the path carries
		lost  map[int]int // payload size -> probes of it lost before one gets through
		hop   string      // router reporting sizes above limit, "" when dropped silently
		want  int
	}{
		{"the first midpoint is lost once", 1472, map[int]int{764: 1}, "", 1472},
		{"the first midpoint is lost twice", 1472, map[int]int{764: 2}, "", 1472},
		{"losses at two sizes", 1472, map[int]int{764: 1, 410: 1}, "", 1472},
		{"a loss below a silent limit", 1372, map[int]int{764: 1}, "", 1372},
		{"a loss below a reported limit", 1372, map[int]int{764: 1}, "192.0.2.254", 1372},
		{"the limit itself is lost once", 1372, map[int]int{1372: 1}, "", 1372},
		{"no loss below a silent limit", 1372, nil, "", 1372},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sent := map[int]int{}
			stubCanSendPayload(t, func(n int) (bool, string, error) {
				sent[n]++
				if n > tt.limit {
					return false, tt.hop, nil
				}
				return sent[n] > tt.lost[n], "", nil
			})
			p := NewPingerWithOptions(nil, Options{ResolveIPAddr: resolveTo("192.0.2.1")})

			got, hop, err := p.discoverIPv4MaxPayload(context.Background(), &net.IPAddr{IP: net.ParseIP("192.0.2.1")}, 1472, 56, nil)

			if err != nil || got != tt.want || hop != tt.hop {
				t.Fatalf("got (%d, %q, %v), want (%d, %q, nil)", got, hop, err, tt.want, tt.hop)
			}
			for size, n := range sent {
				if limit := 1 + pmtuRechecks; size == tt.limit+1 && n > limit || size > tt.limit+1 && n > 1 {
					t.Errorf("payload %d was probed %d times", size, n)
				}
			}
		})
	}
}

func TestDiscoverIPv4MaxPayload_ProbeErrorAborts(t *testing.T) {
	stubCanSendPayload(t, func(int) (bool, string, error) { return false, "", errors.New("send failed") })
	p := NewPingerWithOptions(nil, Options{ResolveIPAddr: resolveTo("1.1.1.1")})
	if _, _, err := p.discoverIPv4MaxPayload(context.Background(), &net.IPAddr{IP: net.ParseIP("1.1.1.1")}, 100, 0, nil); err == nil {
		t.Fatal("expected error")
	}
}

func TestDiscoverIPv4MaxPayload_ContextCancelledStopsSearch(t *testing.T) {
	stubCanSendPayload(t, func(int) (bool, string, error) {
		t.Error("probe sent after the context was cancelled")
		return true, "", nil
	})
	p := NewPingerWithOptions(nil, Options{ResolveIPAddr: resolveTo("1.1.1.1")})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, _, err := p.discoverIPv4MaxPayload(ctx, &net.IPAddr{IP: net.ParseIP("1.1.1.1")}, 100, 0, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

// TestDiscoverIPv4MaxPayload_BottleneckAndLogging checks that a bottleneck router
// reported on failure is returned and logged, and that plain failures log
// without a bottleneck.
func TestDiscoverIPv4MaxPayload_BottleneckAndLogging(t *testing.T) {
	tests := []struct {
		name           string
		bottleneck     string
		wantLogs       []string // substrings that must each appear in some log line
		wantNoMismatch bool
	}{
		{
			name:       "bottleneck reported",
			bottleneck: "10.0.0.1",
			wantLogs:   []string{"OK", "FAIL (mtu mismatch: 10.0.0.1)", "mtu mismatch at: 10.0.0.1"},
		},
		{
			name:           "no bottleneck reported",
			wantLogs:       []string{"OK", "FAIL"},
			wantNoMismatch: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stubCanSendPayload(t, func(n int) (bool, string, error) {
				if n <= 100 {
					return true, "", nil
				}
				return false, tt.bottleneck, nil
			})
			p := NewPingerWithOptions(nil, Options{ResolveIPAddr: resolveTo("1.1.1.1")})
			var logs []string

			got, bottleneck, err := p.discoverIPv4MaxPayload(context.Background(), &net.IPAddr{IP: net.ParseIP("1.1.1.1")}, 200, 0, func(l string) { logs = append(logs, l) })

			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != 100 || bottleneck != tt.bottleneck {
				t.Fatalf("got (%d, %q), want (100, %q)", got, bottleneck, tt.bottleneck)
			}
			joined := strings.Join(logs, "\n")
			for _, want := range tt.wantLogs {
				if !strings.Contains(joined, want) {
					t.Errorf("logs missing %q:\n%s", want, joined)
				}
			}
			if tt.wantNoMismatch && strings.Contains(joined, "mismatch") {
				t.Errorf("unexpected mismatch log:\n%s", joined)
			}
		})
	}
}

// TestCanSendPayload_FailsBeforeSending covers the failures that happen
// before any packet is on the wire: the ICMP socket cannot be opened, or the
// opened socket cannot be turned into a raw IPv4 connection (the fake
// PacketConn is not a real syscall.Conn). A real raw send needs privileges
// and is not exercised here.
func TestCanSendPayload_FailsBeforeSending(t *testing.T) {
	tests := []struct {
		name       string
		listen     func(network, address string) (net.PacketConn, error)
		payloadLen int
	}{
		{"listen error", func(string, string) (net.PacketConn, error) { return nil, errors.New("listen failed") }, 0},
		// A negative length is normalized to zero before the socket is opened.
		{"listen error with negative payload", func(string, string) (net.PacketConn, error) { return nil, errors.New("listen failed") }, -1},
		{"socket is not a raw connection", listenWith(&fakeNetPacketConn{}), 10},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := NewPingerWithOptions(nil, Options{ListenPacket: tt.listen})

			ok, bottleneck, err := p.canSendPayload(context.Background(), &net.IPAddr{IP: net.IPv4(1, 1, 1, 1)}, tt.payloadLen, 123)

			if err == nil {
				t.Fatal("expected error")
			}
			if ok || bottleneck != "" {
				t.Fatalf("got ok=%v bottleneck=%q, want false and empty on error", ok, bottleneck)
			}
		})
	}
}

func TestIsMTUTooLarge(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"EMSGSIZE errno", syscall.EMSGSIZE, true},
		{"wrapped EMSGSIZE", fmt.Errorf("write: %w", syscall.EMSGSIZE), true},
		{"message text", errors.New("sendmsg: message too long"), true},
		{"errno name text", errors.New("write ip: EMSGSIZE"), true},
		{"other errno", syscall.EINVAL, false},
		{"unrelated error", errors.New("boom"), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isMTUTooLarge(tt.err); got != tt.want {
				t.Fatalf("isMTUTooLarge(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}

// TestCanSendPayload_ClassifiesTheProbe drives canSendPayload past the raw
// socket through a fake header-included connection: what it writes, and how
// each kind of answer (or its absence) is classified.
func TestCanSendPayload_ClassifiesTheProbe(t *testing.T) {
	p := NewPingerWithOptions(nil, Options{ListenPacket: listenWith(&fakeNetPacketConn{})})
	p.Source = "192.0.2.10"
	id := p.baseID & 0xffff
	router := &ipv4.Header{Src: net.IPv4(192, 0, 2, 1)}
	reply := func(typ icmp.Type, code int, body icmp.MessageBody) rawRead {
		return rawRead{hdr: router, payload: mustMarshal(t, &icmp.Message{Type: typ, Code: code, Body: body})}
	}
	// echoReply answers the 100-byte probe; staleReply is a late answer to an
	// earlier, smaller probe that reused the ID.
	// Each probe's Seq is its payload size (100 here), so answers to an
	// earlier probe of the same discovery are told apart.
	target := &ipv4.Header{Src: net.IPv4(198, 51, 100, 7)} // the probed destination
	echoFrom := func(hdr *ipv4.Header, id int) rawRead {
		return rawRead{hdr: hdr, payload: mustMarshal(t, &icmp.Message{Type: ipv4.ICMPTypeEchoReply, Body: &icmp.Echo{ID: id, Seq: 100, Data: make([]byte, 100)}})}
	}
	echoReply := func(id int) rawRead { return echoFrom(target, id) }
	staleReply := func(id int) rawRead {
		return reply(ipv4.ICMPTypeEchoReply, 0, &icmp.Echo{ID: id, Seq: 10, Data: make([]byte, 10)})
	}
	fragNeededSeq := func(code, id, seq int) rawRead {
		return reply(ipv4.ICMPTypeDestinationUnreachable, code, &icmp.DstUnreach{Data: ipPacketWithEcho(false, id, seq)})
	}
	fragNeeded := func(code, id int) rawRead { return fragNeededSeq(code, id, 100) }
	tests := []struct {
		name           string
		conn           *fakeRawConn
		wantOK         bool
		wantBottleneck string
		wantErr        bool
	}{
		{"matching echo reply after skipped packets", &fakeRawConn{reads: []rawRead{
			{payload: []byte{0x01}}, // too short to parse
			echoReply(id + 1),       // another prober's reply
			echoReply(id),
		}}, true, "", false},
		{"fragmentation needed names the bottleneck", &fakeRawConn{reads: []rawRead{fragNeeded(4, id)}}, false, "192.0.2.1", false},
		{"fragmentation needed without a header", &fakeRawConn{reads: []rawRead{{payload: fragNeeded(4, id).payload}}}, false, "", false},
		{"another probe's fragmentation needed is ignored", &fakeRawConn{reads: []rawRead{fragNeeded(4, id+1)}}, false, "", false},
		{"fragmentation needed for another destination is ignored", &fakeRawConn{reads: []rawRead{
			reply(ipv4.ICMPTypeDestinationUnreachable, 4, &icmp.DstUnreach{Data: ipPacketTo("203.0.113.5", id, 100)}),
		}}, false, "", false},
		{"other unreachable codes are ignored", &fakeRawConn{reads: []rawRead{fragNeeded(1, id)}}, false, "", false},
		{"no reply before the deadline", &fakeRawConn{}, false, "", false},
		{"an earlier probe's late fragmentation needed is not this probe's", &fakeRawConn{reads: []rawRead{fragNeededSeq(4, id, 1400)}}, false, "", false},
		{"a smaller probe's late reply is not this probe's", &fakeRawConn{reads: []rawRead{staleReply(id)}}, false, "", false},
		{"another host's echo reply with the same ID and size is not this probe's", &fakeRawConn{reads: []rawRead{echoFrom(router, id)}}, false, "", false},
		{"a read failure other than timeout is returned", &fakeRawConn{readErr: errors.New("socket broke")}, false, "", true},
		{"failing to set the read deadline is returned", &fakeRawConn{deadlineErr: errors.New("no deadline")}, false, "", true},
		{"EMSGSIZE on send means too large", &fakeRawConn{writeErr: syscall.EMSGSIZE}, false, "", false},
		{"other send errors are returned", &fakeRawConn{writeErr: errors.New("boom")}, false, "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			orig := newRawConnFn
			t.Cleanup(func() { newRawConnFn = orig })
			newRawConnFn = func(net.PacketConn) (pmtuRawConn, error) { return tt.conn, nil }
			dst := &net.IPAddr{IP: net.IPv4(198, 51, 100, 7)}

			ok, bottleneck, err := p.canSendPayload(context.Background(), dst, 100, id)

			if (err != nil) != tt.wantErr || ok != tt.wantOK || bottleneck != tt.wantBottleneck {
				t.Fatalf("canSendPayload = (%v, %q, %v), want (%v, %q, error=%v)", ok, bottleneck, err, tt.wantOK, tt.wantBottleneck, tt.wantErr)
			}
			h := tt.conn.header
			if h == nil || h.Flags != ipv4.DontFragment || !h.Dst.Equal(dst.IP) || !h.Src.Equal(net.ParseIP(p.Source)) ||
				h.Protocol != 1 || h.TotalLen != ipv4.HeaderLen+len(tt.conn.payload) {
				t.Fatalf("written header = %+v (payload %d bytes), want DF set from %s to %s", h, len(tt.conn.payload), p.Source, dst)
			}
			msg, perr := icmp.ParseMessage(1, tt.conn.payload)
			if perr != nil {
				t.Fatalf("written payload is not ICMP: %v", perr)
			}
			if echo, isEcho := msg.Body.(*icmp.Echo); !isEcho || echo.ID != id || echo.Seq != 100 || len(echo.Data) != 100 {
				t.Fatalf("written probe = %+v, want an echo with ID %d, Seq 100 and 100 data bytes", msg.Body, id)
			}
		})
	}
}

func TestDiscoverIPv4MaxPayload_NoBaselineReplyRejectsResult(t *testing.T) {
	for _, hop := range []string{"", "192.0.2.254"} {
		t.Run("bottleneck="+hop, func(t *testing.T) {
			stubCanSendPayload(t, func(int) (bool, string, error) { return false, hop, nil })
			p := NewPingerWithOptions(nil, Options{ResolveIPAddr: resolveTo("192.0.2.1")})

			_, _, err := p.discoverIPv4MaxPayload(context.Background(), &net.IPAddr{IP: net.ParseIP("192.0.2.1")}, 1472, 56, nil)

			if !errors.Is(err, errPMTUNoReply) {
				t.Fatalf("baseline error = %v, want errPMTUNoReply", err)
			}
			if hop != "" && !strings.Contains(err.Error(), hop) {
				t.Fatalf("error %v omits bottleneck %s", err, hop)
			}
		})
	}
}

// One search reserves one echo ID for its entire baseline/binary search.
func TestDiscoverIPv4MaxPayload_SearchesUseDistinctConsistentIDs(t *testing.T) {
	orig := canSendPayloadFn
	t.Cleanup(func() { canSendPayloadFn = orig })
	var ids []int
	canSendPayloadFn = func(_ context.Context, _ *Pinger, _ *net.IPAddr, size, id int) (bool, string, error) {
		ids = append(ids, id)
		return true, "", nil
	}
	p := NewPingerWithOptions(nil, Options{ResolveIPAddr: resolveTo("192.0.2.1"), IDs: &IDAllocator{}})
	firstID := -1
	for search := range 2 {
		ids = nil

		_, _, err := p.discoverIPv4MaxPayload(context.Background(), &net.IPAddr{IP: net.ParseIP("192.0.2.1")}, 1472, 56, nil)

		if err != nil || len(ids) < 2 {
			t.Fatalf("search %d: ids=%v err=%v", search, ids, err)
		}
		for _, id := range ids {
			if id != ids[0] || id < 0 {
				t.Fatalf("inconsistent search IDs: %v", ids)
			}
		}
		if search == 1 && ids[0] == firstID {
			t.Fatalf("two searches reused echo ID %d", firstID)
		}
		firstID = ids[0]
	}
}

func TestCanSendPayload_ExplicitSourceStillBindsInterface(t *testing.T) {
	p := NewPingerWithOptions(nil, Options{ListenPacket: listenWith(&fakeNetPacketConn{})})
	p.Interface, p.Source = "test0", "192.0.2.10"
	calls := spyBindToInterface(t)
	orig := newRawConnFn
	t.Cleanup(func() { newRawConnFn = orig })
	newRawConnFn = func(net.PacketConn) (pmtuRawConn, error) { return &fakeRawConn{}, nil }

	_, _, _ = p.canSendPayload(context.Background(), &net.IPAddr{IP: net.ParseIP("198.51.100.1")}, 56, 1234)

	if len(*calls) != 1 || (*calls)[0].ifaceName != "test0" {
		t.Fatalf("PMTU interface bindings=%+v, want test0", *calls)
	}
}

func TestDiscoverIPv4MaxPayload_RejectsInvalidStart(t *testing.T) {
	p := NewPinger(nil)
	for _, start := range []int{0, -1} {
		_, _, err := p.discoverIPv4MaxPayload(context.Background(), &net.IPAddr{IP: net.ParseIP("192.0.2.1")}, start, 0, nil)
		if err == nil || err.Error() != "start MTU must be > 0" {
			t.Fatalf("start=%d: error=%v, want start MTU must be > 0", start, err)
		}
	}
}

func TestDiscoverIPv4MaxPayload_CancelMidProbeAbortsInsteadOfReturningLowerMTU(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	orig := canSendPayloadFn
	t.Cleanup(func() { canSendPayloadFn = orig })
	calls := 0
	canSendPayloadFn = func(_ context.Context, _ *Pinger, _ *net.IPAddr, payloadLen, _ int) (bool, string, error) {
		calls++
		if calls == 1 {
			return true, "", nil // baseline succeeds
		}
		// Simulate closeOnCancel closing the raw socket during waitIPv4PMTUReply:
		// ReadFrom returns an error that waitIPv4PMTUReply maps to (false, "", nil).
		cancel()
		return false, "", nil
	}
	p := NewPingerWithOptions(nil, Options{ResolveIPAddr: resolveTo("1.1.1.1")})
	got, _, err := p.discoverIPv4MaxPayload(ctx, &net.IPAddr{IP: net.ParseIP("1.1.1.1")}, 57, 56, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("got (%d, err=%v), want context.Canceled instead of false-positive smaller MTU", got, err)
	}
}
