package main

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/nagayon-935/mping/internal/pinger"
)

// ipNetAddr builds a *net.IPNet as returned by (*net.Interface).Addrs() for
// the given CIDR string, e.g. "fe80::1/64" or "192.168.1.10/24".
func ipNetAddr(t *testing.T, cidr string) net.Addr {
	t.Helper()
	ip, ipnet, err := net.ParseCIDR(cidr)
	if err != nil {
		t.Fatalf("ParseCIDR(%q): %v", cidr, err)
	}
	return &net.IPNet{IP: ip, Mask: ipnet.Mask}
}

func TestSelectInterfaceIP(t *testing.T) {
	tests := []struct {
		name      string
		addrCIDRs []string
		ifaceName string
		wantIPv6  bool
		wantIP    string
		wantErr   bool
	}{
		{
			name:      "IPv6 link-local first, global unicast present -> global wins",
			addrCIDRs: []string{"fe80::15:1516:a471:9b86/64", "2001:db8::1/64"},
			ifaceName: "en0",
			wantIPv6:  true,
			wantIP:    "2001:db8::1",
		},
		{
			name:      "IPv6 link-local only -> zone appended",
			addrCIDRs: []string{"fe80::15:1516:a471:9b86/64"},
			ifaceName: "en0",
			wantIPv6:  true,
			wantIP:    "fe80::15:1516:a471:9b86%en0",
		},
		{
			name:      "IPv6 ULA beats link-local",
			addrCIDRs: []string{"fe80::1/64", "fd00::1/8"},
			ifaceName: "en0",
			wantIPv6:  true,
			wantIP:    "fd00::1",
		},
		{
			name:      "IPv6 global unicast beats ULA",
			addrCIDRs: []string{"fd00::1/8", "2001:db8::1/64"},
			ifaceName: "en0",
			wantIPv6:  true,
			wantIP:    "2001:db8::1",
		},
		{
			name:      "IPv6 loopback ignored",
			addrCIDRs: []string{"::1/128", "fe80::1/64"},
			ifaceName: "en0",
			wantIPv6:  true,
			wantIP:    "fe80::1%en0",
		},
		{
			name:      "IPv4 existing behavior: first non-loopback address wins",
			addrCIDRs: []string{"127.0.0.1/8", "192.168.1.10/24", "10.0.0.5/24"},
			ifaceName: "eth0",
			wantIPv6:  false,
			wantIP:    "192.168.1.10",
		},
		{
			name:      "only loopback addresses -> error",
			addrCIDRs: []string{"127.0.0.1/8"},
			ifaceName: "lo",
			wantIPv6:  false,
			wantErr:   true,
		},
		{
			name:      "no IPv6 address on interface -> error",
			addrCIDRs: []string{"192.168.1.10/24"},
			ifaceName: "eth0",
			wantIPv6:  true,
			wantErr:   true,
		},
		{
			name:      "no IPv4 address on interface -> error",
			addrCIDRs: []string{"2001:db8::1/64"},
			ifaceName: "eth0",
			wantIPv6:  false,
			wantErr:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			addrs := make([]net.Addr, 0, len(tt.addrCIDRs))
			for _, cidr := range tt.addrCIDRs {
				addrs = append(addrs, ipNetAddr(t, cidr))
			}

			got, err := selectInterfaceIP(addrs, tt.ifaceName, tt.wantIPv6)

			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error, got IP %q", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tt.wantIP {
				t.Errorf("selectInterfaceIP() = %q, want %q", got, tt.wantIP)
			}
		})
	}
}

func TestGetInterfaceIP_LookupFailure(t *testing.T) {
	lookupErr := errors.New("not found")
	stubInterfaceByName(t, func(string) (*net.Interface, error) { return nil, lookupErr })

	_, err := getInterfaceIP("nonexistent0", true)

	if !errors.Is(err, lookupErr) {
		t.Errorf("getInterfaceIP error = %v, want it to wrap the lookup error", err)
	}
}

// stubInterfaceByName swaps the interface lookup seam for the test.
func stubInterfaceByName(t *testing.T, fn func(string) (*net.Interface, error)) {
	t.Helper()
	orig := interfaceByName
	interfaceByName = fn
	t.Cleanup(func() { interfaceByName = orig })
}

// stubOutboundIP swaps the outbound-address probe seam for the test.
func stubOutboundIP(t *testing.T, fn func(remote, network string) string) {
	t.Helper()
	orig := getPreferredOutboundIPFn
	getPreferredOutboundIPFn = fn
	t.Cleanup(func() { getPreferredOutboundIPFn = orig })
}

