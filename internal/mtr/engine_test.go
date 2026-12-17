package mtr

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nagayon-935/mping/internal/pinger"
	"github.com/nagayon-935/mping/internal/stats"
)

// fakeHopSocket is a no-op HopSocket stand-in for tests.
type fakeHopSocket struct{}

func (f *fakeHopSocket) Close() {}

// fakeProber controls which hops respond and with what RTT.
type fakeProber struct {
	mu      sync.Mutex
	replies map[int]pinger.HopReply // keyed by ttl
	ptrs    map[string]string       // PTRFor results, keyed by IP
	idSeq   int
	calls   int // ProbeHop calls so far
}

func newFakeProber(replies map[int]pinger.HopReply) *fakeProber {
	return &fakeProber{replies: replies}
}

// setReplies swaps the reply table, simulating a route change.
func (f *fakeProber) setReplies(replies map[int]pinger.HopReply) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.replies = replies
}

func (f *fakeProber) OpenHopSocket(ctx context.Context, dest string) (HopSocket, error) {
	return &fakeHopSocket{}, nil
}

func (f *fakeProber) ProbeHop(_ context.Context, _ HopSocket, dest string, ttl, traceID int, timeout time.Duration) (pinger.HopReply, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if r, ok := f.replies[ttl]; ok {
		return r, nil
	}
	return pinger.HopReply{Responded: false}, nil
}

func (f *fakeProber) NextTraceID() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.idSeq++
	return f.idSeq
}

func (f *fakeProber) ASNInfoFor(context.Context, string) pinger.ASNInfo { return pinger.ASNInfo{} }

func (f *fakeProber) PTRFor(_ context.Context, ip string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ptrs[ip]
}

func (f *fakeProber) probeCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// newTestTarget returns TargetStats for host with its IP already resolved.
func newTestTarget(host string) *stats.TargetStats {
	ts := stats.NewTargetStats(host)
	ts.SetIP(host)
	return ts
}

// waitUntil polls cond every 5ms until it holds or timeout elapses, and
// reports whether it held.
func waitUntil(timeout time.Duration, cond func() bool) bool {
	for deadline := time.Now().Add(timeout); ; time.Sleep(5 * time.Millisecond) {
		if cond() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
	}
}

// waitForHops blocks until MTRStats has at least n hops or timeout.
func waitForHops(t *testing.T, ts *stats.TargetStats, n int, timeout time.Duration) {
	t.Helper()
	if !waitUntil(timeout, func() bool { return len(ts.MTR().View()) >= n }) {
		t.Errorf("timed out waiting for %d hops; got %d", n, len(ts.MTR().View()))
	}
}

// firstHopSent returns how many probes the first hop has sent so far.
func firstHopSent(ts *stats.TargetStats) int {
	if hops := ts.MTR().View(); len(hops) > 0 {
		return hops[0].Sent
	}
	return 0
}

// waitForSent blocks until the first hop has sent at least minSent probes or timeout.
func waitForSent(t *testing.T, ts *stats.TargetStats, minSent int, timeout time.Duration) {
	t.Helper()
	if !waitUntil(timeout, func() bool { return firstHopSent(ts) >= minSent }) {
		t.Errorf("timed out waiting for sent>=%d; got %d", minSent, firstHopSent(ts))
	}
}

func TestEngine_CleanPath(t *testing.T) {
	target := newTestTarget("8.8.8.8")

	prober := newFakeProber(map[int]pinger.HopReply{
		1: {SrcIP: "10.0.0.1", Responded: true, ReachedDest: false},
		2: {SrcIP: "10.0.0.2", Responded: true, ReachedDest: false},
		3: {SrcIP: "8.8.8.8", Responded: true, ReachedDest: true},
	})

	cfg := Config{
		ProbeInterval:   20 * time.Millisecond,
		HopTimeout:      50 * time.Millisecond,
		RediscoverEvery: 10 * time.Minute,
		MaxHops:         5,
	}
	eng := NewEngine(prober, []*stats.TargetStats{target}, cfg)
	eng.Start()

	waitForHops(t, target, 3, 500*time.Millisecond)
	waitForSent(t, target, 3, 500*time.Millisecond)

	eng.Stop()

	hops := target.MTR().View()
	if len(hops) != 3 {
		t.Fatalf("want 3 hops, got %d", len(hops))
	}
	if hops[0].IP != "10.0.0.1" {
		t.Errorf("hop1 IP: want 10.0.0.1, got %q", hops[0].IP)
	}
	if hops[2].IP != "8.8.8.8" {
		t.Errorf("hop3 IP: want 8.8.8.8, got %q", hops[2].IP)
	}
}

