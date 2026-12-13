package pinger

import (
	"context"
	"errors"
	"net"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// bindCall records a single invocation of bindToInterfaceFn, captured by the
// spies below.
type bindCall struct {
	ifaceName string
	isIPv6    bool
}

// spyBindToInterface installs a bindToInterfaceFn seam that records every
// call instead of touching real sockets, and restores the original on
// t.Cleanup. This lets tests verify Start()/OpenHopSocket() dispatch to the
// platform-specific bind implementation with the right arguments without
// requiring root privileges or real network interfaces.
func spyBindToInterface(t *testing.T) *[]bindCall {
	t.Helper()
	orig := bindToInterfaceFn
	calls := &[]bindCall{}
	bindToInterfaceFn = func(_ net.PacketConn, ifaceName string, isIPv6 bool) error {
		*calls = append(*calls, bindCall{ifaceName: ifaceName, isIPv6: isIPv6})
		return nil
	}
	t.Cleanup(func() { bindToInterfaceFn = orig })
	return calls
}

// TestStart_DispatchesBindToInterface verifies Start()'s dispatch of
// bindToInterfaceFn:
//   - dual stack: when Interface is set and neither Source nor -4/-6
//     restricts the pinger to a single family, both the v4 and v6 sockets are
//     bound to the requested interface
//   - an IPv4 or IPv6 Source pins the pinger to that family, so the seam is
//     called exactly once, for that socket
//   - with no Interface, Start() still calls the seam (so the platform layer,
//     not Start, is the single place that decides whether an empty interface
//     name is a no-op) and always with an empty name
func TestStart_DispatchesBindToInterface(t *testing.T) {
	tests := []struct {
		name      string
		source    string
		sourceV4  string
		sourceV6  string
		iface     string
		wantCalls []bindCall
		anyCount  bool // the number of calls is not pinned, only their contents
	}{
		{name: "dual stack binds both families", sourceV4: "192.0.2.1", sourceV6: "2001:db8::1", iface: "eth0",
			wantCalls: []bindCall{{"eth0", false}, {"eth0", true}}},
		{name: "IPv4 source binds once", source: "1.1.1.1", iface: "eth0",
			wantCalls: []bindCall{{"eth0", false}}},
		{name: "IPv6 source binds once", source: "2001:db8::1", iface: "eth0",
			wantCalls: []bindCall{{"eth0", true}}},
		{name: "no interface still dispatches with empty name", anyCount: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Arrange
			calls := spyBindToInterface(t)
			p := NewPingerWithOptions(nil, Options{
				ListenPacket: func(network, address string) (net.PacketConn, error) {
					return &fakeNetPacketConn{}, nil
				},
			})
			p.Source = tt.source
			p.SourceV4, p.SourceV6 = tt.sourceV4, tt.sourceV6
			p.Interface = tt.iface

			// Act
			if err := p.Start(10*time.Millisecond, 10*time.Millisecond); err != nil {
				t.Fatalf("start: %v", err)
			}
			defer p.Close()

			// Assert
			if !tt.anyCount && len(*calls) != len(tt.wantCalls) {
				t.Fatalf("expected %d bindToInterfaceFn calls, got %d: %+v", len(tt.wantCalls), len(*calls), *calls)
			}
			for _, want := range tt.wantCalls {
				if !slices.Contains(*calls, want) {
					t.Errorf("expected call %+v, got %+v", want, *calls)
				}
			}
			for _, c := range *calls {
				if tt.iface == "" && c.ifaceName != "" {
					t.Errorf("expected empty ifaceName when Interface unset, got %+v", c)
				}
				if tt.iface != "" && c.ifaceName != tt.iface {
					t.Errorf("expected ifaceName %q, got %q", tt.iface, c.ifaceName)
				}
			}
		})
	}
}

