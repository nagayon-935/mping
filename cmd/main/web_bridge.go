package main

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"

	"github.com/nagayon-935/mping/internal/report"
	"github.com/nagayon-935/mping/internal/stats"
	"github.com/nagayon-935/mping/internal/ui"
	"github.com/nagayon-935/mping/internal/web"
	"github.com/rivo/tview"
)

// webStart and openBrowser are seams for tests, mirroring uiRun.
var (
	webStart    = startSplitWebUI
	openBrowser = defaultOpenBrowser
)

// defaultOpenBrowser launches the user's default browser on targetURL in the
// background (best-effort). The browser is never started as root: a
// setuid run drops to the real user, a sudo run starts it as the caller,
// and a run as root itself does not open one (the TUI shows the URL).
func defaultOpenBrowser(targetURL string) {
	_ = asRealUser(func() error {
		args := browserCommand(runtime.GOOS, os.Geteuid(), os.Getenv("SUDO_USER"), targetURL)
		if args == nil {
			return nil
		}
		cmd := exec.Command(args[0], args[1:]...)
		// The browser and everything it starts outlive this call: keep the
		// control token out of their environment.
		cmd.Env = browserEnv(os.Environ())
		if err := cmd.Start(); err != nil {
			return err
		}
		go func() { _ = cmd.Wait() }()
		return nil
	})
}

// browserCommand is the command that opens targetURL, or nil when no
// non-root user to open it as is known (euid 0 without a sudo caller).
func browserCommand(goos string, euid int, sudoUser, targetURL string) []string {
	opener := "xdg-open"
	if goos == "darwin" {
		opener = "open"
	}
	if euid != 0 {
		return []string{opener, targetURL}
	}
	if sudoUser == "" || sudoUser == "root" {
		return nil
	}
	return []string{"sudo", "-u", sudoUser, "--", opener, targetURL}
}

// browserEnv is env without the web control token.
func browserEnv(env []string) []string { return webProcessEnv(env) }

// startWebUI starts the dashboard when --web is set, returning a nil server
// when it is off. ok=false means it was requested but could not start; the
// error has already been written to errOut.
func startWebUI(cfg config, src *web.Source, errOut io.Writer) (srv webServer, ok bool) {
	if !cfg.webEnabled {
		return nil, true
	}
	token := os.Getenv("MPING_WEB_TOKEN")
	if token != "" {
		if err := web.CheckToken(token); err != nil {
			fmt.Fprintf(errOut, "Error starting web UI: MPING_WEB_TOKEN: %v\n", err)
			return nil, false
		}
	}
	srv, err := webStart(web.Options{Port: cfg.webPort, Source: src, Token: token})
	if err != nil {
		fmt.Fprintf(errOut, "Error starting web UI: %v\n", err)
		return nil, false
	}
	return srv, true
}

// webAnnouncement is the Log line offering the web UI. The control link
// carries the token; the TUI's Log never leaves the terminal.
func webAnnouncement(srv webServer) string {
	return logLine("blue", tview.Escape("Web UI: "+srv.ControlURL()))
}

// closeWebUI stops srv (nil-safe). A shutdown error only means a stream
// had to be cut off; it never changes mping's exit status.
func closeWebUI(srv webServer, errOut io.Writer) {
	if srv == nil {
		return
	}
	if err := srv.Close(); err != nil {
		fmt.Fprintf(errOut, "Warning: %v\n", err)
	}
}

// webProvider adapts one run-loop iteration's supervisor to web.Provider
// and, through webController, to web.Controller.
type webProvider struct {
	webController
	// snapshot returns the supervisor's latest published targetSnapshot (nil
	// before the first publish). Each Frame reads it exactly once.
	snapshot func() *targetSnapshot
	// publishVersion counts targetSnapshot publishes (nil: no versioning).
	publishVersion func() uint64
	httpResults    func() []*stats.HTTPCheckResult
	base           web.Meta
}

func newWebProvider(sup *supervisor, cfg config, portCount int, logCh chan<- string) webProvider {
	return webProvider{
		webController:  webController{sup: sup, logCh: logCh},
		snapshot:       sup.targetSnap.Load,
		publishVersion: sup.targetPub.Load,
		httpResults:    sup.httpResults,
		base:           webMeta(cfg, portCount),
	}
}

// A signature drift would silently make the web UI read-only.
var _ web.Controller = webController{}

// webController applies browser edits through the same supervisor calls the
// TUI uses (serialised on the supervisor's command loop) and notes each one
// in the TUI Log pane so the terminal user sees changes made elsewhere.
type webController struct {
	sup   *supervisor
	logCh chan<- string
}