// TestEngine_ProbesUnknownHops verifies that a hop that never responds
// (a "*" in the middle of the path) stays in the table with no IP, keeps
// being probed, and accumulates full loss while its neighbors respond.
func TestEngine_ProbesUnknownHops(t *testing.T) {
	target := newTestTarget("8.8.8.8")

	prober := newFakeProber(map[int]pinger.HopReply{
		1: {SrcIP: "10.0.0.1", Responded: true},
		// hop 2 never responds during discovery or after (stays as *)
		3: {SrcIP: "8.8.8.8", Responded: true, ReachedDest: true},
	})

	cfg := Config{
		ProbeInterval:   15 * time.Millisecond,
		HopTimeout:      30 * time.Millisecond,
		RediscoverEvery: 10 * time.Minute,
		MaxHops:         5,
	}
	eng := NewEngine(prober, []*stats.TargetStats{target}, cfg)
	eng.Start()

	waitForHops(t, target, 3, 500*time.Millisecond)
	// Let several continuous probe ticks elapse (hop1/hop3 keep responding).
	waitForSent(t, target, 5, 500*time.Millisecond)
	eng.Stop()

	hops := target.MTR().View()
	if len(hops) < 3 {
		t.Fatalf("want at least 3 hops, got %d", len(hops))
	}
	if hops[1].IP != "" {
		t.Fatalf("hop2 IP: want empty (* hop), got %q", hops[1].IP)
	}
	if hops[1].Recv != 0 {
		t.Errorf("hop2 Recv: want 0, got %d", hops[1].Recv)
	}
	if hops[1].Sent == 0 || hops[1].LossPct != 100 {
		t.Errorf("unknown hop must accumulate attempts and loss: %+v", hops[1])
	}
}

