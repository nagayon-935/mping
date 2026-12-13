//go:build darwin

package pinger

import (
	"fmt"
	"net"
	"testing"
)

// The real implementation returns every failure: an explicit --interface
// must not silently fall back to the routing table.
func TestBindToInterface_Darwin(t *testing.T) {
	origLookup := interfaceByNameFn
	t.Cleanup(func() { interfaceByNameFn = origLookup })

	tests := []struct {
		name      string
		ifaceName string
		lookup    func(string) (*net.Interface, error)
		isIPv6    bool
		wantErr   bool
	}{
		{name: "empty interface name is a no-op", ifaceName: ""},
		{
			name:      "interface lookup failure is an error",
			ifaceName: "does-not-exist-9999",
			lookup: func(string) (*net.Interface, error) {
				return nil, fmt.Errorf("route: no such network interface")
			},
			wantErr: true,
		},
		{
			name:      "a setsockopt failure is an error",
			ifaceName: "bogus0",
			lookup: func(name string) (*net.Interface, error) {
				return &net.Interface{Index: 999999, Name: name}, nil
			},
			wantErr: true,
		},
		{name: "loopback, ipv4", ifaceName: "lo0"},
		{name: "loopback, ipv6", ifaceName: "lo0", isIPv6: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.lookup != nil {
				interfaceByNameFn = tt.lookup
			} else {
				interfaceByNameFn = origLookup
			}
			network, ip := "udp4", net.IPv4(127, 0, 0, 1)
			if tt.isIPv6 {
				network, ip = "udp6", net.IPv6loopback
			}
			conn, err := net.ListenUDP(network, &net.UDPAddr{IP: ip})
			if err != nil {
				t.Fatalf("open test socket: %v", err)
			}
			defer conn.Close()

			if err := bindToInterface(conn, tt.ifaceName, tt.isIPv6); (err != nil) != tt.wantErr {
				t.Fatalf("bindToInterface(%q) = %v, wantErr %v", tt.ifaceName, err, tt.wantErr)
			}
		})
	}
}

// TestBindToInterface_Darwin_NonSyscallConn verifies that a net.PacketConn
// which doesn't expose SyscallConn (e.g. the fakes used in seam-based unit
// tests elsewhere in this package) is handled gracefully rather than via a
// failed type assertion panic.
func TestBindToInterface_Darwin_NonSyscallConn(t *testing.T) {
	if err := bindToInterface(&fakeNetPacketConn{}, "lo0", false); err != nil {
		t.Fatal(err)
	}
}
