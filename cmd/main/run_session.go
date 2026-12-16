package main

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/nagayon-935/mping/internal/pinger"
	"github.com/nagayon-935/mping/internal/stats"
	ui "github.com/nagayon-935/mping/internal/ui"
	"github.com/nagayon-935/mping/internal/web"
)

// session is the state of one run() invocation that outlives its reload
// iterations: what was started once at startup, and the configuration,
// hosts and network settings the next iteration is built from.
type session struct {
	errOut    io.Writer
	startup   config // as started; startup-only settings are read from here
	webSrc    *web.Source
	webSrv    webServer
	runUI     func(ui.RunOptions) error
	rc        *reloadCoordinator
	ids       *pinger.IDAllocator
	startedAt time.Time

	// durationCtx is nil without --duration.
	// watched is the hosts file's state as last read, shared by each
	// iteration's watcher (see superviseWatcher).
	watched *watchBaseline

	durationCtx      context.Context
	durationDeadline time.Time
	// durationExpired is set when --duration elapsed before measuring began.
	durationExpired bool

	cfg    config
	hosts  []targetSpec
	groups []ui.TargetGroup
	env    runEnv
	// targets are the last iteration's, for the exit summary.
	targets []*stats.TargetStats
	// remote is nil without --from.
	remote *remoteProbes
	// activePortSpecsRaw records the running port checks so a rebuild is
	// explained in the next iteration's Log.
	activePortSpecsRaw []string
	pendingWarnings    []string
}

type iterationOutcome int

const (
	iterationReload iterationOutcome = iota
	iterationExit
	iterationFailed
)

// iteration is one pass of the run loop: its supervisor and the values the
// UI is built from.
type iteration struct {
	sup               *supervisor
	interval, timeout time.Duration
	packetSize        int
	preLogs           []string
	// logCh carries route, health, PMTU, reload and web notices to the TUI Log.
	logCh      chan string
	sources    *sourceHints
	pmtuCancel context.CancelFunc
	pmtuDone   chan struct{}
}

// runIteration measures until the UI returns, then decides whether the loop
// re-enters. Failures are reported on errOut.
func (s *session) runIteration(first bool) iterationOutcome {
	if !first {
		// A full reload rebuilds transport-dependent settings as well as workers.
		if err := s.reresolveNetwork(); err != nil {
			s.webSrc.MarkStopped()
			fmt.Fprintf(s.errOut, "Error applying network settings: %v\n", err)
			return iterationFailed
		}
	}
	it, ok := s.startIteration(first)
	if !ok {
		if s.durationExpired {
			s.webSrc.MarkStopped()
			return iterationExit
		}
		return iterationFailed
	}
	if !s.runUIUntilDone(it) {
		return iterationFailed
	}
	if !s.prepareReload() {
		s.webSrc.MarkStopped()
		return iterationExit
	}
	return iterationReload
}

// reresolveNetwork re-derives the address family, source addresses and port
// specs from the reloaded configuration.
func (s *session) reresolveNetwork() error {
	if err := deriveRunEnv(&s.env, s.cfg, s.hosts); err != nil {
		return err
	}
	s.env.portSpecs = nil
	for _, raw := range s.cfg.portSpecs {
		spec, _ := pinger.ParsePortSpec(raw)
		s.env.portSpecs = append(s.env.portSpecs, spec)
	}
	return nil
}

// startIteration builds the iteration's targets, pinger and supervisor,
// starts measuring and publishes the supervisor to the web UI.
func (s *session) startIteration(first bool) (*iteration, bool) {
	cfg, hosts, env := s.cfg, s.hosts, s.env
	it := &iteration{
		interval: time.Duration(cfg.intervalMs) * time.Millisecond,
		timeout:  time.Duration(cfg.timeoutMs) * time.Millisecond,
		// The supervisor's OnFlap callback writes to logCh, so it must exist
		// before the supervisor is constructed.
		logCh:   make(chan string, 16),
		sources: newSourceHints(cfg, env),
	}

	s.targets = buildTargetsForIteration(hosts, cfg)
	bind := checkerBindConfig(cfg, env.bindIP)
	customResolver := newCustomResolver(cfg.dnsServer, bind)
	pingerOpts := buildPingerOptions(cfg, bind, env.resNetwork, customResolver)
	pingerOpts.IDs = s.ids

	ifaceMTU, mtuErr := getInterfaceMTU(cfg.ifaceName, env.bindIP, hosts[0].resolveAddr(), newDetectResolver(cfg), env.resNetwork)
	if mtuErr == nil {
		for _, t := range s.targets {
			t.SetIfaceMTU(ifaceMTU)
		}
	}

	makePinger := makePingerFactory(s.targets, pingerOpts, cfg, bind)
	var deferred deferredPMTU
	pmtuCtx := s.durationCtx
	if pmtuCtx == nil {
		pmtuCtx = context.Background()
	}
	it.packetSize, it.preLogs, deferred = setupPMTU(pmtuCtx, makePinger, cfg, ifaceMTU, s.targets, s.errOut)
	if s.durationCtx != nil && s.durationCtx.Err() != nil {
		// --duration ran out during the PMTU probes: nothing to measure.
		s.durationExpired = true
		return nil, false
	}
	it.preLogs = append(it.preLogs, s.pendingWarnings...)
	s.pendingWarnings = nil

	// From here on the remote rows are shown and reported like the local
	// ones; the supervisor keeps them from the local measurements.
	s.targets = append(s.targets, s.remote.targets()...)
	it.sup = newSupervisor(supervisorConfig{
		makePinger: func(size int, targets []*stats.TargetStats) pingerController {
			return makePingerFactory(targets, pingerOpts, cfg, bind)(size)
		},
		specs:  hosts,
		groups: s.groups, config: cfg,
		startedAt: s.startedAt, sourceIPv4: env.dispV4, sourceIPv6: env.dispV6, sources: it.sources,
		durationLimit: s.startup.duration, durationDeadline: s.durationDeadline,
		network:      env.resNetwork,
		packetSize:   it.packetSize,
		targets:      s.targets,
		interval:     it.interval,
		timeout:      it.timeout,
		portSpecs:    env.portSpecs,
		httpURLs:     cfg.httpURLs,
		bind:         bind,
		countLimited: cfg.count > 0,
		remote:       s.remote,
		logCh:        it.logCh,
	})
	it.sup.Start()
	if err := it.sup.startPinger(); err != nil {
		fmt.Fprintf(s.errOut, "Error starting pinger: %v\n", err)
		fmt.Fprintln(s.errOut, "This program requires root privileges (sudo) for raw ICMP sockets.")
		it.stopPMTU()
		it.sup.Shutdown()
		return nil, false
	}

	if deferred != nil {
		ctx, cancel := context.WithCancel(context.Background())
		it.pmtuCancel, it.pmtuDone = cancel, make(chan struct{})
		go func() {
			defer close(it.pmtuDone)
			deferred(ctx, func(line string) { postLog(it.logCh, line) })
		}()
	}

	s.webSrc.Set(newWebProvider(it.sup, cfg, len(env.portSpecs), it.logCh))
	if s.webSrv != nil {
		it.preLogs = append(it.preLogs, webAnnouncement(s.webSrv))
		if first {
			openBrowser(s.webSrv.ControlURL())
		}
	}
	return it, true
}