func TestProbe_UnknownHopRecoversWithoutRediscovery(t *testing.T) {
	prober := newFakeProber(map[int]pinger.HopReply{
		3: {SrcIP: "8.8.8.8", Responded: true, ReachedDest: true},
	})
	m := stats.NewTargetStats("8.8.8.8").MTR()
	cfg := (&Config{MaxHops: 5}).withDefaults()
	ctx := context.Background()
	sock := &fakeHopSocket{}
	n, err := discover(ctx, prober, sock, m, "8.8.8.8", cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	probe(ctx, prober, sock, m, "8.8.8.8", n, cfg, nil, nil)
	prober.replies[2] = pinger.HopReply{SrcIP: "10.0.0.2", Responded: true, RTT: 5 * time.Millisecond}
	probe(ctx, prober, sock, m, "8.8.8.8", n, cfg, nil, nil)
	h := m.View()[1]
	if h.IP != "10.0.0.2" || h.Sent != 2 || h.Recv != 1 || h.LossPct != 50 {
		t.Fatalf("hop should recover on the next probe and retain earlier loss: %+v", h)
	}
}

type failedDiscoveryProber struct{ *fakeProber }

func (p failedDiscoveryProber) ProbeHop(context.Context, HopSocket, string, int, int, time.Duration) (pinger.HopReply, error) {
	return pinger.HopReply{}, errors.New("temporary send error")
}

func TestDiscover_SendErrorsLeaveProbeableSlots(t *testing.T) {
	prober := newFakeProber(map[int]pinger.HopReply{
		3: {SrcIP: "8.8.8.8", Responded: true, ReachedDest: true},
	})
	m := stats.NewTargetStats("8.8.8.8").MTR()
	cfg := (&Config{MaxHops: 3}).withDefaults()
	ctx := context.Background()
	sock := &fakeHopSocket{}
	n, err := discover(ctx, failedDiscoveryProber{prober}, sock, m, "8.8.8.8", cfg, nil, nil)
	if n != 3 || len(m.View()) != 3 {
		t.Fatalf("failed discovery must retain all TTL slots: count=%d, hops=%+v, err=%v", n, m.View(), err)
	}
	// Every probe failed to send: that must be reported, not look like a
	// silent route.
	var sendErr *routeSendError
	if !errors.As(err, &sendErr) {
		t.Fatalf("discover err = %v, want a *routeSendError", err)
	}
	probe(ctx, prober, sock, m, "8.8.8.8", n, cfg, nil, nil)
	if h := m.View()[2]; h.IP != "8.8.8.8" || h.Recv != 1 {
		t.Fatalf("slot must accept a later response: %+v", h)
	}
}

// TestEngine_StopFreezesStats verifies that no further probes are recorded
// once Stop has returned.
func TestEngine_StopFreezesStats(t *testing.T) {
	target := newTestTarget("1.1.1.1")

	prober := newFakeProber(map[int]pinger.HopReply{
		1: {SrcIP: "10.0.0.1", Responded: true, ReachedDest: true},
	})

	cfg := Config{
		ProbeInterval:   10 * time.Millisecond,
		HopTimeout:      20 * time.Millisecond,
		RediscoverEvery: 10 * time.Minute,
		MaxHops:         3,
	}
	eng := NewEngine(prober, []*stats.TargetStats{target}, cfg)
	eng.Start()
	waitForSent(t, target, 1, 2*time.Second)
	eng.Stop()

	sentAtStop := firstHopSent(target)
	if sentAtStop == 0 {
		t.Fatal("no probe was recorded before Stop")
	}
	// Several probe intervals: a still-running engine would send more.
	time.Sleep(30 * time.Millisecond)
	if sentNow := firstHopSent(target); sentNow != sentAtStop {
		t.Errorf("engine still running after Stop: sent changed from %d to %d", sentAtStop, sentNow)
	}
}

func TestEngine_MultipleTargets(t *testing.T) {
	t1 := newTestTarget("8.8.8.8")
	t2 := newTestTarget("1.1.1.1")

	prober := newFakeProber(map[int]pinger.HopReply{
		1: {SrcIP: "10.0.0.1", Responded: true, ReachedDest: true},
	})

	cfg := Config{
		ProbeInterval:   20 * time.Millisecond,
		HopTimeout:      30 * time.Millisecond,
		RediscoverEvery: 10 * time.Minute,
		MaxHops:         3,
	}
	eng := NewEngine(prober, []*stats.TargetStats{t1, t2}, cfg)
	eng.Start()

	waitForSent(t, t1, 2, 500*time.Millisecond)
	waitForSent(t, t2, 2, 500*time.Millisecond)
	eng.Stop()

	for _, ts := range []*stats.TargetStats{t1, t2} {
		hops := ts.MTR().View()
		if len(hops) == 0 {
			t.Errorf("%s: no hops", ts.Host())
		}
	}
}

func TestEngine_OnFlap_CalledOnRouteChange(t *testing.T) {
	target := newTestTarget("8.8.8.8")

	prober := newFakeProber(map[int]pinger.HopReply{
		1: {SrcIP: "10.0.0.1", Responded: true, ReachedDest: true},
	})

	var flapMu sync.Mutex
	var flapHost, flapDesc string
	flapCalled := make(chan struct{}, 1)

	cfg := Config{
		ProbeInterval:   10 * time.Millisecond,
		HopTimeout:      20 * time.Millisecond,
		RediscoverEvery: 30 * time.Millisecond, // very short for test
		MaxHops:         3,
		OnFlap: func(host, desc string) {
			flapMu.Lock()
			flapHost = host
			flapDesc = desc
			flapMu.Unlock()
			select {
			case flapCalled <- struct{}{}:
			default:
			}
		},
	}
	eng := NewEngine(prober, []*stats.TargetStats{target}, cfg)
	eng.Start()

	// Wait for initial discovery
	waitForHops(t, target, 1, 500*time.Millisecond)

	// Change the route
	prober.setReplies(map[int]pinger.HopReply{
		1: {SrcIP: "192.168.99.1", Responded: true, ReachedDest: true},
	})

	// Wait for OnFlap to fire (rediscover ticker fires every 30ms)
	select {
	case <-flapCalled:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("OnFlap was not called within timeout")
	}

	eng.Stop()

	flapMu.Lock()
	defer flapMu.Unlock()
	if flapHost != "8.8.8.8" {
		t.Errorf("OnFlap host: want 8.8.8.8, got %q", flapHost)
	}
	if flapDesc == "" {
		t.Error("OnFlap desc should not be empty")
	}
}

// TestEngine_RediscoverShortensPath_DropsStaleHops verifies that when a
// rediscovery finds a shorter path than before, the trailing hops from the
// old (longer) path are dropped rather than left frozen in MTRStats forever.
func TestEngine_RediscoverShortensPath_DropsStaleHops(t *testing.T) {
	target := newTestTarget("8.8.8.8")

	prober := newFakeProber(map[int]pinger.HopReply{
		1: {SrcIP: "10.0.0.1", Responded: true, ReachedDest: false},
		2: {SrcIP: "8.8.8.8", Responded: true, ReachedDest: true},
	})

	cfg := Config{
		ProbeInterval:   10 * time.Millisecond,
		HopTimeout:      20 * time.Millisecond,
		RediscoverEvery: 30 * time.Millisecond, // very short for test
		MaxHops:         5,
	}
	eng := NewEngine(prober, []*stats.TargetStats{target}, cfg)
	eng.Start()

	// Wait for the initial 2-hop discovery.
	waitForHops(t, target, 2, 500*time.Millisecond)

	// Shorten the path: destination now reachable in a single hop.
	prober.setReplies(map[int]pinger.HopReply{
		1: {SrcIP: "8.8.8.8", Responded: true, ReachedDest: true},
	})

	// Wait for a rediscover cycle to pick up the shorter path.
	waitUntil(500*time.Millisecond, func() bool { return len(target.MTR().View()) == 1 })

	eng.Stop()

	hops := target.MTR().View()
	if len(hops) != 1 {
		t.Fatalf("want 1 hop after path shortened, got %d (stale trailing hops not dropped)", len(hops))
	}
	if hops[0].IP != "8.8.8.8" {
		t.Errorf("hop1 IP: want 8.8.8.8, got %q", hops[0].IP)
	}
}

// A discovery that loses the destination's replies at its real distance takes
// a higher TTL for the route's end, and every hop in between then shows the
// destination again. Probing finds the real end without waiting for the next
// rediscovery, and the correction is not a route change.
func TestEngine_ProbingShortensAPathDiscoveredTooLong(t *testing.T) {
	const dest = "192.0.2.1"
	router := pinger.HopReply{SrcIP: "10.0.0.1", Responded: true}
	echo := pinger.HopReply{SrcIP: dest, Responded: true, ReachedDest: true}
	lossy := map[int]pinger.HopReply{1: router, 5: echo}
	full := map[int]pinger.HopReply{1: router, 2: echo, 3: echo, 4: echo, 5: echo}

	for _, tt := range []struct {
		name   string
		rounds []map[int]pinger.HopReply // nil means every send failed
		want   int
	}{
		{"the end is confirmed by consecutive rounds", []map[int]pinger.HopReply{full, full, full}, 2},
		{"two rounds are not enough", []map[int]pinger.HopReply{full, full}, 5},
		{"a send outage breaks the streak", []map[int]pinger.HopReply{full, full, nil, full}, 5},
		{"three rounds after recovery", []map[int]pinger.HopReply{full, full, nil, full, full, full}, 2},
		{"a round that needs the full path starts over", []map[int]pinger.HopReply{full, full, lossy, full, full}, 5},
		{"paths of different length keep the longest", []map[int]pinger.HopReply{full, {1: router, 4: echo, 5: echo}, full}, 4},
		{"a silent destination proves nothing", []map[int]pinger.HopReply{{1: router}, {1: router}, {1: router}}, 5},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				target := newTestTarget(dest)
				prober := &switchableProber{fakeProber: newFakeProber(lossy)}
				flaps := 0
				eng := NewEngine(prober, []*stats.TargetStats{target}, Config{
					ProbeInterval: time.Second, RediscoverEvery: 10500 * time.Millisecond, MaxHops: 6,
					OnFlap: func(string, string) { flaps++ },
				})
				eng.Start()
				defer eng.Stop()
				synctest.Wait()
				if got := len(target.MTR().View()); got != 5 {
					t.Fatalf("discovered %d hops, want 5", got)
				}

				wantRecv := 0
				for _, replies := range tt.rounds {
					if replies[2].Responded {
						wantRecv++
					}
					prober.failing.Store(replies == nil)
					prober.setReplies(replies)
					time.Sleep(time.Second)
					synctest.Wait()
				}

				hops := target.MTR().View()
				if len(hops) != tt.want {
					t.Fatalf("%d hops after probing, want %d", len(hops), tt.want)
				}
				if tt.want != 2 {
					return
				}
				if hops[1].IP != dest || hops[1].Recv != wantRecv {
					t.Errorf("last hop = %+v, want the destination with %d samples", hops[1], wantRecv)
				}
				time.Sleep(10 * time.Second) // past the next rediscovery
				synctest.Wait()
				if flaps != 0 {
					t.Errorf("OnFlap called %d times for a corrected path length, want 0", flaps)
				}
			})
		})
	}
}

