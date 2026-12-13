package main

import (
	"bytes"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/nagayon-935/mping/internal/mtr"
	"github.com/nagayon-935/mping/internal/pinger"
	"github.com/nagayon-935/mping/internal/stats"
	"github.com/nagayon-935/mping/internal/ui"
)

type partialRegistrationPinger struct {
	*liveFakePinger
	addErr    error
	added     []*stats.TargetStats
	addresses []string
	removed   []*stats.TargetStats
}

func (p *partialRegistrationPinger) AddTarget(target *stats.TargetStats) error {
	p.added = append(p.added, target)
	p.addresses = append(p.addresses, target.ResolveAddress())
	if len(p.added) == 2 {
		return p.addErr
	}
	return nil
}

func (p *partialRegistrationPinger) RemoveTarget(target *stats.TargetStats) {
	p.removed = append(p.removed, target)
}

func TestLiveReloadRollsBackPartialRegistration(t *testing.T) {
	specs := []targetSpec{{Host: "192.0.2.1"}, {Host: "192.0.2.2"}}
	targets := buildTargetsForIteration(specs, config{})
	groups := []ui.TargetGroup{{Name: "original", Indices: []int{0, 1}}}
	p := &partialRegistrationPinger{liveFakePinger: newLiveFakePinger(), addErr: errors.New("ID allocation failed")}
	s := newSupervisor(supervisorConfig{
		targets: targets, specs: specs, groups: groups,
		makePinger: fixedPinger(p),
	})
	s.Start()
	t.Cleanup(s.Shutdown)
	if err := s.startPinger(); err != nil {
		t.Fatal(err)
	}
	before := targets[0].GetView()
	updated := []targetSpec{
		{Host: "new.example", PinnedIP: "192.0.2.3", Name: "new"},
		specs[1],
		{Host: "192.0.2.4"},
		{Host: "192.0.2.5"},
	}
	if applied, _, err := s.reloadLive(config{}, updated, nil); applied || err != p.addErr {
		t.Fatalf("reload = %v, %v; want false, %v", applied, err, p.addErr)
	}
	if !reflect.DeepEqual(p.addresses, []string{"192.0.2.3", "192.0.2.4"}) ||
		len(p.removed) != 1 || p.removed[0] != p.added[0] {
		t.Fatalf("registration addresses = %v, rollback = %v", p.addresses, p.removed)
	}
	set := s.liveTargets()
	if !reflect.DeepEqual(set.Targets, targets) || !reflect.DeepEqual(set.Groups, groups) ||
		!reflect.DeepEqual(s.cfg.specs, specs) || len(s.removed) != 0 ||
		!reflect.DeepEqual(targets[0].GetView(), before) {
		t.Fatal("failed registration changed membership, groups, archive or existing statistics")
	}
}

func TestLiveReloadReusesPinnedDuplicatesInOrder(t *testing.T) {
	specs := []targetSpec{
		{Host: "router.example", PinnedIP: "192.0.2.1", Name: "first"},
		{Host: "router.example", PinnedIP: "192.0.2.1", Name: "second"},
		{Host: "router.example", PinnedIP: "192.0.2.2", Name: "other"},
	}
	targets := buildTargetsForIteration(specs, config{})
	targets[0].SetIfaceMTU(9000)
	s := newSupervisor(supervisorConfig{targets: targets, specs: specs})
	s.Start()
	t.Cleanup(s.Shutdown)

	updated := []targetSpec{specs[2], specs[1], specs[0], specs[0]}
	cfg := config{healthFailures: 5, healthRecoveries: 2, healthWindow: 30 * time.Second}
	if applied, _, err := s.reloadLive(cfg, updated, nil); !applied || err != nil {
		t.Fatalf("reload = %v, %v", applied, err)
	}
	got := s.liveTargets().Targets
	if len(got) != 4 || got[0] != targets[2] || got[1] != targets[0] || got[2] != targets[1] {
		t.Fatalf("reload did not reuse duplicate targets in order: %v", got)
	}
	for i, target := range got {
		if target.DisplayName() != updated[i].display() {
			t.Errorf("target %d display name = %q, want %q", i, target.DisplayName(), updated[i].display())
		}
	}
	added := got[3]
	if added == targets[0] || added == targets[1] || added == targets[2] {
		t.Fatal("additional duplicate reused an existing identity")
	}
	view := added.GetView()
	if added.ResolveAddress() != "192.0.2.1" || view.IfaceMTU != 9000 || view.Health.WindowSeconds != 30 {
		t.Fatalf("new target address = %q, interface MTU = %d, health window = %g", added.ResolveAddress(), view.IfaceMTU, view.Health.WindowSeconds)
	}
}

