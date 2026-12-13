//go:build linux

package pinger

import (
	"errors"
	"net"
	"testing"

	"golang.org/x/sys/unix"
)

// The real implementation returns every failure: an explicit --interface
// must not silently fall back to the routing table. SO_BINDTODEVICE may need
// CAP_NET_RAW, and the kernel checks that before looking the device up, so an
// EPERM proves nothing either way: those cases are skipped, not passed.
func TestBindToInterface_Linux(t *testing.T) {
	tests := []struct {
		name      string
		ifaceName string
		want      error // nil: success
	}{
		{"empty interface name is a no-op", "", nil},
		{"unknown interface is an error", "does-not-exist-9999", unix.ENODEV},
		{"loopback binds", "lo", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Arrange
			conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatalf("open test socket: %v", err)
			}
			defer conn.Close()

			// Act
			err = bindToInterface(conn, tt.ifaceName, false)

			// Assert
			if tt.ifaceName != "" && errors.Is(err, unix.EPERM) {
				t.Skip("SO_BINDTODEVICE needs CAP_NET_RAW here")
			}
			if tt.want == nil && err != nil || tt.want != nil && !errors.Is(err, tt.want) {
				t.Fatalf("bindToInterface(%q) = %v, want %v", tt.ifaceName, err, tt.want)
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
