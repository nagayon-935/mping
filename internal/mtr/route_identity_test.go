package mtr

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nagayon-935/mping/internal/pinger"
	"github.com/nagayon-935/mping/internal/stats"
)

// scriptedProber answers per destination and can fail socket opens or sends.
type scriptedProber struct {
	*fakeProber
	mu        sync.Mutex
	routes    map[string]map[int]pinger.HopReply
	openFails map[string]int // remaining failing opens per destination
	opens     map[string]int
	probes    map[string]int
	failFirst int // the first failFirst sends fail, then sends work
}

func newScriptedProber(routes map[string]map[int]pinger.HopReply) *scriptedProber {
	return &scriptedProber{
		fakeProber: newFakeProber(nil),
		routes:     routes,
		openFails:  map[string]int{},
		opens:      map[string]int{},
		probes:     map[string]int{},
	}
}

func (p *scriptedProber) OpenHopSocket(_ context.Context, dest string) (HopSocket, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.opens[dest]++
	if p.openFails[dest] != 0 {
		if p.openFails[dest] > 0 {
			p.openFails[dest]--
		}
		return nil, errors.New("open failed")
	}
	return &fakeHopSocket{}, nil
}

func (p *scriptedProber) ProbeHop(_ context.Context, _ HopSocket, dest string, ttl, _ int, _ time.Duration) (pinger.HopReply, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.probes[dest]++
	if p.failFirst > 0 {
		p.failFirst--
		return pinger.HopReply{}, errors.New("send failed")
	}
	return p.routes[dest][ttl], nil
}

func (p *scriptedProber) count(m map[string]int, k string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return m[k]
}

func (p *scriptedProber) set(f func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	f()
}

func routeCfg(flaps *atomic.Int32, pathOnly bool) Config {
	return Config{
		PathOnly:        pathOnly,
		ProbeInterval:   2 * time.Millisecond,
		HopTimeout:      20 * time.Millisecond,
		RediscoverEvery: 5 * time.Millisecond,
		MaxHops:         2,
		OnFlap:          func(string, string) { flaps.Add(1) },
	}
}

func twoHopRoute(first, dest string) map[int]pinger.HopReply {
	r := map[int]pinger.HopReply{2: {SrcIP: dest, Responded: true, ReachedDest: true}}
	if first != "" {
		r[1] = pinger.HopReply{SrcIP: first, Responded: true}
	}
	return r
}

func TestEngine_DestinationChangeWithFailedOpenIsNotAFlapAndDropsOldHops(t *testing.T) {
	prober := newScriptedProber(map[string]map[int]pinger.HopReply{
		"192.0.2.1": twoHopRoute("10.0.0.1", "192.0.2.1"),
		"192.0.2.2": twoHopRoute("", "192.0.2.2"), // hop 1 is silent
	})
	target := newTestTarget("192.0.2.1")
	var flaps atomic.Int32
	eng := NewEngine(prober, []*stats.TargetStats{target}, routeCfg(&flaps, true))
	eng.Start()
	waitForHops(t, target, 2, time.Second)
	if !waitUntil(time.Second, func() bool { return target.MTR().View()[0].IP == "10.0.0.1" }) {
		t.Fatal("route A was never discovered")
	}

	prober.set(func() { prober.openFails["192.0.2.2"] = 1 })
	target.SetIP("192.0.2.2")
	if !waitUntil(time.Second, func() bool {
		v := target.MTR().View()
		return prober.count(prober.opens, "192.0.2.2") >= 2 && len(v) == 2 && v[1].IP == "192.0.2.2"
	}) {
		t.Fatalf("route B was never discovered: %+v", target.MTR().View())
	}
	eng.Stop()

	if got := flaps.Load(); got != 0 {
		t.Errorf("destination change counted %d flaps, want 0", got)
	}
	if n, _, _ := target.MTR().FlapInfo(); n != 0 {
		t.Errorf("MTRStats flap count = %d, want 0", n)
	}
	if ip := target.MTR().View()[0].IP; ip != "" {
		t.Errorf("silent hop on B kept stale IP %q from A", ip)
	}
}

func TestEngine_FailingOpenOnNewDestinationStopsProbingOldOne(t *testing.T) {
	prober := newScriptedProber(map[string]map[int]pinger.HopReply{
		"192.0.2.1": twoHopRoute("10.0.0.1", "192.0.2.1"),
	})
	target := newTestTarget("192.0.2.1")
	var flaps atomic.Int32
	eng := NewEngine(prober, []*stats.TargetStats{target}, routeCfg(&flaps, false))
	eng.Start()
	waitForSent(t, target, 2, time.Second)

	prober.set(func() { prober.openFails["192.0.2.2"] = -1 })
	target.SetIP("192.0.2.2")
	if !waitUntil(time.Second, func() bool { return prober.count(prober.opens, "192.0.2.2") >= 2 }) {
		t.Fatal("open of the new destination was never retried")
	}
	before := prober.count(prober.probes, "192.0.2.1")
	attempts := prober.count(prober.opens, "192.0.2.2")
	if !waitUntil(time.Second, func() bool { return prober.count(prober.opens, "192.0.2.2") >= attempts+2 }) {
		t.Fatal("open of the new destination stopped being retried")
	}
	eng.Stop()

	if after := prober.count(prober.probes, "192.0.2.1"); after != before {
		t.Errorf("old destination probed %d more times after the switch", after-before)
	}
	if hops := target.MTR().View(); len(hops) != 0 {
		t.Errorf("old route still displayed: %+v", hops)
	}
}

func TestEngine_FirstDiscoveryWithAllSendsFailedIsNotAFlapBaseline(t *testing.T) {
	prober := newScriptedProber(map[string]map[int]pinger.HopReply{
		"192.0.2.1": twoHopRoute("10.0.0.1", "192.0.2.1"),
	})
	prober.failFirst = 2 // exactly the first discovery round (MaxHops = 2)
	target := newTestTarget("192.0.2.1")
	var flaps atomic.Int32
	eng := NewEngine(prober, []*stats.TargetStats{target}, routeCfg(&flaps, true))
	eng.Start()
	if !waitUntil(time.Second, func() bool { v := target.MTR().View(); return len(v) > 0 && v[0].IP == "10.0.0.1" }) {
		t.Fatal("route was never discovered after sends recovered")
	}
	eng.Stop()

	if got := flaps.Load(); got != 0 {
		t.Errorf("first successful discovery counted %d flaps, want 0", got)
	}
	if n, _, _ := target.MTR().FlapInfo(); n != 0 {
		t.Errorf("MTRStats flap count = %d, want 0", n)
	}
}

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
