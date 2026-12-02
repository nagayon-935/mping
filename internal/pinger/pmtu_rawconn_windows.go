package pinger

import (
	"errors"
	"fmt"
	"net"

	"golang.org/x/net/ipv4"
	"golang.org/x/sys/windows"
)

const ipDontFragment = 14 // IP_DONTFRAGMENT

// windowsPMTURawConn uses a socket that lets the kernel build the IPv4 header.
type windowsPMTURawConn struct {
	net.PacketConn
}

func newPMTURawConn(c net.PacketConn) (pmtuRawConn, error) {
	raw, ok := rawConnOf(c)
	if !ok {
		return nil, errors.New("IP_DONTFRAGMENT requires access to the underlying socket")
	}
	var optionErr error
	if err := raw.Control(func(fd uintptr) {
		optionErr = windows.SetsockoptInt(windows.Handle(fd), windows.IPPROTO_IP, ipDontFragment, 1)
	}); err != nil {
		return nil, fmt.Errorf("access socket for IP_DONTFRAGMENT: %w", err)
	}
	if optionErr != nil {
		return nil, fmt.Errorf("set IP_DONTFRAGMENT: %w", optionErr)
	}
	return &windowsPMTURawConn{PacketConn: c}, nil
}

func (c *windowsPMTURawConn) WriteTo(h *ipv4.Header, p []byte, _ *ipv4.ControlMessage) error {
	_, err := c.PacketConn.WriteTo(p, &net.IPAddr{IP: h.Dst})
	return err
}

func (c *windowsPMTURawConn) ReadFrom(b []byte) (*ipv4.Header, []byte, *ipv4.ControlMessage, error) {
	// net.IPConn.ReadFrom strips the IPv4 header.
	n, addr, err := c.PacketConn.ReadFrom(b)
	if err != nil {
		return nil, nil, nil, err
	}
	src, ok := addr.(*net.IPAddr)
	if !ok {
		return nil, nil, nil, fmt.Errorf("unexpected ICMP sender address type %T", addr)
	}
	return &ipv4.Header{Src: src.IP}, b[:n], nil, nil
}

func isWinsockMTUTooLarge(err error) bool {
	return errors.Is(err, windows.WSAEMSGSIZE)
}