func TestLiveEditsKeepStatisticsAndStoppedState(t *testing.T) {
	a, b := stats.NewTargetStats("a"), stats.NewTargetStats("b")
	a.IncSent()
	a.OnSuccess(5*time.Millisecond, 64)
	a.MTR().EnsureLen(1)
	a.MTR().RecordReply(1, "1.1.1.1", stats.HopAnnotation{}, time.Millisecond)
	port := stats.NewPortCheckResult(443, "tcp")
	port.SetResult("Open", time.Millisecond)
	a.SetPortResults([]*stats.PortCheckResult{port})
	s := newSupervisor(supervisorConfig{targets: []*stats.TargetStats{a, b}, specs: []targetSpec{{Host: "a"}, {Host: "b"}}, groups: []ui.TargetGroup{{Name: "group", Indices: []int{0, 1}}}})
	s.Start()
	defer s.Shutdown()
	before := a.GetView()
	if err := s.addHost("c"); err != nil {
		t.Fatal(err)
	}
	set := s.liveTargets()
	if set.Targets[0] != a || !reflect.DeepEqual(a.GetView(), before) {
		t.Fatal("existing statistics changed")
	}
	if s.stateSnapshot() != stateStopped || set.Targets[2].GetView().Sent != 0 {
		t.Fatal("edit resumed stopped session")
	}
	if err := s.deleteTargetID(b.ID()); err != nil {
		t.Fatal(err)
	}
	if got := s.liveTargets().Groups[0].Indices; !reflect.DeepEqual(got, []int{0}) {
		t.Fatalf("groups=%v", got)
	}
	if err := s.addHost("b"); err != nil {
		t.Fatal(err)
	}
	if s.liveTargets().Targets[2].ID() == b.ID() {
		t.Fatal("re-added target reused identity")
	}
	if !reflect.DeepEqual(a.GetView(), before) {
		t.Fatal("delete/re-add changed surviving statistics")
	}
}

func TestLiveEditFailureAndStaleDeletionPreserveTargets(t *testing.T) {
	a, b := stats.NewTargetStats("same"), stats.NewTargetStats("same")
	p := newLiveFakePinger()
	p.failAdd = true
	s := newSupervisor(supervisorConfig{targets: []*stats.TargetStats{a, b}, specs: []targetSpec{{Host: "same"}, {Host: "same"}}, makePinger: fixedPinger(p)})
	s.Start()
	defer s.Shutdown()
	if err := s.startPinger(); err != nil {
		t.Fatal(err)
	}
	if err := s.addHost("new"); err == nil {
		t.Fatal("expected failure")
	}
	if err := s.deleteTargetID(0); err == nil {
		t.Fatal("inactive target deleted")
	}
	if got := s.liveTargets().Targets; len(got) != 2 || got[0] != a || got[1] != b {
		t.Fatal("failed edit changed active targets")
	}
}

func TestDeletingDuplicateOccurrencePreservesExactGroup(t *testing.T) {
	s := newSupervisor(supervisorConfig{targets: []*stats.TargetStats{stats.NewTargetStats("same"), stats.NewTargetStats("same"), stats.NewTargetStats("other")}, specs: []targetSpec{{Host: "same"}, {Host: "same"}, {Host: "other"}}, groups: []ui.TargetGroup{{Name: "first", Indices: []int{0}}, {Name: "second", Indices: []int{1}}}})
	if err := s.removeTarget(0); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(s.cfg.groups, []ui.TargetGroup{{Name: "second", Indices: []int{0}}}) {
		t.Fatalf("wrong duplicate retained: %v", s.cfg.groups)
	}
}

func TestPublishTargetsAdvancesPublishVersionAfterStore(t *testing.T) {
	s := &supervisor{}
	p := webProvider{snapshot: s.targetSnap.Load, publishVersion: s.targetPub.Load}
	before := p.PublishVersion()
	s.publishTargets()
	if s.targetSnap.Load() == nil {
		t.Fatal("snapshot not published")
	}
	if p.PublishVersion() == before {
		t.Fatal("publish version did not advance")
	}
}