// runUIUntilDone runs the UI with the iteration's background watchers, then
// tears the iteration down. It reports false when the UI failed.
func (s *session) runUIUntilDone(it *iteration) bool {
	cfg, sup := s.cfg, it.sup

	// sig is closed to signal UI shutdown, either by the hosts-file watcher
	// or by --duration elapsing.
	sig := newReloadSignal()
	s.rc.tryLive = sup.reloadLive
	onFileChange := func() { s.rc.requestFileReload(sig, cfg.hostsFile, it.logCh) }
	if s.remote != nil {
		onFileChange = func() {
			reloadNotice(it.logCh, "The hosts file changed. Restart mping to apply it: remote probes do not support reloading yet.")
		}
	}
	watchCancel, watchDone := startWatcher(cfg.hostsFile, s.watched, onFileChange, it.logCh)

	// The duration watch converges --duration onto the same sig /
	// ExternalCloseCh path as a reload: it requests no reload, so once the UI
	// returns prepareReload finds none pending and the run exits exactly as
	// it would after a plain 'q' quit.
	stopDurationWatch := watchDurationLimit(s.durationCtx, sig, it.logCh)

	runOpts := buildRunOptions(runOptionsParams{
		targets: s.targets, interval: it.interval, timeout: it.timeout,
		// Each natural count completion sends a notification, including
		// after a restart. Other monitors and duration/reload handling
		// remain active.
		doneCh: sup.finished,
		dispV4: s.env.dispV4, dispV6: s.env.dispV6, sources: it.sources,
		packetSize: it.packetSize, preLogs: it.preLogs, cfg: cfg,
		sup: sup, sig: sig, logCh: it.logCh,
		currentGroups: s.groups,
	})
	if s.webSrv != nil {
		runOpts.WebControlURL = s.webSrv.ControlURL()
	}
	uiErr := s.runUI(runOpts)
	// Stop accepting browser edits before the host list is captured and the
	// supervisor torn down: an edit accepted from here on would be
	// acknowledged and then lost. The final state (stopped, or running again
	// after a reload) is set later and still reaches open streams.
	s.webSrc.MarkReloading()
	if snap := sup.targetSnap.Load(); snap != nil {
		s.targets, s.hosts, s.groups = snap.targets, snap.specs, snap.groups
	}
	stopDurationWatch()
	if uiErr != nil {
		s.webSrc.MarkStopped()
		fmt.Fprintf(s.errOut, "Error running application: %v\n", uiErr)
	}
	it.stopPMTU()
	finishIteration(sup, watchCancel, watchDone)
	return uiErr == nil
}

// prepareReload applies a pending reload request, if any, and queues the Log
// notices the next iteration shows. It reports whether the loop re-enters.
func (s *session) prepareReload() bool {
	pending := s.rc.takePending()
	if pending == nil {
		return false
	}
	s.hosts, s.groups, s.cfg = pending.specs, pending.groups, pending.cfg
	s.webSrc.MarkReloading()
	s.pendingWarnings = reloadWarnings(s.startup, s.cfg, s.activePortSpecsRaw)
	// Remote probes are startup-only; keep the startup list so the UI does not
	// become read-only after a reload adds probes: to the file.
	s.cfg.probes = s.startup.probes
	s.activePortSpecsRaw = append([]string(nil), s.cfg.portSpecs...)
	return true
}

// stopPMTU joins all discoveries before the iteration's targets are torn down.
func (it *iteration) stopPMTU() {
	if it.pmtuCancel != nil {
		it.pmtuCancel()
		<-it.pmtuDone
	}
}
