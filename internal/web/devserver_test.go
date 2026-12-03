package web

import (
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nagayon-935/mping/internal/report"
	"github.com/nagayon-935/mping/internal/stats"
)

// TestDevServer serves the dashboard over simulated targets so the UI can be
// inspected in a browser without raw-socket privileges. It is skipped unless
// MPING_WEB_DEV_PORT is set:
//
//	MPING_WEB_DEV_PORT=8090 go test -run TestDevServer -timeout 0 -v ./internal/web
//
// Set MPING_WEB_DEV_UNTRUSTED=1 to include HTML-shaped host/PTR fixtures for
// the browser's text-rendering checks. Normal previews use readable names.
// MPING_WEB_DEV_LAYOUT=1 exercises long names, full IPv6 and large RTT values.
// It logs the control URL (MPING_WEB_DEV_TOKEN pins the token, e.g. for
// jstest/e2e.mjs) and runs until interrupted (Ctrl-C).
func TestDevServer(t *testing.T) {
	raw := os.Getenv("MPING_WEB_DEV_PORT")
	if raw == "" {
		t.Skip("set MPING_WEB_DEV_PORT to run the simulated dashboard")
	}
	port, err := strconv.Atoi(raw)
	if err != nil {
		t.Fatalf("MPING_WEB_DEV_PORT: %v", err)
	}

	sim := newSimulation(os.Getenv("MPING_WEB_DEV_UNTRUSTED") == "1", os.Getenv("MPING_WEB_DEV_LAYOUT") == "1")
	src := NewSource()
	src.Set(sim)
	token := os.Getenv("MPING_WEB_DEV_TOKEN")
	if token == "" {
		if token, err = NewToken(); err != nil {
			t.Fatal(err)
		}
	}
	s, err := start(Options{Port: port, Source: src}, token)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	t.Logf("dashboard: %s", s.ControlURL())

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt)
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for step := 0; ; step++ {
		select {
		case <-stop:
			src.MarkStopped()
			return
		case <-tick.C:
			sim.step(step)
		}
	}
}

type simTarget struct {
	ts       *stats.TargetStats
	baseMs   float64
	jitterMs float64
	lossProb float64
}

// simulation is a Provider and Controller; mu guards targets, which the
// tick loop and HTTP handlers touch concurrently.
type simulation struct {
	mu      sync.Mutex
	targets []simTarget
	http    []*stats.HTTPCheckResult
	stopped bool
}

func newSimulation(includeUntrusted, longValues bool) *simulation {
	mk := func(host, ip, ptr string, base, jitter, loss float64) simTarget {
		ts := stats.NewTargetStats(host)
		ts.ConfigureHealth(stats.DefaultHealthPolicy())
		ts.SetIP(ip)
		if ptr != "" {
			ts.SetPTR(ptr)
		}
		ts.SetASNInfo("AS64500", "JP", "Example Networks")
		return simTarget{ts: ts, baseMs: base, jitterMs: jitter, lossProb: loss}
	}
	clientHost, clientPTR := "client.example", "client.lab.example"
	if includeUntrusted {
		clientHost, clientPTR = "<script>alert(1)</script>", "\"><img src=x onerror=alert(1)>"
	}
	if longValues {
		clientHost = strings.Join([]string{strings.Repeat("a", 63), strings.Repeat("b", 63), strings.Repeat("c", 63), strings.Repeat("d", 61)}, ".")
		clientPTR = clientHost
	}
	sim := &simulation{targets: []simTarget{
		mk("core-rtr1.example", "192.0.2.1", "core-rtr1.lab.example", 1.2, 0.3, 0),
		mk("core-rtr2.example", "192.0.2.2", "", 2.5, 0.6, 0.01),
		mk("cdn.example", "198.51.100.10", "edge-nrt.cdn.example", 70, 25, 0.02),
		mk("flaky.example", "198.51.100.20", "", 35, 8, 0.3),
		mk("down.example", "203.0.113.9", "", 0, 0, 1),
		mk(clientHost, "2001:db8::1", clientPTR, 12, 2, 0),
	}}
	if longValues {
		client := &sim.targets[5]
		client.ts.SetIP("ffff:ffff:ffff:ffff:ffff:ffff:255.255.255.255")
		client.ts.SetASNInfo("AS4294967295", "JP", strings.Repeat("Long organization name ", 20))
		client.baseMs, client.jitterMs = 1e9, 1e8
	}
	m := sim.targets[2].ts.MTR()
	m.EnsureLen(4)
	m.SetIP(1, "192.0.2.254", stats.HopAnnotation{})
	m.SetPTR(1, "192.0.2.254", "gw1.lab.example")
	firstPort := 443
	if longValues {
		firstPort = 65535
	}
	ports := []*stats.PortCheckResult{stats.NewPortCheckResult(firstPort, "tcp"), stats.NewPortCheckResult(53, "udp")}
	ports[0].SetResult("Open", 4*time.Millisecond)
	ports[1].SetResult("Filtered", 0)
	sim.targets[0].ts.SetPortResults(ports)
	httpURL := "https://status.example/health"
	if longValues {
		httpURL += "?check=" + strings.Repeat("long-path-segment-", 120)
	}
	hc := stats.NewHTTPCheckResult(httpURL)
	hc.SetResult(200, 42*time.Millisecond, nil)
	sim.http = []*stats.HTTPCheckResult{hc}
	return sim
}

