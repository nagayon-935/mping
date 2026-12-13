package main

import (
	"context"
	"fmt"
	"net"
	"time"

	"github.com/nagayon-935/mping/internal/pinger"
)

var (
	getInterfaceIPFn = getInterfaceIP
	interfaceByName  = net.InterfaceByName
	netInterfaces    = net.Interfaces
)

// getInterfaceIP selects a non-loopback address on the named interface.
func getInterfaceIP(ifaceName string, wantIPv6 bool) (string, error) {
	iface, err := interfaceByName(ifaceName)
	if err != nil {
		return "", fmt.Errorf("lookup interface %q: %w", ifaceName, err)
	}
	addrs, err := iface.Addrs()
	if err != nil {
		return "", fmt.Errorf("get addresses for interface %q: %w", ifaceName, err)
	}
	return selectInterfaceIP(addrs, ifaceName, wantIPv6)
}

// IPv6 address selection priority for a given interface, lower is more
// preferred. Global unicast addresses are used first, then Unique Local
// Addresses (RFC 4193), and link-local addresses only as a last resort.
const (
	ipv6RankGlobalUnicast = iota
	ipv6RankULA
	ipv6RankLinkLocal
)

// isUniqueLocalAddr reports whether ip falls within the IPv6 Unique Local
// Address range fc00::/7 (RFC 4193).
func isUniqueLocalAddr(ip net.IP) bool {
	ip16 := ip.To16()
	if ip16 == nil {
		return false
	}
	return ip16[0]&0xfe == 0xfc
}

// ipv6AddrRank classifies an IPv6 address for source-address selection.
func ipv6AddrRank(ip net.IP) int {
	switch {
	case ip.IsLinkLocalUnicast():
		return ipv6RankLinkLocal
	case isUniqueLocalAddr(ip):
		return ipv6RankULA
	default:
		return ipv6RankGlobalUnicast
	}
}

// selectInterfaceIP picks the most appropriate address of the requested
// family from addrs, the set of addresses assigned to interface ifaceName.
//
// For IPv4, it returns the first non-loopback address found.
//
// For IPv6, an interface commonly carries several addresses at once
// (link-local, ULA, global unicast, RFC 4941 temporary addresses). Global
// unicast is preferred, then ULA, then link-local. Because a link-local
// address is only valid for binding when qualified with a zone (e.g.
// "fe80::1%en0"), the interface's zone is appended whenever link-local is
// the only option.
func selectInterfaceIP(addrs []net.Addr, ifaceName string, wantIPv6 bool) (string, error) {
	bestRank := -1
	var best net.IP

	for _, addr := range addrs {
		ipnet, ok := addr.(*net.IPNet)
		if !ok || ipnet.IP.IsLoopback() {
			continue
		}
		isV4 := ipnet.IP.To4() != nil
		if wantIPv6 == isV4 {
			continue
		}
		if !wantIPv6 {
			return ipnet.IP.String(), nil
		}

		rank := ipv6AddrRank(ipnet.IP)
		if bestRank == -1 || rank < bestRank {
			bestRank = rank
			best = ipnet.IP
		}
	}

	if best != nil {
		if bestRank == ipv6RankLinkLocal {
			return best.String() + "%" + ifaceName, nil
		}
		return best.String(), nil
	}

	ver := "IPv4"
	if wantIPv6 {
		ver = "IPv6"
	}
	return "", fmt.Errorf("no %s address found for interface %s", ver, ifaceName)
}

// getInterfaceMTU uses the named interface or finds the interface owning
// sourceIP. With no source it probes the route to firstHost for a local IP.
func getInterfaceMTU(ifaceName, sourceIP, firstHost string, resolve hostResolver, network string) (int, error) {
	if ifaceName != "" {
		iface, err := interfaceByName(ifaceName)
		if err != nil {
			return 0, fmt.Errorf("get interface %q: %w", ifaceName, err)
		}
		return iface.MTU, nil
	}

	lookupIP := sourceIP
	// Without an explicit source, a UDP route probe supplies the local IP
	// whose interface MTU is used below.
	if lookupIP == "" && firstHost != "" {
		// Resolve through resolve (the -d server, the selected family)
		// first: dialing the bare hostname would ask the system resolver.
		addr, err := resolve(network, firstHost)
		if err != nil {
			return 0, fmt.Errorf("resolve %s to infer MTU: %w", firstHost, err)
		}
		lookupIP = getPreferredOutboundIPFn(addr.String(), "udp")
	}
	if lookupIP == "" {
		return 0, fmt.Errorf("no interface to infer MTU from")
	}

	ifaces, err := netInterfaces()
	if err != nil {
		return 0, fmt.Errorf("list interfaces: %w", err)
	}
	for _, iface := range ifaces {
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			if ipnet, ok := addr.(*net.IPNet); ok {
				if ipnet.IP.String() == lookupIP {
					return iface.MTU, nil
				}
			}
		}
	}
	return 0, fmt.Errorf("interface for %s not found", lookupIP)
}

