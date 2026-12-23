package pinger

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"time"

	"github.com/nagayon-935/mping/internal/stats"
)

// resolveTimeout bounds each target DNS resolution and route-selection dial.
// Context-aware resolvers receive this deadline directly; explicitly injected
// context-free hooks use a bounded wait. A var so tests can shorten the wait.
var resolveTimeout = 5 * time.Second

// ResolveIPAddrContext resolves an address using the requested family while
// preserving IPv6 zones. Literal IPs are parsed directly (keeping any zone);
// hostnames go through LookupIP so "ip4"/"ip6" query only A/AAAA and a slow
// answer for the other family cannot stall or time out the lookup.
func ResolveIPAddrContext(ctx context.Context, resolver *net.Resolver, network, address string) (*net.IPAddr, error) {
	if network != "ip" && network != "ip4" && network != "ip6" {
		return nil, net.UnknownNetworkError(network)
	}
	if lit, err := netip.ParseAddr(address); err == nil {
		return pickIPAddr(network, address, []net.IPAddr{{IP: lit.AsSlice(), Zone: lit.Zone()}})
	}
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	ips, err := resolver.LookupIP(ctx, network, address)
	if err != nil {
		return nil, err
	}
	addrs := make([]net.IPAddr, len(ips))
	for i, ip := range ips {
		addrs[i] = net.IPAddr{IP: ip}
	}
	return pickIPAddr(network, address, addrs)
}

// ResolveUsableIPAddrContext lets the OS and net.Dialer's address ordering
// select an address with a usable route and source. UDP connect performs
// local route selection only: no datagram or reachability probe is sent.
// Literal IPs keep their explicitly requested family, even without a route.
func ResolveUsableIPAddrContext(ctx context.Context, resolver *net.Resolver, network, address string, bind BindConfig) (*net.IPAddr, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var udpNetwork string
	switch network {
	case "ip":
		udpNetwork = "udp"
	case "ip4":
		udpNetwork = "udp4"
	case "ip6":
		udpNetwork = "udp6"
	default:
		return nil, net.UnknownNetworkError(network)
	}
	if _, err := netip.ParseAddr(address); err == nil {
		return ResolveIPAddrContext(ctx, resolver, network, address)
	}
	dialer := NewBoundDialer("udp", resolveTimeout, bind)
	dialer.Resolver = resolver
	conn, err := dialer.DialContext(ctx, udpNetwork, net.JoinHostPort(address, "9"))
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	remote, ok := conn.RemoteAddr().(*net.UDPAddr)
	if !ok {
		return nil, fmt.Errorf("unexpected route-selection address %T", conn.RemoteAddr())
	}
	return &net.IPAddr{IP: remote.IP, Zone: remote.Zone}, nil
}

// pickIPAddr preserves the resolver/OS order within the requested family.
func pickIPAddr(network, address string, addrs []net.IPAddr) (*net.IPAddr, error) {
	for _, addr := range addrs {
		if network == "ip4" && addr.IP.To4() == nil || network == "ip6" && addr.IP.To4() != nil {
			continue
		}
		return &addr, nil
	}
	return nil, &net.DNSError{Err: "no suitable address", Name: address, IsNotFound: true}
}

// Honor both the operation's cancellation and the pinger lifetime. Legacy
// resolver test doubles have no context parameter, so retain a bounded wait
// around them; production resolvers also receive the deadline directly.
func (p *Pinger) resolveIPAddrContext(ctx context.Context, network, address string) (*net.IPAddr, error) {
	if p.stopped() {
		return nil, errPingerStopped
	}
	ctx, cancel := p.lookupContext(ctx, resolveTimeout)
	defer cancel()
	select {
	case <-ctx.Done():
		if p.stopped() {
			return nil, errPingerStopped
		}
		return nil, ctx.Err()
	case <-p.done:
		return nil, errPingerStopped
	default:
	}
	if p.resolveWithContext != nil {
		addr, err := p.resolveWithContext(ctx, network, address)
		if p.stopped() {
			return nil, errPingerStopped
		}
		return addr, err
	}
	// Compatibility adapter for explicitly injected context-free resolvers.
	// Such hooks cannot be cancelled; their owner must arrange their return.
	type result struct {
		addr *net.IPAddr
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		addr, err := p.resolveIPAddr(network, address)
		ch <- result{addr, err}
	}()
	select {
	case r := <-ch:
		return r.addr, r.err
	case <-p.done:
		return nil, errPingerStopped
	case <-ctx.Done():
		if p.stopped() {
			return nil, errPingerStopped
		}
		return nil, fmt.Errorf("dns resolution for %q: %w", address, ctx.Err())
	}
}

// resolveTargetContext looks up t's address and records it, or returns nil. A
// failed lookup counts as a lost probe, because nothing can be sent without an
// address. refresh says the worker already has one: probes go on to it and
// record their own results, so a failed lookup is no loss.
func (p *Pinger) resolveTargetContext(ctx context.Context, t *stats.TargetStats, refresh bool) *net.IPAddr {
	probe := t.NewProbe()
	addr, err := p.resolveIPAddrContext(ctx, "ip", t.ResolveAddress())
	if ctx.Err() != nil {
		return nil
	}
	if refresh && (err != nil || addr == nil) {
		return nil
	}
	if err != nil {
		// A stop is not a ping failure: recording one here would inflate
		// the loss count printed by printExitSummary on the way out.
		//
		// Everything else collapses to a generic "DNS Error" on purpose:
		// LastError is surfaced in a narrow TUI column, so the detail
		// resolveIPAddrContext formats (which host, which timeout) is
		// deliberately dropped here rather than truncated on screen.
		if !errors.Is(err, errPingerStopped) {
			probe.OnFailure("DNS Error")
		}
		return nil
	}
	if addr == nil {
		probe.OnFailure("DNS Error")
		return nil
	}
	ipStr := addr.String()
	t.SetIP(ipStr)
	if p.AsnEnabled {
		p.wg.Go(func() {
			p.lookupASN(ctx, t, ipStr)
		})
	}
	if p.PtrEnabled {
		p.wg.Go(func() {
			p.lookupPTR(ctx, t, ipStr)
		})
	}
	return addr
}

// ResolveTarget selects the usable destination family before startup discovery.
func (p *Pinger) ResolveTarget(ctx context.Context, dest string) (*net.IPAddr, error) {
	return p.resolveIPAddrContext(ctx, "ip", dest)
}
