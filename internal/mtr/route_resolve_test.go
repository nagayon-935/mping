package mtr

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nagayon-935/mping/internal/pinger"
	"github.com/nagayon-935/mping/internal/stats"
)

// resolvingProber's sockets report the address they resolved dest to.
type resolvingProber struct {
	*scriptedProber
	resolves map[string]string
}

type addressedSocket struct {
	fakeHopSocket
	addr string
}

func (s *addressedSocket) Addr() string { return s.addr }

func (p *resolvingProber) OpenHopSocket(ctx context.Context, dest string) (HopSocket, error) {
	if _, err := p.scriptedProber.OpenHopSocket(ctx, dest); err != nil {
		return nil, err
	}
	addr, ok := p.resolves[dest]
	if !ok {
		addr = dest
	}
	return &addressedSocket{addr: addr}, nil
}

// The pinger's first lookup of a hostname target usually lands after the
// route engine has opened its socket by name. Resolving to the address that
// socket already uses is not a destination change: the route is kept, not
// thrown away and discovered again.
func TestEngine_HostnameResolvingToTheProbedAddressKeepsTheRoute(t *testing.T) {
	// Arrange
	const name, addr = "example.test", "192.0.2.9"
	target := stats.NewTargetStats(name)
	route := twoHopRoute("10.0.0.1", addr)
	prober := &resolvingProber{
		scriptedProber: newScriptedProber(map[string]map[int]pinger.HopReply{name: route, addr: route}),
		resolves:       map[string]string{name: addr},
	}
	var flaps atomic.Int32
	cfg := routeCfg(&flaps, false)
	cfg.RediscoverEvery = 10 * time.Minute
	eng := NewEngine(prober, []*stats.TargetStats{target}, cfg)

	eng.Start()
	defer eng.Stop()
	waitFor(t, 2*time.Second, "the route by name", func() bool {
		return target.MTR().View() != nil && prober.count(prober.probes, name) > 5
	})

	// Act
	target.SetIP(addr)
	waitFor(t, 2*time.Second, "probes to the resolved address", func() bool {
		return prober.count(prober.probes, addr) > 5
	})

	// Assert
	if n := prober.count(prober.opens, addr); n != 0 {
		t.Fatalf("reopened the socket for %s %d time(s): the route was discarded", addr, n)
	}
	if n := prober.count(prober.opens, name); n != 1 {
		t.Fatalf("opened %d sockets for %s, want 1", n, name)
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
