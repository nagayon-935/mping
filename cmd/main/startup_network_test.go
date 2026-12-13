package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nagayon-935/mping/internal/pinger"
)

func TestDetermineSourceIPs(t *testing.T) {
	ifaceErr := errors.New("mock error")
	tests := []struct {
		name  string
		cfg   config
		hosts []targetSpec
		// stubs; nil leaves the real seam in place.
		iface func(string) (*net.Interface, error)
		probe func(remote, network string) string

		wantBind, wantV4, wantV6 string
		wantErr                  error
	}{
		{
			name:     "-S IPv4 address binds and reports as v4",
			cfg:      config{sourceAddr: "10.0.0.2"},
			wantBind: "10.0.0.2", wantV4: "10.0.0.2",
		},
		{
			name:     "-S IPv6 address binds and reports as v6",
			cfg:      config{sourceAddr: "2001:db8::1"},
			wantBind: "2001:db8::1", wantV6: "2001:db8::1",
		},
		{
			name:     "-S scoped IPv6 address binds and reports as v6",
			cfg:      config{sourceAddr: "fe80::1%en0"},
			wantBind: "fe80::1%en0", wantV6: "fe80::1%en0",
		},
		{
			name:    "-I naming an unusable interface is an error",
			cfg:     config{ifaceName: "eth0"},
			iface:   func(string) (*net.Interface, error) { return nil, ifaceErr },
			wantErr: ifaceErr,
		},
		{
			name:   "without -S/-I the source is auto-detected for display only",
			hosts:  []targetSpec{{Host: "192.0.2.1"}},
			probe:  func(string, string) string { return "10.0.0.9" },
			wantV4: "10.0.0.9",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.iface != nil {
				stubInterfaceByName(t, tt.iface)
			}
			if tt.probe != nil {
				stubOutboundIP(t, tt.probe)
			}

			bind, v4, v6, err := determineSourceIPs(tt.cfg, tt.hosts)

			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("error = %v, want it to wrap %v", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if bind != tt.wantBind || v4 != tt.wantV4 || v6 != tt.wantV6 {
				t.Errorf("got bind=%q v4=%q v6=%q, want bind=%q v4=%q v6=%q", bind, v4, v6, tt.wantBind, tt.wantV4, tt.wantV6)
			}
		})
	}
}

func TestNewCustomResolver(t *testing.T) {
	t.Run("--dns-server builds a custom resolver", func(t *testing.T) {
		for _, server := range []string{"8.8.8.8", "8.8.8.8:53"} {
			r := newCustomResolver(server, pinger.BindConfig{})
			if r == net.DefaultResolver || !r.PreferGo || r.Dial == nil {
				t.Errorf("newCustomResolver(%q) = %+v, want a PreferGo resolver with a custom Dial", server, r)
			}
		}
	})

	// With no --dns-server the resolver must stay net.DefaultResolver
	// regardless of bind — bind
	// only takes effect once --dns-server picks a specific server to dial.
	t.Run("no --dns-server keeps the default resolver", func(t *testing.T) {
		r := newCustomResolver("", pinger.BindConfig{Source: "192.0.2.5", Interface: "eth0"})
		if r != net.DefaultResolver {
			t.Errorf("newCustomResolver(\"\", ...): got %p, want net.DefaultResolver (%p)", r, net.DefaultResolver)
		}
	})
}

func TestNewCustomResolverHonorsNetwork(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	r := newCustomResolver(ln.Addr().String(), pinger.BindConfig{})
	for _, network := range []string{"tcp", "udp"} {
		conn, err := r.Dial(context.Background(), network, "ignored:53")
		if err != nil {
			t.Fatalf("Dial(%q): %v", network, err)
		}
		_, isTCP := conn.RemoteAddr().(*net.TCPAddr)
		conn.Close()
		if isTCP != (network == "tcp") {
			t.Errorf("Dial(%q) returned remote addr type %T", network, conn.RemoteAddr())
		}
	}
}

