package mtr

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/nagayon-935/mping/internal/pinger"
	"github.com/nagayon-935/mping/internal/stats"
)

// A hostname target is discovered once the pinger has resolved it, not first
// by name and again by address: the first route is never thrown away just
// because the name resolved.
func TestEngine_HostnameTargetDiscoversOnlyOnceItResolves(t *testing.T) {
	// Arrange
	const addr = "192.0.2.9"
	target := stats.NewTargetStats("example.test")
	prober := newScriptedProber(map[string]map[int]pinger.HopReply{addr: twoHopRoute("10.0.0.1", addr)})
	var flaps atomic.Int32
	cfg := routeCfg(&flaps, false)
	cfg.RediscoverEvery = 10 * time.Minute
	eng := NewEngine(prober, []*stats.TargetStats{target}, cfg)

	// Act
	eng.Start()
	defer eng.Stop()
	time.Sleep(30 * time.Millisecond)
	target.SetIP(addr)
	waitFor(t, 2*time.Second, "probes to the resolved address", func() bool {
		return prober.count(prober.probes, addr) > 5
	})

	// Assert
	if n := prober.count(prober.opens, "example.test"); n != 0 {
		t.Fatalf("opened %d socket(s) for the unresolved name", n)
	}
	if n := prober.count(prober.opens, addr); n != 1 {
		t.Fatalf("opened %d sockets for %s, want 1", n, addr)
	}
}

// --traceroute follows a DNS move promptly instead of at the next
// rediscovery, minutes later.
func TestEngine_PathOnlyFollowsADestinationChangePromptly(t *testing.T) {
	// Arrange
	const oldAddr, newAddr = "192.0.2.1", "198.51.100.1"
	target := newTestTarget(oldAddr)
	prober := newScriptedProber(map[string]map[int]pinger.HopReply{
		oldAddr: twoHopRoute("10.0.0.1", oldAddr),
		newAddr: twoHopRoute("10.0.0.2", newAddr),
	})
	var flaps atomic.Int32
	cfg := routeCfg(&flaps, true)
	cfg.RediscoverEvery = 10 * time.Minute
	eng := NewEngine(prober, []*stats.TargetStats{target}, cfg)
	eng.Start()
	defer eng.Stop()
	waitFor(t, 2*time.Second, "the first route", func() bool { return prober.count(prober.probes, oldAddr) > 0 })

	// Act
	target.SetIP(newAddr)

	// Assert
	waitFor(t, 2*time.Second, "discovery of the new address", func() bool {
		return prober.count(prober.probes, newAddr) > 0
	})
	if n := flaps.Load(); n != 0 {
		t.Fatalf("destination change counted as %d flap(s)", n)
	}
}
