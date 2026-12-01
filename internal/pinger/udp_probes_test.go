package pinger

import (
	"bytes"
	"context"
	"encoding/binary"
	"testing"
	"time"
)

func TestUDPProbePayload_KnownPorts(t *testing.T) {
	tests := []struct {
		name    string
		port    int
		wantLen int
		check   func(t *testing.T, p []byte)
	}{
		{"DNS", 53, 17, checkDNSQuery},
		{"mDNS", 5353, 17, checkDNSQuery},
		{"NTP", 123, 48, func(t *testing.T, p []byte) {
			if p[0] != 0x23 { // LI=0, VN=4, Mode=3 (client)
				t.Errorf("NTP first byte = %#x, want 0x23", p[0])
			}
		}},
		{"STUN", 3478, 20, func(t *testing.T, p []byte) {
			if binary.BigEndian.Uint16(p[0:2]) != 0x0001 || binary.BigEndian.Uint16(p[2:4]) != 0 {
				t.Errorf("STUN header = % x, want Binding Request with zero length", p[:4])
			}
			if binary.BigEndian.Uint32(p[4:8]) != 0x2112A442 {
				t.Errorf("STUN magic cookie = % x", p[4:8])
			}
		}},
		{"QUIC", 443, 1200, checkQUICVersionProbe},
		{"DoQ", 853, 1200, checkQUICVersionProbe},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Act
			p := udpProbePayload(tt.port)

			// Assert
			if len(p) != tt.wantLen {
				t.Fatalf("len = %d, want %d", len(p), tt.wantLen)
			}
			tt.check(t, p)
		})
	}
}

func TestUDPProbePayload_UnknownPortsSendEmptyDatagram(t *testing.T) {
	for _, port := range []int{9, 161, 500, 51820} {
		if p := udpProbePayload(port); len(p) != 0 {
			t.Errorf("udpProbePayload(%d) = % x, want empty", port, p)
		}
	}
}

func TestUDPProbePayload_ReturnsIndependentCopies(t *testing.T) {
	// Arrange
	a := udpProbePayload(53)

	// Act: a caller scribbling on its payload must not affect later probes.
	a[0] ^= 0xff

	// Assert
	if b := udpProbePayload(53); b[0] == a[0] {
		t.Error("udpProbePayload returned a shared slice")
	}
}

func checkDNSQuery(t *testing.T, p []byte) {
	t.Helper()
	if flags := binary.BigEndian.Uint16(p[2:4]); flags != 0x0100 {
		t.Errorf("DNS flags = %#x, want standard query with RD", flags)
	}
	if qd := binary.BigEndian.Uint16(p[4:6]); qd != 1 {
		t.Errorf("DNS QDCOUNT = %d, want 1", qd)
	}
	// Question: root name, type NS, class IN.
	if !bytes.Equal(p[12:], []byte{0x00, 0x00, 0x02, 0x00, 0x01}) {
		t.Errorf("DNS question = % x", p[12:])
	}
}

func checkQUICVersionProbe(t *testing.T, p []byte) {
	t.Helper()
	if p[0]&0xC0 != 0xC0 {
		t.Errorf("first byte %#x lacks long-header and fixed bits", p[0])
	}
	// A reserved 0x?a?a?a?a version makes a server answer with Version
	// Negotiation (RFC 9000 §6, §15).
	if v := binary.BigEndian.Uint32(p[1:5]); v&0x0f0f0f0f != 0x0a0a0a0a {
		t.Errorf("version %#x is not a reserved negotiation version", v)
	}
	if p[5] != 8 || p[14] != 0 {
		t.Errorf("DCID len = %d, SCID len = %d; want 8 and 0", p[5], p[14])
	}
}

func TestCheckUDP_SendsPayloadAndAcceptsLargeReply(t *testing.T) {
	// Arrange: the server answers only the expected probe, with a reply far
	// larger than one byte (Windows fails short reads of a datagram).
	srv := udpListener(t)
	payload := udpProbePayload(53)
	go func() {
		buf := make([]byte, 2048)
		n, from, err := srv.ReadFrom(buf)
		if err != nil || !bytes.Equal(buf[:n], payload) {
			return
		}
		_, _ = srv.WriteTo(make([]byte, 1400), from)
	}()

	// Act
	status, _ := checkUDP(context.Background(), NewBoundDialer("udp", time.Second, BindConfig{}), srv.LocalAddr().String(), payload, time.Second)

	// Assert
	if status != "Open" {
		t.Fatalf("checkUDP = %q, want Open", status)
	}
}
