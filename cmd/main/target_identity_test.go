package main

import (
	"context"
	"net"
	"testing"

	"github.com/nagayon-935/mping/internal/pinger"
)

func TestResolverHonorsConfiguredFamily(t *testing.T) {
	for _, network := range []string{"ip4", "ip6"} {
		for _, pinned := range []bool{false, true} {
			for _, address := range []string{"127.0.0.1", "::1"} {
				spec := targetSpec{Host: address}
				if pinned {
					spec = targetSpec{Host: "example.invalid", PinnedIP: address}
				}
				cfg := config{dnsServer: "127.0.0.1"}
				target := newTarget(spec, cfg)
				opts := buildPingerOptions(cfg, pinger.BindConfig{}, network, net.DefaultResolver)
				got, err := opts.ResolveIPAddrContext(context.Background(), "ip", target.ResolveAddress())
				wantValid := (network == "ip4") == (net.ParseIP(address).To4() != nil)
				if (err == nil) != wantValid {
					t.Fatalf("%s address=%s pinned=%v got=%v err=%v", network, address, pinned, got, err)
				}
			}
		}
	}
	opts := buildPingerOptions(config{}, pinger.BindConfig{}, "ip6", nil)
	addr, err := opts.ResolveIPAddrContext(context.Background(), "ip", "fe80::1%test0")
	if err != nil || addr.Zone != "test0" {
		t.Fatalf("IPv6 zone lost: %v %v", addr, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := opts.ResolveIPAddrContext(ctx, "ip", "cancelled.invalid"); err == nil {
		t.Fatal("canceled lookup succeeded")
	}
}