// TestLiveReloadSwitchesRouteModeWithoutRestarting checks that a reload that
// only switches between traceroute and mtr replaces the route engine in
// place, keeping the ping counters, while turning route monitoring off still
// takes the full-rebuild path.
func TestLiveReloadSwitchesRouteModeWithoutRestarting(t *testing.T) {
	cfg, _, _, _, err := parseArgs([]string{"-T", "192.0.2.1"})
	if err != nil {
		t.Fatal(err)
	}
	specs := []targetSpec{{Host: "192.0.2.1"}}
	targets := buildTargetsForIteration(specs, cfg)
	s := newSupervisor(supervisorConfig{config: cfg, specs: specs, targets: targets,
		makePinger: fixedPinger(&fakePinger{}), interval: time.Second, timeout: time.Second})
	s.Start()
	defer s.Shutdown()
	if err := s.startPinger(); err != nil {
		t.Fatal(err)
	}
	targets[0].OnSuccess(3*time.Millisecond, 64)
	engine := func() (e *mtr.Engine) {
		_ = s.editTargets(func(s *supervisor) error { e = s.routeEngine; return nil })
		return e
	}
	before := engine()

	monitor := cfg
	monitor.trace, monitor.mtr = false, true
	applied, reason, err := s.reloadLive(monitor, specs, nil)
	if err != nil || !applied || !strings.Contains(reason, "switched to mtr") {
		t.Fatalf("reload = %v %q %v, want a live switch to mtr", applied, reason, err)
	}
	if after := engine(); after == nil || after == before {
		t.Fatal("the route engine was not replaced")
	}
	set := s.liveTargets()
	if set.Route != ui.RouteMonitor {
		t.Errorf("route mode = %v, want RouteMonitor", set.Route)
	}
	if v := set.Targets[0].GetView(); v.Recv != 1 {
		t.Errorf("ping counters lost: recv = %d", v.Recv)
	}

	off := monitor
	off.mtr = false
	if ok, reason, err := s.reloadLive(off, specs, nil); ok || err != nil || !strings.Contains(reason, "traceroute/mtr") {
		t.Fatalf("turning route monitoring off = %v %q %v, want a rebuild", ok, reason, err)
	}
}

// TestRun_LiveHostEdits drives the TUI's OnAddHost / OnDeleteTarget callbacks
// through run(): valid edits apply live to the running session (one
// persistent UI run, no reload), and rejected edits leave the target list
// untouched.
func TestRun_LiveHostEdits(t *testing.T) {
	tests := []struct {
		name        string
		hosts       []string
		edit        func(ui.RunOptions) error
		wantErr     bool
		wantTargets int
	}{
		{"adding a new host keeps the session", []string{"example.com"}, func(o ui.RunOptions) error { return o.OnAddHost("newhost.example.com") }, false, 2},
		{"adding a duplicate host is rejected", []string{"example.com"}, func(o ui.RunOptions) error { return o.OnAddHost("example.com") }, true, 1},
		{"deleting one host keeps the session", []string{"host-a", "host-b"}, func(o ui.RunOptions) error { return o.OnDeleteTarget(o.Targets[1].ID()) }, false, 1},
		{"deleting the last host is rejected", []string{"example.com"}, func(o ui.RunOptions) error { return o.OnDeleteTarget(o.Targets[0].ID()) }, true, 1},
		{"deleting an unknown target is rejected", []string{"example.com"}, func(o ui.RunOptions) error { return o.OnDeleteTarget(0) }, true, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			uiRuns := 0
			stubRunSeams(t, func(opts ui.RunOptions) error {
				uiRuns++
				if err := tt.edit(opts); (err != nil) != tt.wantErr {
					t.Errorf("edit error = %v, wantErr %v", err, tt.wantErr)
				}
				if got := len(opts.TargetSource().Targets); got != tt.wantTargets {
					t.Errorf("live target count = %d, want %d", got, tt.wantTargets)
				}
				return nil
			})
			newPinger = func([]*stats.TargetStats, pinger.Options) pingerController { return newLiveFakePinger() }

			var out, errOut bytes.Buffer
			code := run(append([]string{"-S", "10.0.0.2"}, tt.hosts...), &out, &errOut)

			if code != 0 {
				t.Fatalf("expected 0, got %d; stderr: %s", code, errOut.String())
			}
			if uiRuns != 1 {
				t.Fatalf("expected one persistent UI run, got %d", uiRuns)
			}
		})
	}
}