func TestGetInterfaceMTU(t *testing.T) {
	tests := []struct {
		name       string
		ifaceName  string
		sourceIP   string
		lookup     func(string) (*net.Interface, error)
		interfaces func() ([]net.Interface, error)
		wantMTU    int
		wantErr    bool
	}{
		{
			name:      "named interface reports its MTU",
			ifaceName: "eth0",
			lookup: func(name string) (*net.Interface, error) {
				if name == "eth0" {
					return &net.Interface{MTU: 1400}, nil
				}
				return nil, errors.New("not found")
			},
			wantMTU: 1400,
		},
		{
			name:      "unknown interface is an error",
			ifaceName: "no-such-iface",
			lookup:    func(string) (*net.Interface, error) { return nil, errors.New("not found") },
			wantErr:   true,
		},
		{
			name:       "source IP: interface listing failure is an error",
			sourceIP:   "192.0.2.1",
			interfaces: func() ([]net.Interface, error) { return nil, errors.New("list failed") },
			wantErr:    true,
		},
		{
			name:     "source IP owned by no interface is an error",
			sourceIP: "192.0.2.1",
			interfaces: func() ([]net.Interface, error) {
				return []net.Interface{{Name: "eth1", MTU: 1300}}, nil
			},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.lookup != nil {
				stubInterfaceByName(t, tt.lookup)
			}
			if tt.interfaces != nil {
				orig := netInterfaces
				netInterfaces = tt.interfaces
				t.Cleanup(func() { netInterfaces = orig })
			}

			mtu, err := getInterfaceMTU(tt.ifaceName, tt.sourceIP, "", literalResolver, "ip")

			if (err != nil) != tt.wantErr {
				t.Fatalf("getInterfaceMTU error = %v, wantErr %v", err, tt.wantErr)
			}
			if mtu != tt.wantMTU {
				t.Errorf("getInterfaceMTU = %d, want %d", mtu, tt.wantMTU)
			}
		})
	}
}

func TestGetPreferredOutboundIP_Localhost(t *testing.T) {
	ip := getPreferredOutboundIP("127.0.0.1", "udp4")
	if ip == "" {
		t.Skip("no outbound IP detected in this environment")
	}
	if net.ParseIP(ip) == nil {
		t.Fatalf("expected valid IP, got %q", ip)
	}
}

