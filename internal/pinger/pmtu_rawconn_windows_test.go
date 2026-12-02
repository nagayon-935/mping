package pinger

import (
	"bytes"
	"context"
	"errors"
	"net"
	"os"
	"syscall"
	"testing"

	"golang.org/x/net/icmp"
	"golang.org/x/net/ipv4"
	"golang.org/x/sys/windows"
)

type fakeWindowsPMTUPacketConn struct {
	fakeNetPacketConn
	reply   []byte
	sender  *net.IPAddr
	written []byte
	dst     net.Addr
}

func (c *fakeWindowsPMTUPacketConn) WriteTo(b []byte, dst net.Addr) (int, error) {
	c.written, c.dst = bytes.Clone(b), dst
	return len(b), nil
}

func (c *fakeWindowsPMTUPacketConn) ReadFrom(b []byte) (int, net.Addr, error) {
	return copy(b, c.reply), c.sender, nil
}

func TestWindowsPMTURawConn(t *testing.T) {
	request := mustMarshal(t, &icmp.Message{Type: ipv4.ICMPTypeEcho, Body: &icmp.Echo{ID: 123}})
	reply := mustMarshal(t, &icmp.Message{Type: ipv4.ICMPTypeEchoReply, Body: &icmp.Echo{ID: 123}})
	dst := net.IPv4(198, 51, 100, 7)
	sender := &net.IPAddr{IP: net.IPv4(192, 0, 2, 1)}
	c := &fakeWindowsPMTUPacketConn{reply: reply, sender: sender}
	rc := &windowsPMTURawConn{PacketConn: c}
	h := &ipv4.Header{Dst: dst, Src: net.IPv4(192, 0, 2, 10), Flags: ipv4.DontFragment}
	if err := rc.WriteTo(h, request, nil); err != nil {
		t.Fatal(err)
	}
	if addr, ok := c.dst.(*net.IPAddr); !ok || !addr.IP.Equal(dst) {
		t.Fatalf("write destination = %v, want IP address %v", c.dst, dst)
	}
	if !bytes.Equal(c.written, request) {
		t.Fatalf("write = %x, want ICMP bytes %x", c.written, request)
	}
	gotHeader, payload, _, err := rc.ReadFrom(make([]byte, 64))
	if err != nil || gotHeader == nil || !gotHeader.Src.Equal(sender.IP) || !bytes.Equal(payload, reply) {
		t.Fatalf("read = (%+v, %x, %v), want source %v and ICMP bytes %x", gotHeader, payload, err, sender, reply)
	}
}

func TestWindowsPMTURawConnRequiresSyscallConn(t *testing.T) {
	if _, err := newPMTURawConn(&fakeNetPacketConn{}); err == nil {
		t.Fatal("expected an error for a socket without SyscallConn")
	}
}

func TestWindowsPMTURawConnSetsDontFragment(t *testing.T) {
	c, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := newPMTURawConn(c); err != nil {
		t.Fatal(err)
	}
	raw, err := c.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var value int
	var optionErr error
	if err := raw.Control(func(fd uintptr) {
		value, optionErr = windows.GetsockoptInt(windows.Handle(fd), windows.IPPROTO_IP, ipDontFragment)
	}); err != nil {
		t.Fatal(err)
	}
	if optionErr != nil || value != 1 {
		t.Fatalf("IP_DONTFRAGMENT = %d, error = %v, want 1", value, optionErr)
	}
}

func TestIsMTUTooLargeWindows(t *testing.T) {
	errno := syscall.Errno(10040)
	sysErr := &os.SyscallError{Syscall: "sendto", Err: errno}
	for _, err := range []error{errno, sysErr, &net.OpError{Op: "write", Net: "ip4:icmp", Err: sysErr}} {
		if !isMTUTooLarge(err) {
			t.Errorf("isMTUTooLarge(%T: %v) = false, want true", err, err)
		}
	}
}

func TestCanSendPayloadWindowsLoopback(t *testing.T) {
	p := NewPingerWithOptions(nil, Options{ListenPacket: func(network, address string) (net.PacketConn, error) {
		c, err := net.ListenPacket(network, address)
		if errors.Is(err, os.ErrPermission) || errors.Is(err, windows.WSAEACCES) {
			t.Skipf("raw ICMP requires Administrator privileges: %v", err)
		}
		return c, err
	}})
	p.Source = "127.0.0.1"
	dst := &net.IPAddr{IP: net.IPv4(127, 0, 0, 1)}
	ok, hop, err := p.canSendPayload(context.Background(), dst, 56, p.baseID&0xffff)
	if err != nil || !ok || hop != "" {
		t.Fatalf("canSendPayload = (%v, %q, %v), want a loopback echo reply", ok, hop, err)
	}
}