var getPreferredOutboundIPFn = getPreferredOutboundIP

// getPreferredOutboundIP determines the preferred local IP address for reaching a remote host.
func getPreferredOutboundIP(remoteAddr, network string) string {
	return getPreferredOutboundIPBound(remoteAddr, network, pinger.BindConfig{})
}

// getPreferredOutboundIPBound probes local UDP route selection with bind.
// network must be "udp", "udp4", or "udp6"; failures return an empty string.
func getPreferredOutboundIPBound(remoteAddr, network string, bind pinger.BindConfig) string {
	dialer := pinger.NewBoundDialer("udp", 200*time.Millisecond, bind)
	conn, err := dialer.Dial(network, net.JoinHostPort(remoteAddr, probePort))
	if err != nil {
		return ""
	}
	defer conn.Close()

	localAddr, ok := conn.LocalAddr().(*net.UDPAddr)
	if !ok {
		return ""
	}
	return localAddr.IP.String()
}

// detectResolveTimeout bounds each lookup made only to detect a source
// address or an interface MTU.
const detectResolveTimeout = 2 * time.Second

// hostResolver resolves host in network ("ip", "ip4" or "ip6") for route
// detection.
type hostResolver func(network, host string) (*net.IPAddr, error)

// resolveUsableFn is a seam over pinger.ResolveUsableIPAddrContext.
var resolveUsableFn = pinger.ResolveUsableIPAddrContext

// newDetectResolver selects a usable address through the -d server when one
// is set, with the same dial-based route selection the pinger uses, so an
// unroutable first address cannot hide a later usable one. Detection never
// sends target names to the system resolver behind its back, and each lookup
// gives up after detectResolveTimeout.
func newDetectResolver(cfg config) hostResolver {
	bind := checkerBindConfig(cfg, "")
	r := newCustomResolver(cfg.dnsServer, bind)
	return func(network, host string) (*net.IPAddr, error) {
		ctx, cancel := context.WithTimeout(context.Background(), detectResolveTimeout)
		defer cancel()
		return resolveUsableFn(ctx, r, network, host, bind)
	}
}

// detectAutoSourceIPs finds display hints using the default egress routes.
func detectAutoSourceIPs(specs []targetSpec, resolve hostResolver, want4, want6 bool) (src4, src6 string) {
	return detectSourceIPs(specs, getPreferredOutboundIPFn, resolve, want4, want6)
}

// detectInterfaceSourceIPs finds source hints with route probes bound to iface.
func detectInterfaceSourceIPs(specs []targetSpec, iface string, resolve hostResolver) (src4, src6 string) {
	return detectSourceIPs(specs, interfaceRouteProbe(iface), resolve, true, true)
}

// getPreferredOutboundIPBoundFn is a seam over getPreferredOutboundIPBound.
var getPreferredOutboundIPBoundFn = getPreferredOutboundIPBound

// interfaceRouteProbe returns a route probe bound to iface the way the ICMP
// sockets are, so it reports the source those probes leave with.
func interfaceRouteProbe(iface string) func(remote, network string) string {
	bind := checkerBindConfig(config{ifaceName: iface}, "")
	return func(remote, network string) string {
		return getPreferredOutboundIPBoundFn(remote, network, bind)
	}
}

// detectSourceIPs returns the first non-empty source hint for each wanted
// family, trying hosts in order until both are found or all hosts have been
// tried. Hosts are resolved with resolve, one family at a time.
func detectSourceIPs(specs []targetSpec, probe func(string, string) string, resolve hostResolver, want4, want6 bool) (src4, src6 string) {
	for _, spec := range specs {
		cleanHost := spec.resolveAddr()
		if want4 && src4 == "" {
			if ip, err := resolve("ip4", cleanHost); err == nil && ip != nil && ip.IP != nil {
				if out := probe(ip.IP.String(), "udp4"); out != "" {
					src4 = out
				}
			}
		}
		if want6 && src6 == "" {
			if ip, err := resolve("ip6", cleanHost); err == nil && ip != nil && ip.IP != nil {
				remote := ip.String()
				if out := probe(remote, "udp6"); out != "" {
					src6 = out
				}
			}
		}
		if (!want4 || src4 != "") && (!want6 || src6 != "") {
			break
		}
	}
	return src4, src6
}