func TestEngine_OnFlap_NotCalledOnSameRoute(t *testing.T) {
	target := newTestTarget("1.1.1.1")

	// Steady probe ticks are off, so every ProbeHop call comes from a
	// discovery round (MaxHops calls each) and the call count says how many
	// rediscoveries have run.
	const maxHops = 3
	prober := &trackingProber{fakeProber: newFakeProber(map[int]pinger.HopReply{
		1: {SrcIP: "10.0.0.1", Responded: true, ReachedDest: true},
	})}

	flapCalled := false
	cfg := Config{
		ProbeInterval:   time.Hour,
		HopTimeout:      20 * time.Millisecond,
		RediscoverEvery: 30 * time.Millisecond,
		MaxHops:         maxHops,
		OnFlap: func(host, desc string) {
			flapCalled = true
		},
	}
	eng := NewEngine(prober, []*stats.TargetStats{target}, cfg)
	eng.Start()

	// Initial discovery plus three rediscoveries: at least two of them have
	// completed and compared their route with the previous one.
	if !waitUntil(2*time.Second, func() bool { return prober.calls.Load() >= 4*maxHops }) {
		t.Fatalf("only %d ProbeHop calls; rediscovery is not running", prober.calls.Load())
	}
	eng.Stop()

	if flapCalled {
		t.Error("OnFlap should not be called when route is unchanged")
	}
}