func (s *simulation) step(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return
	}
	for i, st := range s.targets {
		st.ts.IncSent()
		if rand.Float64() < st.lossProb {
			st.ts.OnFailure("Request timeout")
			continue
		}
		wave := math.Sin(float64(n+i*7)/20) * st.jitterMs
		ms := math.Max(0.05, st.baseMs+wave+rand.NormFloat64()*st.jitterMs/3)
		st.ts.OnSuccess(time.Duration(ms*float64(time.Millisecond)), 57)
	}
	if len(s.targets) < 3 {
		return
	}
	m := s.targets[2].ts.MTR()
	// A statistics reset clears the path; rediscover it like the real engine.
	m.EnsureLen(4)
	for ttl, ip := range []string{"192.0.2.254", "198.51.100.1", "", "198.51.100.10"} {
		if ip == "" {
			m.RecordLoss(ttl + 1)
			continue
		}
		m.RecordReply(ttl+1, ip, stats.HopAnnotation{ASN: "AS64500", Country: "JP", Org: "Example Networks"}, time.Duration((5+ttl*20)*int(time.Millisecond)))
	}
	if n%40 == 0 && len(s.targets) > 3 {
		s.targets[3].ts.RecordEvent("route", "simulated route change")
	}
}

func (s *simulation) Targets() []*stats.TargetStats {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.targetsLocked()
}

func (s *simulation) targetsLocked() []*stats.TargetStats {
	out := make([]*stats.TargetStats, len(s.targets))
	for i, st := range s.targets {
		out[i] = st.ts
	}
	return out
}

func (s *simulation) HTTPResults() []*stats.HTTPCheckResult { return s.http }

func (s *simulation) AddHost(host string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, st := range s.targets {
		if st.ts.Host() == host {
			return fmt.Errorf("host %q is already in the list", host)
		}
	}
	ts := stats.NewTargetStats(host)
	ts.ConfigureHealth(stats.DefaultHealthPolicy())
	ts.SetIP("192.0.2.200")
	if s.stopped {
		ts.SetMeasurementState("stopped")
	}
	s.targets = append(s.targets, simTarget{ts: ts, baseMs: 8, jitterMs: 1})
	return nil
}

func (s *simulation) DeleteTarget(id uint64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.targets) == 1 {
		return errors.New("cannot delete the last host")
	}
	for i, st := range s.targets {
		if st.ts.ID() == id {
			s.targets = slices.Delete(slices.Clone(s.targets), i, i+1)
			return nil
		}
	}
	return errors.New("selected target is no longer active")
}

func (s *simulation) ResetStats() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, st := range s.targets {
		st.ts.Reset()
	}
}

func (s *simulation) Frame() (Meta, []*stats.TargetStats) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Groups hold the first five simulated hosts while they still exist;
	// anything added or left over shows as Ungrouped.
	ids := func(hosts ...string) []uint64 {
		var out []uint64
		for _, st := range s.targets {
			if slices.Contains(hosts, st.ts.Host()) {
				out = append(out, st.ts.ID())
			}
		}
		return out
	}
	return Meta{
		IntervalMs: 250,
		Features:   Features{MTR: true, Port: true, HTTP: true, ASN: true, PTR: true},
		Thresholds: Thresholds{RTTWarnMs: 50, RTTCritMs: 200, JitterWarnMs: 10, JitterCritMs: 50, LossWarnPct: 20, LossCritPct: 80},
		Groups: []Group{
			{Name: "core", TargetIDs: ids("core-rtr1.example", "core-rtr2.example")},
			{Name: "internet", TargetIDs: ids("cdn.example", "flaky.example", "down.example")},
		},
	}, s.targetsLocked()
}

func (s *simulation) setStopped(stopped bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopped = stopped
	state := "running"
	if stopped {
		state = "stopped"
	}
	for _, st := range s.targets {
		st.ts.SetMeasurementState(state)
	}
	return nil
}
func (s *simulation) StopMeasurements() error    { return s.setStopped(true) }
func (s *simulation) RestartMeasurements() error { return s.setStopped(false) }
func (s *simulation) CaptureReport() (report.Report, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := report.Report{SchemaVersion: 1, CapturedAt: time.Now(), Scope: "session", State: "running"}
	if s.stopped {
		r.State = "stopped"
	}
	for _, st := range s.targets {
		r.Targets = append(r.Targets, report.NewTarget(st.ts))
	}
	r.CaptureCompletedAt = time.Now()
	return r, nil
}
