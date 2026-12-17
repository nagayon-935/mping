package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/nagayon-935/mping/internal/remote"
	"github.com/nagayon-935/mping/internal/report"
	"github.com/nagayon-935/mping/internal/stats"
	ui "github.com/nagayon-935/mping/internal/ui"
	"github.com/rivo/tview"
)

// errRemoteReadOnly refuses what would have to be applied on every probe.
var errRemoteReadOnly = errors.New("not available with remote probes yet: adding or deleting hosts, stop, restart and reset")

// remoteProbe is one host of --from and the rows it measures.
type remoteProbe struct {
	name string
	rows []*stats.TargetStats
	conn *remote.Conn

	mu       sync.Mutex
	state    string          // stats.StateConnecting, ui.ProbeConnected or stats.StateDisconnected
	failure  *remote.Failure // why it is disconnected
	lastSeen time.Time       // set when it disconnects
}

// remoteProbes are the probes of one run. They are started once and not
// restarted. A nil *remoteProbes is a run without --from.
type remoteProbes struct {
	probes []*remoteProbe
	perRow int // rows of each probe
	ctx    context.Context
	stop   context.CancelFunc
	wg     sync.WaitGroup
}

// newRemoteProbes prepares the probes of cfg.probes, each measuring specs. It
// returns nil when there are none.
func newRemoteProbes(cfg config, specs []targetSpec) (*remoteProbes, error) {
	if len(cfg.probes) == 0 {
		return nil, nil
	}
	if remoteRealUID() == 0 {
		return nil, errRemoteAsRoot
	}
	targets, settingsByProbe, err := remoteProbePlan(cfg, specs)
	if err != nil {
		return nil, err
	}
	r := &remoteProbes{perRow: len(specs)}
	r.ctx, r.stop = context.WithCancel(context.Background())
	for probeIndex, ps := range cfg.probes {
		p := &remoteProbe{name: ps.name, state: stats.StateConnecting}
		byID := make(map[uint32]*stats.TargetStats, len(specs))
		for i, spec := range specs {
			t := newRemoteTarget(spec, ps.name, cfg)
			p.rows = append(p.rows, t)
			byID[targets[i].ID] = t
		}
		p.conn = &remote.Conn{
			Start:   func() (*remote.Process, error) { return startSSH(ps.ssh) },
			Targets: targets, Settings: settingsByProbe[probeIndex], Ingest: remote.NewIngest(byID, 0),
		}
		r.probes = append(r.probes, p)
	}
	return r, nil
}

// newRemoteTarget is the row of spec as measured by probe. The label names
// the probe, because logs, graphs and lists show rows of all probes together.
func newRemoteTarget(spec targetSpec, probe string, cfg config) *stats.TargetStats {
	t := newLabelledTarget(spec, spec.display()+ui.ProbeSuffix(probe), cfg)
	t.SetProbe(probe)
	t.SetMeasurementState(stats.StateConnecting)
	return t
}

func (r *remoteProbes) rowCount() int {
	if r == nil {
		return 0
	}
	return len(r.probes) * r.perRow
}

// targets are the rows of all probes, in the order groups refers to.
func (r *remoteProbes) targets() []*stats.TargetStats {
	if r == nil {
		return nil
	}
	var rows []*stats.TargetStats
	for _, p := range r.probes {
		rows = append(rows, p.rows...)
	}
	return rows
}

// groups is one group per probe, the local rows first.
func (r *remoteProbes) groups() []ui.TargetGroup {
	groups := make([]ui.TargetGroup, 1+len(r.probes))
	for g := range groups {
		groups[g].Name = localProbeName
		if g > 0 {
			groups[g].Name = r.probes[g-1].name
		}
		for i := range r.perRow {
			groups[g].Indices = append(groups[g].Indices, g*r.perRow+i)
		}
	}
	return groups
}