func TestEngineTargetEditsKeepSurvivingRunAndSharedLimit(t *testing.T) {
	a, b := stats.NewTargetStats("a"), stats.NewTargetStats("b")
	prober := newFakeProber(map[int]pinger.HopReply{1: {SrcIP: "127.0.0.1", Responded: true, ReachedDest: true}})
	e := NewEngine(prober, []*stats.TargetStats{a}, Config{MaxHops: 1, ProbeInterval: 10 * time.Millisecond, MaxConcurrentProbes: 2})
	e.Start()
	defer e.Stop()
	waitForSent(t, a, 2, time.Second)
	e.mu.Lock()
	original := e.targetRuns[a]
	e.mu.Unlock()
	before := a.MTR().View()[0].Sent
	e.AddTarget(b)
	waitForSent(t, b, 2, time.Second)
	e.RemoveTarget(b)
	e.mu.Lock()
	current := e.targetRuns[a]
	e.mu.Unlock()
	if current != original || cap(e.sem) != 2 || a.MTR().View()[0].Sent < before {
		t.Fatal("surviving run or shared limit changed")
	}
}

func TestEngine_MTRUnreachableProbePausesUntilRediscovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const destination = "8.8.8.8"
		target := newTestTarget(destination)
		echo := pinger.HopReply{SrcIP: destination, Responded: true, ReachedDest: true}
		unreachable := pinger.HopReply{SrcIP: "10.0.0.1", Responded: true, UnreachableReason: "Destination Host Unreachable"}
		prober := newFakeProber(map[int]pinger.HopReply{2: echo})
		engine := NewEngine(prober, []*stats.TargetStats{target}, Config{
			ProbeInterval: time.Second, RediscoverEvery: 10 * time.Second, MaxHops: 3,
		})
		engine.Start()
		defer engine.Stop()
		synctest.Wait()

		prober.setReplies(map[int]pinger.HopReply{1: unreachable, 2: echo})
		time.Sleep(time.Second)
		synctest.Wait()
		if err := target.MTR().Error(); err != "" {
			t.Fatalf("conflicting unreachable reply paused a successful round: %q", err)
		}
		if hop := target.MTR().View()[0]; hop.Sent != 1 || hop.Recv != 0 || hop.IP != "" {
			t.Fatalf("unreachable was not recorded as loss: %+v", hop)
		}

		prober.setReplies(map[int]pinger.HopReply{2: unreachable})
		time.Sleep(time.Second)
		synctest.Wait()
		if err := target.MTR().Error(); err == "" {
			t.Fatal("unreachable round did not record a route error")
		}
		if hop := target.MTR().View()[1]; hop.Sent != 2 || hop.Recv != 1 || hop.IP != destination {
			t.Fatalf("unreachable replaced the last good destination sample: %+v", hop)
		}
		calls := prober.probeCalls()

		prober.setReplies(map[int]pinger.HopReply{2: echo})
		time.Sleep(5 * time.Second)
		synctest.Wait()
		if got := prober.probeCalls(); got != calls {
			t.Fatalf("MTR sent %d probes while paused", got-calls)
		}

		time.Sleep(5 * time.Second)
		synctest.Wait()
		if err := target.MTR().Error(); err != "" || target.MTR().View()[1].Recv <= 1 {
			t.Fatalf("MTR did not resume after rediscovery: hops=%+v, error=%q", target.MTR().View(), err)
		}
	})
}

