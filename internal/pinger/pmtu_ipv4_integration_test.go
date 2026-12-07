//go:build integration && (darwin || linux)

package pinger

import (
	"context"
	"errors"
	"net"
	"syscall"
	"testing"
	"time"
)

// maxIPv4EchoPayload is the largest echo payload any IPv4 packet can carry:
// the 16-bit total length field caps a datagram at 65535 bytes, whatever the
// interface MTU is.
const maxIPv4EchoPayload = 65535 - ipv4EchoOverhead

// loopbackIPv4Limits returns the loopback MTU and the largest echo payload
// that a loopback IPv4 packet can carry with DF set.
func loopbackIPv4Limits(t *testing.T) (mtu, wantPayload int) {
	t.Helper()
	ifaces, err := net.Interfaces()
	if err != nil {
		t.Fatal(err)
	}
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagLoopback != 0 {
			mtu = ifc.MTU
			break
		}
	}
	if mtu == 0 {
		t.Fatal("no loopback interface found")
	}
	return mtu, min(mtu-ipv4EchoOverhead, maxIPv4EchoPayload)
}

func requireRawICMP(t *testing.T) {
	t.Helper()
	c, err := net.ListenPacket("ip4:icmp", "127.0.0.1")
	if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) {
		t.Skipf("raw ICMP requires root/CAP_NET_RAW: %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
	_ = c.Close()
}

// The loopback IPv4 path MTU is the interface MTU, so the DF binary search must
// converge exactly on it. On macOS this fails if IP_DONTFRAG is not applied,
// because the kernel then fragments oversize probes instead of rejecting them.
func TestIntegration_IPv4LoopbackPathMTU(t *testing.T) {
	requireRawICMP(t)
	mtu, want := loopbackIPv4Limits(t)
	p := NewPingerWithOptions(nil, Options{})
	defer p.Stop()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	t.Run("converges on the loopback MTU", func(t *testing.T) {
		start := min(want+64, maxIPv4EchoPayload)
		got, err := p.DiscoverPathMTU(ctx, "127.0.0.1", start, 56, func(s string) { t.Log(s) })
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("loopback MTU %d, result %+v", mtu, got)
		if got.Payload != want || got.MTU != want+ipv4EchoOverhead {
			t.Fatalf("Payload/MTU = %d/%d, want %d/%d", got.Payload, got.MTU, want, want+ipv4EchoOverhead)
		}
		if got.Source != pmtuSourceProbe || got.Status != pmtuStatusProbed || got.BottleneckIP != "" {
			t.Fatalf("unexpected metadata: %+v", got)
		}
	})

	t.Run("DF rejects a payload over the MTU", func(t *testing.T) {
		if want == maxIPv4EchoPayload {
			t.Skipf("loopback MTU %d exceeds the 65535-byte IPv4 datagram limit, so no oversize packet can be built", mtu)
		}
		id, release := p.acquireTraceID()
		defer release()
		if id < 0 {
			t.Fatal("trace IDs exhausted")
		}
		dst := &net.IPAddr{IP: net.ParseIP("127.0.0.1")}

		ok, _, err := p.canSendPayload(ctx, dst, want, id)
		if err != nil || !ok {
			t.Fatalf("payload %d (fits MTU %d): ok=%v err=%v, want ok=true err=nil", want, mtu, ok, err)
		}
		ok, _, err = p.canSendPayload(ctx, dst, want+1, id)
		if err != nil || ok {
			t.Fatalf("payload %d (exceeds MTU %d): ok=%v err=%v, want ok=false err=nil", want+1, mtu, ok, err)
		}
	})
}
