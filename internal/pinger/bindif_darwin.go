//go:build darwin

package pinger

import (
	"fmt"
	"net"
	"syscall"

	"golang.org/x/sys/unix"
)

// Tests may override this to exercise the source-address fallback.
var interfaceBindingSupported = true

// interfaceByNameFn resolves an interface name to its OS-assigned index;
// overridden in tests so the interface-lookup path can be exercised without
// depending on the host's real network interfaces.
var interfaceByNameFn = net.InterfaceByName

// bindRawConnToInterface binds a socket, already reduced to its
// syscall.RawConn, to the network interface named ifaceName using IP_BOUND_IF
// (IPv4) / IPV6_BOUND_IF (IPv6) - macOS's setsockopt equivalent of ping(8)'s
// -b and ping6(8)'s -B flags. Unlike a source-address bind (net.ListenPacket's
// bindAddr), this pins the physical egress interface itself, ignoring the
// routing table and unaffected by the same address being assigned to more than
// one interface.
//
// The RawConn form is what net.Dialer.Control hands us, used by the port and
// HTTP checkers (see dialbind.go) so their TCP/UDP connections leave via the
// same physical interface as the ICMP sockets (see bindToInterface in
// probe_socket.go). A failure is returned: an explicit --interface must not
// fall back to the routing table.
func bindRawConnToInterface(rawConn syscall.RawConn, ifaceName string, isIPv6 bool) error {
	if ifaceName == "" || rawConn == nil {
		return nil
	}
	iface, err := interfaceByNameFn(ifaceName)
	if err != nil {
		return fmt.Errorf("bind to interface %s: %w", ifaceName, err)
	}
	var bindErr error
	if err := rawConn.Control(func(fd uintptr) {
		if isIPv6 {
			bindErr = unix.SetsockoptInt(int(fd), unix.IPPROTO_IPV6, unix.IPV6_BOUND_IF, iface.Index)
			return
		}
		bindErr = unix.SetsockoptInt(int(fd), unix.IPPROTO_IP, unix.IP_BOUND_IF, iface.Index)
	}); err != nil {
		return fmt.Errorf("bind to interface %s: %w", ifaceName, err)
	}
	if bindErr != nil {
		return fmt.Errorf("bind to interface %s: %w", ifaceName, bindErr)
	}
	return nil
}