func TestEngine_AddAndRemoveTargetBeforeStart(t *testing.T) {
	a, b := newTestTarget("8.8.8.8"), newTestTarget("1.1.1.1")
	prober := newFakeProber(map[int]pinger.HopReply{
		1: {SrcIP: "10.0.0.1", Responded: true, ReachedDest: true},
	})
	eng := NewEngine(prober, nil, Config{
		ProbeInterval:   15 * time.Millisecond,
		HopTimeout:      25 * time.Millisecond,
		RediscoverEvery: time.Hour,
		MaxHops:         2,
		DisableASN:      true,
		DisablePTR:      true,
	})
	eng.AddTarget(a)
	eng.AddTarget(b)
	eng.RemoveTarget(b)
	eng.Start()
	eng.Start() // idempotent
	defer eng.Stop()

	waitForSent(t, a, 2, 500*time.Millisecond)
	if len(b.MTR().View()) != 0 {
		t.Fatalf("removed pre-start target was still probed: %+v", b.MTR().View())
	}
}

// When no probe of a discovery round could be sent, the engine shows the
// send error instead of clearing it, while still probing the kept slots.
func TestEngine_AllSendsFailingIsReported(t *testing.T) {
	target := newTestTarget("1.1.1.1")
	prober := failedDiscoveryProber{newFakeProber(nil)}
	cfg := Config{ProbeInterval: 10 * time.Millisecond, HopTimeout: 20 * time.Millisecond,
		RediscoverEvery: 10 * time.Minute, MaxHops: 3}
	eng := NewEngine(prober, []*stats.TargetStats{target}, cfg)
	eng.Start()
	defer eng.Stop()
	deadline := time.Now().Add(2 * time.Second)
	for target.MTR().Error() == "" {
		if time.Now().After(deadline) {
			t.Fatal("MTR error stayed empty although every probe failed to send")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if got := target.MTR().Error(); !strings.Contains(got, "temporary send error") {
		t.Fatalf("MTR error = %q, want it to carry the send error", got)
	}
}

// switchableProber fails every send while failing is set.
type switchableProber struct {
	*fakeProber
	failing atomic.Bool
}

func (p *switchableProber) ProbeHop(ctx context.Context, s HopSocket, dest string, ttl, traceID int, timeout time.Duration) (pinger.HopReply, error) {
	if p.failing.Load() {
		return pinger.HopReply{}, errors.New("temporary send error")
	}
	return p.fakeProber.ProbeHop(ctx, s, dest, ttl, traceID, timeout)
}

// A send outage during regular probing is reported, but probing keeps going
// and the error clears once sends work again: it must not park the target
// until the next rediscovery (10 minutes by default).
func TestEngine_ProbingRecoversAfterASendOutage(t *testing.T) {
	target := newTestTarget("1.1.1.1")
	prober := &switchableProber{fakeProber: newFakeProber(map[int]pinger.HopReply{
		1: {SrcIP: "1.1.1.1", Responded: true, ReachedDest: true},
	})}
	cfg := Config{ProbeInterval: 10 * time.Millisecond, HopTimeout: 20 * time.Millisecond,
		RediscoverEvery: 10 * time.Minute, MaxHops: 3}
	eng := NewEngine(prober, []*stats.TargetStats{target}, cfg)
	eng.Start()
	defer eng.Stop()
	waitForSent(t, target, 1, 2*time.Second)

	prober.failing.Store(true)
	waitFor(t, 2*time.Second, "send error shown", func() bool { return target.MTR().Error() != "" })
	sent := firstHopSent(target)
	prober.failing.Store(false)
	waitFor(t, 2*time.Second, "probing resumed and error cleared", func() bool {
		return firstHopSent(target) > sent && target.MTR().Error() == ""
	})
}

// A rediscovery round in which nothing could be sent keeps the known route.
func TestDiscover_SendOutageKeepsTheKnownRoute(t *testing.T) {
	prober := &switchableProber{fakeProber: newFakeProber(map[int]pinger.HopReply{
		1: {SrcIP: "10.0.0.1", Responded: true},
		2: {SrcIP: "8.8.8.8", Responded: true, ReachedDest: true},
	})}
	m := stats.NewTargetStats("8.8.8.8").MTR()
	cfg := (&Config{MaxHops: 5}).withDefaults()
	if n, err := discover(context.Background(), prober, &fakeHopSocket{}, m, "8.8.8.8", cfg, nil, nil); err != nil || n != 2 {
		t.Fatalf("first discovery = %d, %v", n, err)
	}
	prober.failing.Store(true)
	n, err := discover(context.Background(), prober, &fakeHopSocket{}, m, "8.8.8.8", cfg, nil, nil)
	var sendErr *routeSendError
	if !errors.As(err, &sendErr) {
		t.Fatalf("err = %v, want a *routeSendError", err)
	}
	if v := m.View(); n != 2 || len(v) != 2 || v[0].IP != "10.0.0.1" || v[1].IP != "8.8.8.8" {
		t.Fatalf("route after the outage = %d hops %+v, want the known 2-hop route", n, v)
	}
}

// ttlFailingProber cannot send at or below failUpTo but can above it.
type ttlFailingProber struct {
	*fakeProber
	failUpTo int
}

func (p ttlFailingProber) ProbeHop(ctx context.Context, s HopSocket, dest string, ttl, traceID int, timeout time.Duration) (pinger.HopReply, error) {
	if ttl <= p.failUpTo {
		return pinger.HopReply{}, errors.New("temporary send error")
	}
	return p.fakeProber.ProbeHop(ctx, s, dest, ttl, traceID, timeout)
}

// Sends that fail only in the first phase are not "nothing could be sent"
// when the reachability check and the extension went out.
func TestRouteRound_SendErrorOnlyWhenEveryPhaseFailed(t *testing.T) {
	prober := ttlFailingProber{fakeProber: newFakeProber(map[int]pinger.HopReply{
		255: {SrcIP: "8.8.8.8", Responded: true, ReachedDest: true},
		22:  {SrcIP: "8.8.8.8", Responded: true, ReachedDest: true},
	}), failUpTo: unresponsiveMaxHops}
	cfg := (&Config{}).withDefaults() // limits unresponsive hops
	_, _, err := routeRound(context.Background(), prober, &fakeHopSocket{}, "8.8.8.8", cfg, nil, cfg.MaxHops, nil)
	var sendErr *routeSendError
	if errors.As(err, &sendErr) {
		t.Fatalf("err = %v although the later phases were sent", err)
	}
}

func waitFor(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for: %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// destProber records the destination of every probe and can refuse to open
// a socket for chosen destinations.
type destProber struct {
	*fakeProber
	mu       sync.Mutex
	dests    []string
	failOpen map[string]bool
}

func (p *destProber) OpenHopSocket(ctx context.Context, dest string) (HopSocket, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.failOpen[dest] {
		return nil, errors.New("cannot open socket for " + dest)
	}
	return &fakeHopSocket{}, nil
}

func (p *destProber) ProbeHop(ctx context.Context, s HopSocket, dest string, ttl, traceID int, timeout time.Duration) (pinger.HopReply, error) {
	p.mu.Lock()
	p.dests = append(p.dests, dest)
	p.mu.Unlock()
	return pinger.HopReply{SrcIP: dest, Responded: true, ReachedDest: true}, nil
}

func (p *destProber) probedSince(n int) []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.dests[n:]...)
}

func (p *destProber) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.dests)
}