func (c webController) AddHost(host string) error {
	if err := c.sup.addHost(host); err != nil {
		return err
	}
	c.logf("added host %s", host)
	return nil
}

func (c webController) DeleteTarget(id uint64) error {
	host := fmt.Sprintf("#%d", id)
	for _, t := range c.sup.liveTargets().Targets {
		if t.ID() == id {
			host = t.DisplayName()
		}
	}
	if err := c.sup.deleteTargetID(id); err != nil {
		return err
	}
	c.logf("deleted %s", host)
	return nil
}

func (c webController) ResetStats() error {
	if err := c.sup.resetStats(); err != nil {
		return err
	}
	c.logf("reset statistics")
	return nil
}

func (c webController) StopMeasurements() error {
	if err := c.sup.sendCmd(command{kind: cmdStop}); err != nil {
		return err
	}
	c.logf("stopped measurements")
	return nil
}

func (c webController) RestartMeasurements() error {
	if err := c.sup.sendCmd(command{kind: cmdRestart}); err != nil {
		return err
	}
	c.logf("restarted measurements")
	return nil
}

func (c webController) CaptureReport() (report.Report, error) {
	return c.sup.snapshotReport(0)
}

// logf posts to the TUI Log pane without ever blocking a web request on a
// busy terminal; a dropped line only loses the notice, not the edit. Values
// are escaped so a host like "[red]x" cannot inject tview colour tags.
func (c webController) logf(format string, args ...any) {
	postLog(c.logCh, logLine("blue", "web: "+tview.Escape(fmt.Sprintf(format, args...))))
}

// PublishVersion lets the web snapshot cache key on target-list publishes.
func (p webProvider) PublishVersion() uint64 {
	if p.publishVersion == nil {
		return 0
	}
	return p.publishVersion()
}

func (p webProvider) Targets() []*stats.TargetStats         { return p.snapshot().targetSet().Targets }
func (p webProvider) HTTPResults() []*stats.HTTPCheckResult { return p.httpResults() }

// Frame re-derives groups on every call: hosts added or deleted at runtime
// change which target IDs each group holds. Settings, measurement state,
// groups and targets all come from one snapshot read, so a concurrent edit
// or reload can never mix two versions in one frame.
func (p webProvider) Frame() (web.Meta, []*stats.TargetStats) {
	snap := p.snapshot()
	m := p.base
	if snap != nil {
		m = webMeta(snap.config, len(snap.config.portSpecs))
		m.MeasurementState = snap.measurementState
	}
	set := snap.targetSet()
	m.Groups = webGroups(set)
	return m, set.Targets
}

// webMeta captures the per-iteration settings the browser renders with;
// portCount is the number of parsed --port specs (env.portSpecs).
func webMeta(cfg config, portCount int) web.Meta {
	th := cfg.thresholds
	return web.Meta{
		IntervalMs: float64(cfg.intervalMs),
		Features: web.Features{
			Traceroute: cfg.trace,
			MTR:        cfg.mtr,
			Port:       portCount > 0,
			HTTP:       len(cfg.httpURLs) > 0,
			ASN:        cfg.asnEnabled,
			PTR:        cfg.ptrEnabled,
			MTU:        cfg.mtuEnabled,
		},
		Thresholds: web.Thresholds{
			RTTWarnMs:    stats.DurationMs(th.RTTWarn),
			RTTCritMs:    stats.DurationMs(th.RTTCrit),
			JitterWarnMs: stats.DurationMs(th.JitterWarn),
			JitterCritMs: stats.DurationMs(th.JitterCrit),
			LossWarnPct:  th.LossWarn,
			LossCritPct:  th.LossCrit,
		},
	}
}

// webGroups converts the UI's index-based groups to ID-based ones, dropping
// indices that no longer point at a live target.
func webGroups(set ui.TargetSet) []web.Group {
	groups := make([]web.Group, 0, len(set.Groups))
	for _, g := range set.Groups {
		ids := make([]uint64, 0, len(g.Indices))
		for _, i := range g.Indices {
			if i >= 0 && i < len(set.Targets) {
				ids = append(ids, set.Targets[i].ID())
			}
		}
		group := web.Group{Name: g.Name, TargetIDs: ids}
		if p := g.Probe; p != nil {
			group.Probe = &web.ProbeStatus{State: p.State, Reason: p.Reason}
			if !p.LastSeen.IsZero() {
				group.Probe.LastSeen = &p.LastSeen
			}
		}
		groups = append(groups, group)
	}
	return groups
}