// describe adds the state of each probe to groups, made by r.groups.
func (r *remoteProbes) describe(groups []ui.TargetGroup) {
	if r == nil {
		return
	}
	for i, p := range r.probes {
		p.mu.Lock()
		status := &ui.ProbeStatus{State: p.state, LastSeen: p.lastSeen}
		if p.failure != nil {
			status.Reason = p.failure.Message
		}
		p.mu.Unlock()
		groups[i+1].Probe = status
	}
}

// start connects every probe. State changes are announced on cmds, so that
// the supervisor publishes them, and on logCh.
func (r *remoteProbes) start(cmds chan<- command, logCh chan<- string) {
	if r == nil {
		return
	}
	for _, p := range r.probes {
		r.wg.Go(func() { p.run(r.ctx, cmds, logCh) })
	}
}

func (r *remoteProbes) cancel() {
	if r != nil {
		r.stop()
	}
}

func (r *remoteProbes) wait() {
	if r != nil {
		r.wg.Wait()
	}
}

func (p *remoteProbe) run(ctx context.Context, cmds chan<- command, logCh chan<- string) {
	changed := func() {
		select {
		case cmds <- command{kind: cmdProbeChanged}:
		case <-ctx.Done(): // the supervisor may be waiting for this probe
		}
	}
	p.conn.Ingest.OnFlap = func(host, desc string) {
		postLog(logCh, logLine("yellow", fmt.Sprintf("Route flap %s: %s", tview.Escape(host), tview.Escape(desc))))
	}
	p.conn.OnReady = func() {
		p.set(ui.ProbeConnected, nil)
		for _, t := range p.rows {
			t.SetMeasurementState("running")
			t.RecordEvent("started", "Measurements started on "+p.name)
		}
		postLog(logCh, logLine("green", tview.Escape(p.name+": connected")))
		changed()
	}
	err := p.conn.Run(ctx)
	if err == nil {
		return // stopped with the session: the state stays what it was
	}
	failure := &remote.Failure{Exit: -1, Message: err.Error()}
	_ = errors.As(err, &failure)
	failure.Message = remote.Text(failure.Message)
	p.set(stats.StateDisconnected, failure)
	for _, t := range p.rows {
		t.SetMeasurementState(stats.StateDisconnected)
		t.RecordEvent("disconnected", p.name+": "+failure.Message)
	}
	postLog(logCh, logLine("red", tview.Escape(p.name+": disconnected: "+failure.Message)))
	changed()
}

func (p *remoteProbe) set(state string, failure *remote.Failure) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.state, p.failure, p.lastSeen = state, failure, p.conn.Ingest.LastSeen()
}

// report is the state of every probe for a saved report.
func (r *remoteProbes) report() []report.Probe {
	if r == nil {
		return nil
	}
	var out []report.Probe
	for _, p := range r.probes {
		p.mu.Lock()
		rp := report.Probe{Name: p.name, State: p.state}
		if f := p.failure; f != nil {
			rp.Reason = f.Message
			if f.Exit >= 0 {
				rp.ExitCode = &f.Exit
			}
		}
		p.mu.Unlock()
		if at := p.conn.Ingest.LastSeen(); !at.IsZero() {
			at = at.UTC()
			rp.LastSeen = &at
		}
		out = append(out, rp)
	}
	return out
}

// printProbeSummary says how each probe fared and reports whether all of
// them measured until the end.
func printProbeSummary(out io.Writer, r *remoteProbes) bool {
	if r == nil {
		return true
	}
	ok := true
	fmt.Fprintln(out, "--- remote probes ---")
	for _, p := range r.report() {
		switch p.State {
		case ui.ProbeConnected:
			fmt.Fprintf(out, "%s: ok\n", p.Name)
			continue
		case stats.StateConnecting:
			fmt.Fprintf(out, "%s: never started measuring: still connecting at exit\n", p.Name)
		default:
			what := "disconnected"
			if p.LastSeen == nil {
				what = "never started measuring"
			}
			code := ""
			if p.ExitCode != nil {
				code = fmt.Sprintf(" (ssh exit code %d)", *p.ExitCode)
			}
			fmt.Fprintf(out, "%s: %s%s: %s\n", p.Name, what, code, p.Reason)
		}
		ok = false
	}
	return ok
}
