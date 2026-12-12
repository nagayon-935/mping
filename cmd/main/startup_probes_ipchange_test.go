package main

import (
	"context"
	"net"
	"testing"

	"github.com/nagayon-935/mping/internal/pinger"
	"github.com/nagayon-935/mping/internal/stats"
)

func TestDeferredIPv6PMTUIgnoresResultAfterTargetIPChanged(t *testing.T) {
	target := stats.NewTargetStats("v6.example")
	target.SetIP("2001:db8::1")
	probed := &net.IPAddr{IP: net.ParseIP("2001:db8::1")}
	fp := &fakePinger{discoverPathContext: func(context.Context, string) (pinger.PathMTUResult, error) {
		// DNS moves the target to a new address while the probe is in flight.
		target.SetIP("2001:db8::2")
		return pinger.PathMTUResult{IP: "2001:db8::1", MTU: 1500, Payload: 1452, Source: "os", Status: "probed"}, nil
	}}
	work := deferredIPv6PMTU(func(int) pingerController { return fp }, []*stats.TargetStats{target},
		[]pmtuOutcome{{addr: probed}}, []int{0}, 1452, 56)

	work(context.Background(), nil)

	if got := target.GetView().PMTU; got != 0 {
		t.Fatalf("stale PMTU for the previous IP was applied: %d", got)
	}
}

func TestDeferredIPv6PMTUAppliesResultWhenIPUnchanged(t *testing.T) {
	target := stats.NewTargetStats("v6.example")
	target.SetIP("2001:db8::1")
	probed := &net.IPAddr{IP: net.ParseIP("2001:db8::1")}
	fp := &fakePinger{discoverPathContext: func(context.Context, string) (pinger.PathMTUResult, error) {
		return pinger.PathMTUResult{IP: "2001:db8::1", MTU: 1500, Payload: 1452, Source: "os", Status: "probed"}, nil
	}}
	work := deferredIPv6PMTU(func(int) pingerController { return fp }, []*stats.TargetStats{target},
		[]pmtuOutcome{{addr: probed}}, []int{0}, 1452, 56)

	work(context.Background(), nil)

	if got := target.GetView().PMTU; got != 1452 {
		t.Fatalf("PMTU = %d, want 1452", got)
	}
}