func TestResolveNetwork(t *testing.T) {
	tests := []struct {
		name string
		cfg  config
		want string
	}{
		{"-4 forces ip4", config{ipv4Only: true}, "ip4"},
		{"-6 forces ip6", config{ipv6Only: true}, "ip6"},
		{"automatic is selected per destination", config{}, "ip"},
		{"IPv4 source restricts DNS family", config{sourceAddr: "192.0.2.1"}, "ip4"},
		{"IPv6 source restricts DNS family", config{sourceAddr: "2001:db8::1"}, "ip6"},
		{"scoped IPv6 source restricts DNS family", config{sourceAddr: "fe80::1%en0"}, "ip6"},
		{"interface alone allows both families", config{ifaceName: "en0"}, "ip"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stubOutboundIP(t, func(string, string) string {
				t.Fatal("family selection must not probe an unrelated external host")
				return ""
			})

			if got := resolveNetwork(tt.cfg); got != tt.want {
				t.Fatalf("resolveNetwork() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestDetectAutoSourceIPs(t *testing.T) {
	routes := func(remote, network string) string {
		switch network {
		case "udp4":
			return "10.0.0.2"
		case "udp6":
			return "2001:db8::2"
		}
		return ""
	}
	noRoute := func(string, string) string { return "" }
	tests := []struct {
		name      string
		specs     []targetSpec
		probe     func(remote, network string) string
		want4     string
		want6     string
		wantProbe bool // whether the probe is expected to be consulted at all
	}{
		{"IPv4 target yields only a v4 source", []targetSpec{{Host: "192.0.2.1"}}, routes, "10.0.0.2", "", true},
		{"IPv6 target yields only a v6 source", []targetSpec{{Host: "2001:db8::1"}}, routes, "", "2001:db8::2", true},
		{"pinned IP is used instead of the hostname", []targetSpec{{Host: "localhost", PinnedIP: "192.0.2.1"}}, routes, "10.0.0.2", "", true},
		{"both families found across targets", []targetSpec{{Host: "192.0.2.1"}, {Host: "2001:db8::1"}}, routes, "10.0.0.2", "2001:db8::2", true},
		{"no route leaves both empty", []targetSpec{{Host: "192.0.2.1"}, {Host: "2001:db8::1"}}, noRoute, "", "", true},
		{"unresolvable host never reaches the probe", []targetSpec{{Host: "invalid.invalid"}}, routes, "", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			probed := false
			stubOutboundIP(t, func(remote, network string) string {
				probed = true
				return tt.probe(remote, network)
			})

			got4, got6 := detectAutoSourceIPs(tt.specs, literalResolver, true, true)

			if got4 != tt.want4 || got6 != tt.want6 {
				t.Errorf("detectAutoSourceIPs() = (%q, %q), want (%q, %q)", got4, got6, tt.want4, tt.want6)
			}
			if probed != tt.wantProbe {
				t.Errorf("probe consulted = %v, want %v", probed, tt.wantProbe)
			}
		})
	}
}

// TestGetInterfaceIP_LoopbackAddressesAreSkipped runs getInterfaceIP against
// the machine's real loopback interface (so Addrs() is exercised end to end):
// loopback addresses are never usable as a source, hence no address is found.
func TestGetInterfaceIP_LoopbackAddressesAreSkipped(t *testing.T) {
	ifaces, err := net.Interfaces()
	if err != nil {
		t.Skipf("cannot list interfaces: %v", err)
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagLoopback == 0 {
			continue
		}
		got, err := getInterfaceIP(iface.Name, false)
		if err == nil || !strings.Contains(err.Error(), "no IPv4 address found") {
			t.Fatalf("getInterfaceIP(%q) = %q, %v; want a no-IPv4-address error", iface.Name, got, err)
		}
		return
	}
	t.Skip("no loopback interface found")
}

// literalResolver resolves IP literals only, like a resolver with no DNS.
func literalResolver(network, host string) (*net.IPAddr, error) {
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return nil, errors.New("no such host")
	}
	if network == "ip4" && !ip.Unmap().Is4() || network == "ip6" && ip.Unmap().Is4() {
		return nil, errors.New("no address in family")
	}
	return &net.IPAddr{IP: ip.AsSlice(), Zone: ip.Zone()}, nil
}

// Source detection resolves hostnames through the resolver it is given
// (the -d server when set), and only in the families still allowed.
func TestDetectSourceIPs_ResolvesThroughTheGivenResolverAndFamily(t *testing.T) {
	var lookups []string
	resolve := func(network, host string) (*net.IPAddr, error) {
		lookups = append(lookups, network+" "+host)
		return &net.IPAddr{IP: net.ParseIP("192.0.2.10")}, nil
	}
	var probed []string
	probe := func(remote, network string) string {
		probed = append(probed, network+" "+remote)
		return "10.0.0.2"
	}

	got4, got6 := detectSourceIPs([]targetSpec{{Host: "internal.example"}}, probe, resolve, true, false)

	if got4 != "10.0.0.2" || got6 != "" {
		t.Fatalf("sources = (%q, %q), want (10.0.0.2, \"\")", got4, got6)
	}
	if !slices.Equal(lookups, []string{"ip4 internal.example"}) {
		t.Fatalf("lookups = %v, want only an IPv4 lookup through the given resolver", lookups)
	}
	if !slices.Equal(probed, []string{"udp4 192.0.2.10"}) {
		t.Fatalf("probes = %v", probed)
	}
}

// MTU inference resolves the first host through the given resolver too and
// probes the route to the resulting address, never the bare hostname.
func TestGetInterfaceMTU_ResolvesTheFirstHostThroughTheGivenResolver(t *testing.T) {
	var lookups []string
	resolve := func(network, host string) (*net.IPAddr, error) {
		lookups = append(lookups, network+" "+host)
		return &net.IPAddr{IP: net.ParseIP("192.0.2.10")}, nil
	}
	var remotes []string
	stubOutboundIP(t, func(remote, _ string) string {
		remotes = append(remotes, remote)
		return ""
	})

	_, _ = getInterfaceMTU("", "", "internal.example", resolve, "ip4")

	if !slices.Equal(lookups, []string{"ip4 internal.example"}) {
		t.Fatalf("lookups = %v", lookups)
	}
	if !slices.Equal(remotes, []string{"192.0.2.10"}) {
		t.Fatalf("route probed to %v, want the resolved address", remotes)
	}
}

// Detection resolves through the same dial-based route selection the pinger
// uses, so a first address without a route cannot hide a later usable one.
func TestNewDetectResolver_UsesUsableAddressSelection(t *testing.T) {
	orig := resolveUsableFn
	t.Cleanup(func() { resolveUsableFn = orig })
	var gotNetwork, gotHost string
	var gotResolver *net.Resolver
	resolveUsableFn = func(_ context.Context, r *net.Resolver, network, address string, _ pinger.BindConfig) (*net.IPAddr, error) {
		gotResolver, gotNetwork, gotHost = r, network, address
		return &net.IPAddr{IP: net.ParseIP("198.51.100.7")}, nil
	}
	resolve := newDetectResolver(config{dnsServer: "192.0.2.53"})

	addr, err := resolve("ip4", "multi.example")

	if err != nil || addr.String() != "198.51.100.7" {
		t.Fatalf("resolve = %v, %v; want the usable address", addr, err)
	}
	if gotNetwork != "ip4" || gotHost != "multi.example" {
		t.Errorf("usable selection got (%q, %q), want (ip4, multi.example)", gotNetwork, gotHost)
	}
	if gotResolver == nil || gotResolver == net.DefaultResolver {
		t.Errorf("resolver = %v, want the -d custom resolver", gotResolver)
	}
}
