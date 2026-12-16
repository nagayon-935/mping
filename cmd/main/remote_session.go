package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nagayon-935/mping/internal/hostsfile"
	"github.com/nagayon-935/mping/internal/remote"
	"github.com/nagayon-935/mping/internal/report"
	"github.com/nagayon-935/mping/internal/stats"
	ui "github.com/nagayon-935/mping/internal/ui"
	"github.com/rivo/tview"
)

// probeSpec is one resolved remote probe: name is shown in the UI and
// reports; ssh is passed to ssh. iface and source are what the probe's host
// measures through, "" to follow its routes.
type probeSpec struct {
	name   string
	ssh    string
	iface  string
	source string
}

// localProbeName is the group of what this host measures, which remote probes
// always include. No remote probe can have the name.
const localProbeName = "local"

// errRemoteReadOnly refuses what would have to be applied on every probe.
var errRemoteReadOnly = errors.New("not available with remote probes yet: adding or deleting hosts, stop, restart and reset")

// parseProbeNames checks the names given to --from and drops "local".
func parseProbeNames(raw []string) ([]string, error) {
	var names []string
	for _, name := range raw {
		name = strings.TrimSpace(name)
		if name == localProbeName {
			continue
		}
		if _, err := sshArgs(name); err != nil {
			return nil, fmt.Errorf("--from: %w", err)
		}
		if slices.Contains(names, name) {
			return nil, fmt.Errorf("--from: %s is given twice", name)
		}
		names = append(names, name)
	}
	return names, nil
}

// parseDocProbes validates every entry of probes: and drops plain "local".
func parseDocProbes(raw []hostsfile.Probe) ([]probeSpec, error) {
	var out []probeSpec
	seen := make(map[string]bool, len(raw))
	for _, p := range raw {
		if p.Name == localProbeName {
			if p.SSH != "" && p.SSH != localProbeName {
				return nil, fmt.Errorf("probes: %q is reserved for this host", localProbeName)
			}
			if p.Interface != "" || p.Source != "" {
				return nil, fmt.Errorf("probes: %q cannot have an interface or source: they are for remote hosts", localProbeName)
			}
			continue
		}
		if !sshHost.MatchString(p.Name) {
			return nil, fmt.Errorf("probes: invalid probe name %q (use letters, digits, '.', '_' and '-')", p.Name)
		}
		ssh := p.SSH
		if ssh == "" {
			ssh = p.Name
		}
		if _, err := sshArgs(ssh); err != nil {
			return nil, fmt.Errorf("probes: %s: %w", p.Name, err)
		}
		if seen[p.Name] {
			return nil, fmt.Errorf("probes: %s is given twice", p.Name)
		}
		seen[p.Name] = true
		spec := probeSpec{name: p.Name, ssh: ssh, iface: p.Interface}
		if p.Interface != "" {
			if err := remote.CheckInterface(p.Interface); err != nil {
				return nil, fmt.Errorf("probes: %s: %w", p.Name, err)
			}
		}
		if p.Source != "" {
			source, _, err := normalizeSourceAddr(p.Source)
			if err != nil {
				return nil, fmt.Errorf("probes: %s: %w", p.Name, err)
			}
			spec.source = source
		}
		out = append(out, spec)
	}
	return out, nil
}

// resolveProbes chooses the probes to run: --from wins when set (looking up
// matching names in probes: for their settings), otherwise probes:
// applies. Every entry in probes: is validated regardless.
func resolveProbes(from []string, fromSet bool, docProbes []hostsfile.Probe) ([]probeSpec, error) {
	defined, err := parseDocProbes(docProbes)
	if err != nil {
		return nil, err
	}
	if !fromSet {
		return defined, nil
	}
	byName := make(map[string]probeSpec, len(defined))
	for _, p := range defined {
		byName[p.name] = p
	}
	out := make([]probeSpec, 0, len(from))
	for _, name := range from {
		spec, ok := byName[name]
		if !ok {
			spec = probeSpec{name: name, ssh: name}
		}
		out = append(out, spec)
	}
	return out, nil
}

// validateRemoteConfig rejects settings that only this host would follow.
// They can come from the hosts file as well as from flags.
func validateRemoteConfig(cfg config) error {
	if len(cfg.probes) == 0 {
		return nil
	}
	var unsupported []string
	for _, s := range []struct {
		set  bool
		name string
	}{
		{cfg.mtuEnabled, "-m/--discovery-mtu"},
		{len(cfg.portSpecs) > 0, "-p/--port"},
		{len(cfg.httpURLs) > 0, "-H/--http"},
		{cfg.count > 0, "-c/--count"},
		{cfg.resolveAll, "--resolve-all"},
		{cfg.ifaceName != "", "-I/--interface"},
		{cfg.sourceAddr != "", "-S/--source"},
		{cfg.dnsServer != "", "-d/--dns-server"},
	} {
		if s.set {
			unsupported = append(unsupported, s.name)
		}
	}
	if len(unsupported) > 0 {
		return fmt.Errorf("remote probes (--from / probes:) do not support %s yet (check the flags and the hosts file)", strings.Join(unsupported, ", "))
	}
	for _, p := range cfg.probes {
		// The interface is the remote host's: only it can look it up.
		if err := validateBinding(config{sourceAddr: p.source, ipv4Only: cfg.ipv4Only, ipv6Only: cfg.ipv6Only}); err != nil {
			return fmt.Errorf("probes: %s: %w", p.name, err)
		}
	}
	return nil
}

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

// remoteProbePlan builds and validates the startup messages without I/O.
func remoteProbePlan(cfg config, specs []targetSpec) ([]remote.Target, []remote.Start, error) {
	if len(cfg.probes) == 0 {
		return nil, nil, nil
	}
	if len(specs) > remote.MaxTargets {
		return nil, nil, fmt.Errorf("remote probes support up to %d hosts, got %d", remote.MaxTargets, len(specs))
	}
	targets := make([]remote.Target, len(specs))
	for i, spec := range specs {
		targets[i] = remote.Target{ID: uint32(i + 1), Host: spec.resolveAddr()} //nolint:gosec // at most MaxTargets
	}
	for _, m := range remote.SplitTargets(targets) {
		if _, err := remote.Encode(m); err != nil {
			return nil, nil, fmt.Errorf("remote probes: %w", err)
		}
	}
	route := remote.RouteOff
	if cfg.mtr {
		route = remote.RouteMTR
	} else if cfg.trace {
		route = remote.RoutePath
	}
	settings := remote.Start{
		IntervalMS: cfg.intervalMs, TimeoutMS: cfg.timeoutMs, Size: cfg.packetSize,
		Network: resolveNetwork(cfg), Route: route, ASN: cfg.asnEnabled, PTR: cfg.ptrEnabled,
	}

	settingsByProbe := make([]remote.Start, len(cfg.probes))
	for i, ps := range cfg.probes {
		settings.Interface, settings.Source = ps.iface, ps.source
		if _, err := remote.Encode(&settings); err != nil {
			return nil, nil, fmt.Errorf("probes: %s: %w", ps.name, err)
		}
		settingsByProbe[i] = settings
	}
	return targets, settingsByProbe, nil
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
