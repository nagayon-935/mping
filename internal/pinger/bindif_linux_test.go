//go:build linux

package pinger

import (
	"net"
	"testing"
)

// The real implementation returns every failure: an explicit --interface
// must not silently fall back to the routing table. SO_BINDTODEVICE needs
// CAP_NET_RAW, so the loopback case only asserts success when privileged.
func TestBindToInterface_Linux(t *testing.T) {
	tests := []struct {
		name      string
		ifaceName string
		wantErr   bool
	}{
		{"empty interface name is a no-op", "", false},
		{"unknown interface is an error", "does-not-exist-9999", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatalf("open test socket: %v", err)
			}
			defer conn.Close()

			if err := bindToInterface(conn, tt.ifaceName, false); (err != nil) != tt.wantErr {
				t.Fatalf("bindToInterface(%q) = %v, wantErr %v", tt.ifaceName, err, tt.wantErr)
			}
		})
	}
}

// A net.PacketConn without SyscallConn (the fakes) is skipped, not an error.
func TestBindToInterface_Linux_NonSyscallConn(t *testing.T) {
	if err := bindToInterface(&fakeNetPacketConn{}, "lo", false); err != nil {
		t.Fatal(err)
	}
}
