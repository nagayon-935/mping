package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"time"

	"github.com/nagayon-935/mping/internal/pinger"
)

// resolveNetwork selects the requested family, falling back to the source
// address family and then dual-stack resolution.
func resolveNetwork(cfg config) string {
	if cfg.ipv4Only {
		return "ip4"
	}
	if cfg.ipv6Only {
		return "ip6"
	}
	if source, err := netip.ParseAddr(cfg.sourceAddr); err == nil {
		if source.Unmap().Is4() {
			return "ip4"
		}
		return "ip6"
	}
	return "ip"
}

// classifySourceIP returns the bind address and the matching display hint.
func classifySourceIP(bindIP string) (bind, v4, v6 string) {
	if ip, err := netip.ParseAddr(bindIP); err == nil {
		ip = ip.Unmap()
		norm := ip.String()
		if ip.Is6() {
			return norm, "", norm
		}
		return norm, norm, ""
	}
	return bindIP, bindIP, ""
}

// determineSourceIPs chooses an explicit source or interface addresses,
// otherwise detecting display hints from routes to hosts. In dual-stack
// interface mode the bind IP stays empty so the OS selects it per destination.
func determineSourceIPs(cfg config, hosts []targetSpec) (bindIP, displayIPv4, displayIPv6 string, err error) {
	if cfg.sourceAddr != "" {
		bind, v4, v6 := classifySourceIP(cfg.sourceAddr)
		return bind, v4, v6, nil
	}
	if cfg.ifaceName != "" {
		if !cfg.ipv4Only && !cfg.ipv6Only {
			v4, err4 := getInterfaceIPFn(cfg.ifaceName, false)
			v6, err6 := getInterfaceIPFn(cfg.ifaceName, true)
			if err4 != nil && err6 != nil {
				return "", "", "", fmt.Errorf("no usable address on interface %s: %w", cfg.ifaceName, errors.Join(err4, err6))
			}
			// Bind the interface, leaving source/family selection to the OS
			// for each destination rather than pinning every target to IPv4.
			if len(hosts) > 0 {
				detected4, detected6 := detectInterfaceSourceIPs(hosts, cfg.ifaceName, newDetectResolver(cfg))
				if detected4 != "" {
					v4 = detected4
				}
				if detected6 != "" {
					v6 = detected6
				}
			}
			return "", v4, v6, nil
		}
		ip, err := getInterfaceIPFn(cfg.ifaceName, cfg.ipv6Only)
		if err != nil {
			return "", "", "", err
		}
		bind, v4, v6 := classifySourceIP(ip)
		return bind, v4, v6, nil
	}

	displaySourceIPv4, displaySourceIPv6 := detectAutoSourceIPs(hosts, newDetectResolver(cfg), !cfg.ipv6Only, !cfg.ipv4Only)
	return "", displaySourceIPv4, displaySourceIPv6, nil
}

// newCustomResolver returns a *net.Resolver for --dns-server, or
// net.DefaultResolver when it's unset. bind carries the -S source address and
// -I interface name so name resolution leaves the host by the same path as
// the ICMP probes and the port/HTTP checks; it only takes effect once
// dnsServer picks a specific server to dial — the net.DefaultResolver
// fallback can't be steered this way, so bind is a no-op in that case.
// newResolverDialer is a seam over pinger.NewBoundDialer so tests can observe
// the bind each DNS transport is dialed with.
var newResolverDialer = pinger.NewBoundDialer

func newCustomResolver(dnsServer string, bind pinger.BindConfig) *net.Resolver {
	if dnsServer == "" {
		return net.DefaultResolver
	}
	host, port, err := net.SplitHostPort(dnsServer)
	if err != nil {
		host = dnsServer
		port = "53"
	}
	dnsAddress := net.JoinHostPort(host, port)
	return &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			// Go retries over TCP when a UDP answer is truncated, so the
			// requested network must be honored rather than forced to UDP.
			nw := "udp"
			if strings.HasPrefix(network, "tcp") {
				nw = "tcp"
			}
			return newResolverDialer(nw, 2*time.Second, bind).DialContext(ctx, nw, dnsAddress)
		},
	}
}