// TestOpenHopSocket_V4_DispatchesBindToInterface verifies OpenHopSocket binds
// its v4 send socket to Interface, matching Start()'s behavior so MTR/
// traceroute probes leave via the same physical interface as the main
// pinger.
func TestOpenHopSocket_V4_DispatchesBindToInterface(t *testing.T) {
	calls := spyBindToInterface(t)

	p := NewPingerWithOptions(nil, Options{
		ResolveIPAddr: func(network, address string) (*net.IPAddr, error) {
			return &net.IPAddr{IP: net.ParseIP("8.8.8.8")}, nil
		},
		ListenPacket: func(network, address string) (net.PacketConn, error) {
			return &fakeNetPacketConn{}, nil
		},
	})
	p.Interface = "eth0"
	p.SourceV4 = "192.0.2.1"
	sock, err := p.OpenHopSocket("8.8.8.8")
	if err != nil {
		t.Fatalf("OpenHopSocket: %v", err)
	}
	defer sock.Close()

	if len(*calls) != 1 {
		t.Fatalf("expected exactly 1 bindToInterfaceFn call, got %d: %+v", len(*calls), *calls)
	}
	if (*calls)[0].ifaceName != "eth0" || (*calls)[0].isIPv6 {
		t.Errorf("unexpected call: %+v", (*calls)[0])
	}
}

// TestOpenHopSocket_V6_DispatchesBindToInterface mirrors the IPv4 case above
// for an IPv6 destination.
func TestOpenHopSocket_V6_DispatchesBindToInterface(t *testing.T) {
	calls := spyBindToInterface(t)

	p := NewPingerWithOptions(nil, Options{
		ResolveIPAddr: func(network, address string) (*net.IPAddr, error) {
			return &net.IPAddr{IP: net.ParseIP("2001:4860:4860::8888")}, nil
		},
		ListenPacket: func(network, address string) (net.PacketConn, error) {
			return &fakeNetPacketConn{}, nil
		},
	})
	p.Interface = "eth0"
	p.SourceV6 = "2001:db8::1"
	sock, err := p.OpenHopSocket("2001:4860:4860::8888")
	if err != nil {
		t.Fatalf("OpenHopSocket: %v", err)
	}
	defer sock.Close()

	if len(*calls) != 1 {
		t.Fatalf("expected exactly 1 bindToInterfaceFn call, got %d: %+v", len(*calls), *calls)
	}
	if (*calls)[0].ifaceName != "eth0" || !(*calls)[0].isIPv6 {
		t.Errorf("unexpected call: %+v", (*calls)[0])
	}
}

func TestListenICMPNetworkAndBindAddress(t *testing.T) {
	tests := []struct {
		name        string
		source      string
		v6          bool
		wantNetwork string
		wantAddr    string
	}{
		{"v4 wildcard", "", false, "ip4:icmp", "0.0.0.0"},
		{"v6 wildcard", "", true, "ip6:ipv6-icmp", "::"},
		{"v4 source", "192.0.2.1", false, "ip4:icmp", "192.0.2.1"},
		{"v6 source", "2001:db8::1", true, "ip6:ipv6-icmp", "2001:db8::1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotNetwork, gotAddr string
			p := NewPingerWithOptions(nil, Options{
				ListenPacket: func(network, address string) (net.PacketConn, error) {
					gotNetwork, gotAddr = network, address
					return nil, errors.New("stop here")
				},
			})
			p.Source = tt.source

			_, err := p.listenICMP(tt.v6)

			if err == nil {
				t.Fatal("expected the listen error to propagate")
			}
			if gotNetwork != tt.wantNetwork || gotAddr != tt.wantAddr {
				t.Fatalf("listenPacket(%q, %q), want (%q, %q)", gotNetwork, gotAddr, tt.wantNetwork, tt.wantAddr)
			}
		})
	}
}

type bufferPacketConn struct {
	net.PacketConn
	readSize, writeSize int
	readErr, writeErr   error
	closed              bool
}

func (c *bufferPacketConn) SetReadBuffer(size int) error  { c.readSize = size; return c.readErr }
func (c *bufferPacketConn) SetWriteBuffer(size int) error { c.writeSize = size; return c.writeErr }
func (c *bufferPacketConn) Close() error                  { c.closed = true; return nil }

