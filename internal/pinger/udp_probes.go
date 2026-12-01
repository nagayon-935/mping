package pinger

import (
	"encoding/binary"
	"slices"
)

// UDP has no handshake, so an empty datagram only tells Open from Closed when
// the service happens to answer garbage — most well-known services drop it
// silently and the port reads as Open|Filtered. For a few common services
// checkUDP instead sends a minimal, side-effect-free request that any
// implementation answers, so a listening service reads as Open.
//
// Deliberately absent: SNMP (a request must carry a community string, and a
// wrong one raises authentication-failure traps on network devices) and any
// protocol whose request changes server state.
var udpProbes = map[int][]byte{
	53:   dnsRootNSQuery(), // DNS
	5353: dnsRootNSQuery(), // mDNS (answers unicast legacy queries)
	123:  ntpClientRequest(),
	3478: stunBindingRequest(),
	443:  quicVersionProbe(), // QUIC / HTTP/3
	853:  quicVersionProbe(), // DNS over QUIC
}

// udpProbePayload returns the datagram checkUDP sends to port: a protocol
// request for the services in udpProbes, otherwise an empty datagram. The
// result is a fresh copy the caller may keep or modify.
func udpProbePayload(port int) []byte {
	return slices.Clone(udpProbes[port])
}

// dnsRootNSQuery is a recursive-desired query for the root zone's NS records.
// Any DNS server answers it — at worst with REFUSED — and that answer is all
// the check needs.
func dnsRootNSQuery() []byte {
	return []byte{
		0x6d, 0x70, // ID ("mp")
		0x01, 0x00, // flags: standard query, RD
		0x00, 0x01, // QDCOUNT
		0x00, 0x00, // ANCOUNT
		0x00, 0x00, // NSCOUNT
		0x00, 0x00, // ARCOUNT
		0x00,       // QNAME: root
		0x00, 0x02, // QTYPE: NS
		0x00, 0x01, // QCLASS: IN
	}
}

// ntpClientRequest is an NTPv4 client-mode packet (RFC 5905) with every other
// field zero, the same request ntpdate/sntp send.
func ntpClientRequest() []byte {
	p := make([]byte, 48)
	p[0] = 0x23 // LI=0, VN=4, Mode=3 (client)
	return p
}

// stunBindingRequest is an attribute-less STUN Binding Request (RFC 8489).
func stunBindingRequest() []byte {
	p := make([]byte, 20)
	binary.BigEndian.PutUint16(p[0:2], 0x0001)     // Binding Request
	binary.BigEndian.PutUint16(p[2:4], 0)          // message length
	binary.BigEndian.PutUint32(p[4:8], 0x2112A442) // magic cookie
	copy(p[8:20], "mping-probe!")                  // 96-bit transaction ID
	return p
}

// quicVersionProbe is a long-header packet carrying a reserved version, which
// a QUIC server answers with Version Negotiation without creating any
// connection state (RFC 9000 §6). Servers only answer datagrams of at least
// 1200 bytes (§14.1), hence the padding.
func quicVersionProbe() []byte {
	p := make([]byte, 1200)
	p[0] = 0xC0                                    // long header, fixed bit
	binary.BigEndian.PutUint32(p[1:5], 0x1a2a3a4a) // reserved for negotiation (§15)
	p[5] = 8                                       // DCID length
	copy(p[6:14], "mpingdc!")                      // DCID
	p[14] = 0                                      // SCID length
	return p
}