// When DNS moves the target, probing follows at the next probe tick rather
// than at the next rediscovery, and the move is not a route flap.
func TestEngine_FollowsADestinationChangePromptly(t *testing.T) {
	target := newTestTarget("192.0.2.1")
	prober := &destProber{fakeProber: newFakeProber(nil), failOpen: map[string]bool{}}
	cfg := Config{ProbeInterval: 10 * time.Millisecond, HopTimeout: 20 * time.Millisecond,
		RediscoverEvery: 10 * time.Minute, MaxHops: 3}
	eng := NewEngine(prober, []*stats.TargetStats{target}, cfg)
	eng.Start()
	defer eng.Stop()
	waitFor(t, 2*time.Second, "first probes", func() bool { return prober.count() > 3 })

	target.SetIP("198.51.100.1")
	waitFor(t, 2*time.Second, "probes to the new address", func() bool {
		return slices.Contains(prober.probedSince(0), "198.51.100.1")
	})
	if n, _, desc := target.MTR().FlapInfo(); n != 0 {
		t.Fatalf("destination change counted as %d flap(s): %s", n, desc)
	}
}

// If no socket can be opened for the new address, the old one is not
// probed any more and the error is shown.
func TestEngine_StopsProbingTheOldDestinationWhenTheNewOneCannotOpen(t *testing.T) {
	target := newTestTarget("192.0.2.1")
	prober := &destProber{fakeProber: newFakeProber(nil), failOpen: map[string]bool{"198.51.100.1": true}}
	cfg := Config{ProbeInterval: 10 * time.Millisecond, HopTimeout: 20 * time.Millisecond,
		RediscoverEvery: 10 * time.Minute, MaxHops: 3}
	eng := NewEngine(prober, []*stats.TargetStats{target}, cfg)
	eng.Start()
	defer eng.Stop()
	waitFor(t, 2*time.Second, "first probes", func() bool { return prober.count() > 3 })

	target.SetIP("198.51.100.1")
	waitFor(t, 2*time.Second, "open error shown", func() bool {
		return strings.Contains(target.MTR().Error(), "cannot open socket")
	})
	n := prober.count()
	time.Sleep(100 * time.Millisecond)
	if got := prober.probedSince(n); len(got) > 0 {
		t.Fatalf("kept probing after the destination moved: %v", got)
	}
}

