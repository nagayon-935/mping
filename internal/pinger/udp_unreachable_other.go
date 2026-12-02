//go:build !windows

package pinger

import "net"

func enableUDPPortUnreachable(*net.UDPConn) error { return nil }
