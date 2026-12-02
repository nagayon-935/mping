package pinger

import (
	"net"
	"syscall"
	"unsafe"
)

// Go disables Winsock's ICMP port-unreachable notifications during socket
// initialization. Restore them on the connected socket before sending.
func enableUDPPortUnreachable(conn *net.UDPConn) error {
	raw, err := conn.SyscallConn()
	if err != nil {
		return err
	}
	var ioctlErr error
	if err := raw.Control(func(fd uintptr) {
		enabled := uint32(1)
		var returned uint32
		ioctlErr = syscall.WSAIoctl(syscall.Handle(fd), syscall.SIO_UDP_CONNRESET,
			(*byte)(unsafe.Pointer(&enabled)), uint32(unsafe.Sizeof(enabled)), nil, 0, &returned, nil, 0)
	}); err != nil {
		return err
	}
	return ioctlErr
}