func TestEngine_ProbingReportsConfirmedShorterRoute(t *testing.T) {
	for _, tt := range []struct {
		name      string
		routerTTL int
		desc      string
	}{
		{"fully discovered", 2, "path length: 3 → 2 hops"},
		{"timeout before a known router", 3, "path length: 4 → 2 hops"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const dest = "192.0.2.1"
				first := pinger.HopReply{SrcIP: "192.0.2.2", Responded: true}
				second := pinger.HopReply{SrcIP: "192.0.2.3", Responded: true}
				echo := pinger.HopReply{SrcIP: dest, Responded: true, ReachedDest: true}
				target := newTestTarget(dest)
				prober := newFakeProber(map[int]pinger.HopReply{1: first, tt.routerTTL: second, tt.routerTTL + 1: echo})
				var calls atomic.Int32
				eng := NewEngine(prober, []*stats.TargetStats{target}, Config{
					ProbeInterval: time.Second, RediscoverEvery: 10500 * time.Millisecond, MaxHops: 5,
					OnFlap: func(string, string) { calls.Add(1) },
				})
				eng.Start()
				defer eng.Stop()
				synctest.Wait()

				prober.setReplies(map[int]pinger.HopReply{1: first, 2: echo, 3: echo, 4: echo})
				time.Sleep(2 * time.Second)
				synctest.Wait()
				if count, _, _ := target.MTR().FlapInfo(); count != 0 || calls.Load() != 0 {
					t.Fatalf("before confirmation: recorded %d flaps, called OnFlap %d times", count, calls.Load())
				}
				time.Sleep(time.Second)
				synctest.Wait()
				if count, _, desc := target.MTR().FlapInfo(); count != 1 || calls.Load() != 1 || desc != tt.desc {
					t.Fatalf("after confirmation: recorded %d flaps (%q), called OnFlap %d times", count, desc, calls.Load())
				}
				time.Sleep(9 * time.Second)
				synctest.Wait()
				if count, _, _ := target.MTR().FlapInfo(); count != 1 || calls.Load() != 1 {
					t.Fatalf("after rediscovery: recorded %d flaps, called OnFlap %d times", count, calls.Load())
				}
			})
		})
	}
}