func TestNewCustomResolverFallsBackFromTruncatedUDPToTCPWithBind(t *testing.T) {
	// Bind a UDP and TCP listener on the same loopback port so net.Resolver can
	// retry over TCP after receiving a truncated UDP answer.
	var udpConn net.PacketConn
	var tcpLn net.Listener
	for range 10 {
		u, err := net.ListenPacket("udp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		l, err := net.Listen("tcp4", u.LocalAddr().String())
		if err == nil {
			udpConn, tcpLn = u, l
			break
		}
		_ = u.Close()
	}
	if udpConn == nil || tcpLn == nil {
		t.Fatal("could not bind matching loopback UDP and TCP ports")
	}
	defer udpConn.Close()
	defer tcpLn.Close()

	// dnsQuestionEnd returns the offset immediately after the first DNS question.
	dnsQuestionEnd := func(msg []byte) (int, bool) {
		i := 12
		for i < len(msg) {
			l := int(msg[i])
			i++
			if l == 0 {
				if i+4 <= len(msg) {
					return i + 4, true
				}
				return 0, false
			}
			i += l
		}
		return 0, false
	}

	var udpHits, tcpHits atomic.Int32
	udpDone := make(chan struct{})
	go func() {
		defer close(udpDone)
		buf := make([]byte, 512)
		for {
			n, addr, err := udpConn.ReadFrom(buf)
			if err != nil {
				return
			}
			qEnd, ok := dnsQuestionEnd(buf[:n])
			if !ok {
				continue
			}
			udpHits.Add(1)
			// Reply with QR=1, TC=1 (truncated), RD=1, RA=1 and only the question section.
			resp := append([]byte(nil), buf[:qEnd]...)
			resp[2] = 0x83
			resp[3] = 0x80
			resp[6], resp[7], resp[8], resp[9], resp[10], resp[11] = 0, 0, 0, 0, 0, 0
			_, _ = udpConn.WriteTo(resp, addr)
		}
	}()

	tcpDone := make(chan struct{})
	go func() {
		defer close(tcpDone)
		for {
			c, err := tcpLn.Accept()
			if err != nil {
				return
			}
			func() {
				defer c.Close()
				var lenBuf [2]byte
				if _, err := io.ReadFull(c, lenBuf[:]); err != nil {
					return
				}
				qLen := int(lenBuf[0])<<8 | int(lenBuf[1])
				q := make([]byte, qLen)
				if _, err := io.ReadFull(c, q); err != nil {
					return
				}
				qEnd, ok := dnsQuestionEnd(q)
				if !ok {
					return
				}
				tcpHits.Add(1)
				// Build a minimal A-record answer for 192.0.2.42 using a pointer (0xc00c) to the question name.
				resp := make([]byte, 0, qEnd+16)
				resp = append(resp, q[:qEnd]...)
				resp[2] = 0x81 // QR=1, RD=1
				resp[3] = 0x80 // RA=1, NOERROR
				resp[6] = 0x00
				resp[7] = 0x01 // ANCOUNT=1
				resp[8], resp[9], resp[10], resp[11] = 0, 0, 0, 0
				resp = append(resp,
					0xc0, 0x0c, // NAME pointer to offset 12
					0x00, 0x01, // TYPE A
					0x00, 0x01, // CLASS IN
					0x00, 0x00, 0x00, 0x3c, // TTL 60
					0x00, 0x04, // RDLENGTH 4
					192, 0, 2, 42, // RDATA
				)
				var outLen [2]byte
				outLen[0] = byte(len(resp) >> 8)
				outLen[1] = byte(len(resp))
				_, _ = c.Write(outLen[:])
				_, _ = c.Write(resp)
			}()
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	// Loopback defaults to 127.0.0.1 anyway, so record the bind each
	// transport is dialed with instead of inferring it from the peer address.
	wantBind := pinger.BindConfig{Source: "127.0.0.1"}
	var mu sync.Mutex
	dialBinds := map[string][]pinger.BindConfig{}
	origDialer := newResolverDialer
	newResolverDialer = func(network string, timeout time.Duration, bc pinger.BindConfig) *net.Dialer {
		mu.Lock()
		dialBinds[network] = append(dialBinds[network], bc)
		mu.Unlock()
		return origDialer(network, timeout, bc)
	}
	t.Cleanup(func() { newResolverDialer = origDialer })
	r := newCustomResolver(udpConn.LocalAddr().String(), wantBind)
	ips, err := r.LookupIP(ctx, "ip4", "example.test")
	_ = udpConn.Close()
	_ = tcpLn.Close()
	<-udpDone
	<-tcpDone
	if err != nil {
		t.Fatalf("LookupIP with truncated UDP fallback: %v", err)
	}
	if len(ips) != 1 || ips[0].String() != "192.0.2.42" {
		t.Fatalf("LookupIP = %v, want [192.0.2.42]", ips)
	}
	if udpHits.Load() == 0 || tcpHits.Load() == 0 {
		t.Fatalf("expected both UDP and TCP queries, got udp=%d tcp=%d", udpHits.Load(), tcpHits.Load())
	}
	mu.Lock()
	defer mu.Unlock()
	for _, nw := range []string{"udp", "tcp"} {
		if len(dialBinds[nw]) == 0 {
			t.Errorf("no %s dial recorded", nw)
		}
		for _, got := range dialBinds[nw] {
			if got != wantBind {
				t.Errorf("%s dial bind = %+v, want %+v", nw, got, wantBind)
			}
		}
	}
}

// -I on a dual-stack interface binds the interface, not one address: both
// families stay usable and the OS picks the source per destination.
func TestDetermineSourceIPsAutomaticInterfaceDoesNotPinFamily(t *testing.T) {
	// Arrange
	orig := getInterfaceIPFn
	t.Cleanup(func() { getInterfaceIPFn = orig })
	getInterfaceIPFn = func(name string, v6 bool) (string, error) {
		if name != "eth9" {
			return "", fmt.Errorf("no such interface %s", name)
		}
		if v6 {
			return "2001:db8::10", nil
		}
		return "192.0.2.10", nil
	}

	// Act
	bind, got4, got6, err := determineSourceIPs(config{ifaceName: "eth9"}, nil)

	// Assert
	if err != nil || bind != "" || got4 != "192.0.2.10" || got6 != "2001:db8::10" {
		t.Fatalf("determineSourceIPs = bind %q, v4 %q, v6 %q, err %v; want no bind and both families", bind, got4, got6, err)
	}
}

// TestNewCustomResolver_DialHonoursBindConfig is the behavioral proof that
// -S actually reaches the resolver's dial: a real loopback UDP listener is
// reachable through the unbound resolver's Dial and stops being reachable
// once the resolver is told to source from an address the host does not
// own. This exercises exactly the func net.Resolver.Dial invokes internally
// during LookupIP, without needing a real DNS server to answer.
func TestNewCustomResolver_DialHonoursBindConfig(t *testing.T) {
	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.ParseIP("127.0.0.1")})
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer conn.Close()
	dnsServer := conn.LocalAddr().String()

	unbound := newCustomResolver(dnsServer, pinger.BindConfig{})
	if _, err := unbound.Dial(context.Background(), "udp", "ignored"); err != nil {
		t.Fatalf("unbound resolver Dial: unexpected error: %v", err)
	}

	bound := newCustomResolver(dnsServer, pinger.BindConfig{Source: "192.0.2.5"})
	if _, err := bound.Dial(context.Background(), "udp", "ignored"); err == nil {
		t.Error("resolver Dial with Source=192.0.2.5: got no error, want a dial failure — the source address was ignored")
	}
}

func TestResolverHonorsConfiguredFamily(t *testing.T) {
	for _, network := range []string{"ip4", "ip6"} {
		for _, pinned := range []bool{false, true} {
			for _, address := range []string{"127.0.0.1", "::1"} {
				spec := targetSpec{Host: address}
				if pinned {
					spec = targetSpec{Host: "example.invalid", PinnedIP: address}
				}
				cfg := config{dnsServer: "127.0.0.1"}
				target := newTarget(spec, cfg)
				opts := buildPingerOptions(cfg, pinger.BindConfig{}, network, net.DefaultResolver)
				got, err := opts.ResolveIPAddrContext(context.Background(), "ip", target.ResolveAddress())
				wantValid := (network == "ip4") == (net.ParseIP(address).To4() != nil)
				if (err == nil) != wantValid {
					t.Fatalf("%s address=%s pinned=%v got=%v err=%v", network, address, pinned, got, err)
				}
			}
		}
	}
	opts := buildPingerOptions(config{}, pinger.BindConfig{}, "ip6", nil)
	addr, err := opts.ResolveIPAddrContext(context.Background(), "ip", "fe80::1%test0")
	if err != nil || addr.Zone != "test0" {
		t.Fatalf("IPv6 zone lost: %v %v", addr, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := opts.ResolveIPAddrContext(ctx, "ip", "cancelled.invalid"); err == nil {
		t.Fatal("canceled lookup succeeded")
	}
}