func TestListenICMPConfiguresLargePacketBuffers(t *testing.T) {
	for _, failure := range []string{"", "receive", "send"} {
		t.Run("failure="+failure, func(t *testing.T) {
			conn := &bufferPacketConn{}
			wantErr := errors.New("buffer option failed")
			if failure == "receive" {
				conn.readErr = wantErr
			}
			if failure == "send" {
				conn.writeErr = wantErr
			}
			p := NewPingerWithOptions(nil, Options{ListenPacket: func(string, string) (net.PacketConn, error) { return conn, nil }})
			defer p.Stop()
			got, err := p.listenICMP(true)
			if failure != "" {
				if !errors.Is(err, wantErr) || !conn.closed || got != nil {
					t.Fatalf("got=%v err=%v closed=%v", got, err, conn.closed)
				}
				return
			}
			if err != nil || got != conn || conn.readSize < 2*receiverBufferSize || conn.writeSize < 2*receiverBufferSize {
				t.Fatalf("got=%v err=%v buffers=%d/%d", got, err, conn.readSize, conn.writeSize)
			}
			got.Close()
		})
	}
}

// failBindToInterface makes every interface bind fail.
func failBindToInterface(t *testing.T) {
	t.Helper()
	orig := bindToInterfaceFn
	bindToInterfaceFn = func(net.PacketConn, string, bool) error { return errors.New("no such interface") }
	t.Cleanup(func() { bindToInterfaceFn = orig })
}

// A probe socket that cannot be bound to the requested interface is not
// used: sending by the routing table would measure a different path.
func TestStart_InterfaceBindFailureIsAnError(t *testing.T) {
	failBindToInterface(t)
	p := NewPingerWithOptions(nil, Options{
		ListenPacket: func(string, string) (net.PacketConn, error) { return &fakeNetPacketConn{}, nil },
	})
	p.Interface = "eth9"
	p.SourceV4, p.SourceV6 = "192.0.2.1", "2001:db8::1"
	err := p.Start(10*time.Millisecond, 10*time.Millisecond)
	defer p.Close()
	if err == nil || !strings.Contains(err.Error(), "no such interface") {
		t.Fatalf("Start = %v, want the bind error", err)
	}
}

// Route probes fail the same way.
func TestOpenHopSocket_InterfaceBindFailureIsAnError(t *testing.T) {
	failBindToInterface(t)
	p := NewPingerWithOptions(nil, Options{
		ListenPacket: func(string, string) (net.PacketConn, error) { return &fakeNetPacketConn{}, nil },
	})
	p.Interface = "eth9"
	// Platforms without native interface binding need a source address for
	// the socket to be opened (and so reach the bind) at all.
	p.SourceV4, p.SourceV6 = "192.0.2.1", "2001:db8::1"
	if _, err := p.OpenHopSocketContext(context.Background(), "192.0.2.1"); err == nil || !strings.Contains(err.Error(), "no such interface") {
		t.Fatalf("OpenHopSocket = %v, want the bind error", err)
	}
}

// syscallConnErrConn is a PacketConn whose raw socket cannot be obtained.
type syscallConnErrConn struct{ fakeNetPacketConn }

func (*syscallConnErrConn) SyscallConn() (syscall.RawConn, error) {
	return nil, errors.New("raw socket unavailable")
}

// When the platform must bind natively, a socket whose raw conn cannot be
// reached is an error: skipping the bind would send by the routing table.
func TestBindToInterface_RawConnFailureIsAnError(t *testing.T) {
	orig := interfaceBindingSupported
	t.Cleanup(func() { interfaceBindingSupported = orig })

	interfaceBindingSupported = true
	if err := bindToInterface(&syscallConnErrConn{}, "eth9", false); err == nil || !strings.Contains(err.Error(), "raw socket unavailable") {
		t.Fatalf("bindToInterface = %v, want the SyscallConn error", err)
	}
	if err := bindToInterface(&syscallConnErrConn{}, "", false); err != nil {
		t.Fatalf("no interface requested: bindToInterface = %v, want nil", err)
	}

	interfaceBindingSupported = false // source-address binding instead: nothing to do here
	if err := bindToInterface(&syscallConnErrConn{}, "eth9", false); err != nil {
		t.Fatalf("native bind not required: bindToInterface = %v, want nil", err)
	}
}
