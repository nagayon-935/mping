//go:build !windows

package pinger

import (
	"net"

	"golang.org/x/net/ipv4"
)

func newPMTURawConn(c net.PacketConn) (pmtuRawConn, error) {
	rc, err := ipv4.NewRawConn(c)
	if err != nil {
		return nil, err
	}
	return rc, nil
}

func isWinsockMTUTooLarge(error) bool { return false }
