package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/nagayon-935/mping/internal/pinger"
	"github.com/nagayon-935/mping/internal/stats"
	ui "github.com/nagayon-935/mping/internal/ui"
	"github.com/nagayon-935/mping/internal/web"
)

const (
	pmtuMaxPayload     = 9872             // max ICMP payload for 9900-byte jumbo frames (9900 - 20 IP - 8 ICMP)
	pmtuHeaderBytes    = 20 + 8           // IPv4 header (20) + ICMP header (8) subtracted from MTU to get max payload
	dnsResolveInterval = 60 * time.Second // how often each worker re-resolves the target hostname
	probePort          = "80"             // destination port used when detecting the preferred outbound IP

	// exitCodeNoResponse mirrors Apple's ping.c/ping6.c: exit(nreceived == 0
	// ? 2 : 0). Returned only when --count is set (a bounded, script-friendly
	// run) and every target finished with zero replies.
	exitCodeNoResponse = 2

	// exitCodeProbeFailed is returned when a remote probe (--from) never
	// started measuring or was disconnected at the end.
	exitCodeProbeFailed = 3
)

var uiRun = func(opts ui.RunOptions) error { return ui.Run(opts) }

func run(args []string, out io.Writer, errOut io.Writer) int {
	if len(args) > 0 && args[0] == "completion" {
		return runCompletion(args[1:], out, errOut)
	}
	if len(args) > 0 && args[0] == completeInterfacesCommand {
		return runCompleteInterfaces(out)
	}
	if len(args) > 0 && args[0] == webProcessCommand {
		return runWebProcess(args[1:], os.Stdin, out)
	}
	if len(args) > 0 && args[0] == watchProcessCommand {
		return runWatchProcess(os.Stdin, out)
	}
	if len(args) > 0 && args[0] == probeProcessCommand {
		return runProbeProcess(os.Stdin, out)
	}

	sp, code, ok := parseAndLoadHosts(args, out, errOut)
	if !ok {
		return code
	}
	cfg := sp.cfg
	if cfg.checkConfig {
		if _, _, err := remoteProbePlan(cfg, sp.hosts); err != nil {
			fmt.Fprintf(errOut, "Error: %v\n", err)
			return 1
		}
		if err := printCheckedConfig(out, sp); err != nil {
			fmt.Fprintf(errOut, "Error: %v\n", err)
			return 1
		}
		return 0
	}
	groups := sp.groups
	remotes, err := newRemoteProbes(cfg, sp.hosts)
	if err != nil {
		fmt.Fprintf(errOut, "Error: %v\n", err)
		return 1
	}
	if remotes != nil {
		groups = remotes.groups()
	}
	env, code, ok := prepareRunEnv(cfg, sp.hosts, out, errOut)
	if !ok {
		return code
	}
	// The web UI outlives reload iterations: it is started once here and
	// each iteration swaps its supervisor into webSrc.
	webSrc := web.NewSource()
	webSrv, ok := startWebUI(cfg, webSrc, errOut)
	if !ok {
		return 1
	}
	defer closeWebUI(webSrv, errOut)

	s := &session{
		errOut: errOut, startup: cfg,
		webSrc: webSrc, webSrv: webSrv, runUI: uiRun,
		rc:      newReloadCoordinator(sp.fs, sp.cliCfg, sp.cliHosts),
		watched: sp.watched,
		ids:     &pinger.IDAllocator{}, startedAt: time.Now().UTC(),
		cfg: cfg, hosts: sp.hosts, groups: groups, env: env, remote: remotes,
		activePortSpecsRaw: cfg.portSpecs,
	}

	// The --duration deadline bounds the whole run() invocation (an overall
	// session alarm, mirroring ping.c's -t) rather than being re-armed per
	// reload iteration — the same one-shot-from-startup treatment the web
	// server gets (a reload keeps its startup values or warns that a
	// restart is needed), unlike the source
	// address, which every reload re-resolves from the reloaded
	// ifaceName/sourceAddr. It is derived from the startup cfg so a YAML
	// reload cannot silently extend or shorten an already-running deadline.
	if cfg.duration > 0 {
		var cancelDuration context.CancelFunc
		s.durationCtx, cancelDuration = context.WithTimeout(context.Background(), cfg.duration)
		defer cancelDuration()
		s.durationDeadline, _ = s.durationCtx.Deadline()
	}

	// Main run loop, re-entered on a full reload.
	for first := true; ; first = false {
		switch s.runIteration(first) {
		case iterationFailed:
			return 1
		case iterationExit:
			anyReply := printExitSummary(out, s.targets)
			if s.cfg.count > 0 && !anyReply {
				return exitCodeNoResponse
			}
			if !printProbeSummary(out, s.remote) {
				return exitCodeProbeFailed
			}
			return 0
		}
	}
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// printExitSummary writes the per-target ping statistics shown after the TUI exits.
// It reports whether any target received a reply for the count-limited exit code.
func printExitSummary(out io.Writer, targets []*stats.TargetStats) bool {
	anyReply := false
	fmt.Fprintln(out, "\n--- mping statistics ---")
	for _, t := range targets {
		v := t.GetViewWindow(0)
		// Recv counts unique, on-time replies. Duplicates add no receipt,
		// and late replies belong to probes already counted in Loss.
		// The outcome of interrupted probes is unknown, not a loss.
		known := max(0, v.Sent-v.Interrupted)
		unanswered := max(0, known-v.Recv)
		lossRate := 0.0
		if known > 0 {
			lossRate = (float64(unanswered) / float64(known)) * 100
		}
		fmt.Fprintf(out, "%s (%s): %d packets transmitted, %d received", v.Host, v.IP, v.Sent, v.Recv)
		// Mirrors ping.c's "+N duplicates" / "N packets out of wait time":
		// both are omitted when zero.
		if v.Duplicates > 0 {
			fmt.Fprintf(out, ", +%d duplicates", v.Duplicates)
		}
		fmt.Fprintf(out, ", %.1f%% packet loss", lossRate)
		if v.LateReplies > 0 {
			fmt.Fprintf(out, ", %d packets out of wait time", v.LateReplies)
		}
		if inFlight := unanswered - v.Loss; inFlight > 0 {
			fmt.Fprintf(out, ", %d in flight at exit counted as lost", inFlight)
		}
		if v.Interrupted > 0 {
			fmt.Fprintf(out, ", %d interrupted by the lost connection", v.Interrupted)
		}
		fmt.Fprintln(out)
		if v.Recv > 0 {
			anyReply = true
			fmt.Fprintf(out, "rtt min/avg/max/stddev = %.3f/%.3f/%.3f/%.3f ms\n",
				float64(v.MinRTT.Microseconds())/1000.0,
				float64(v.AvgRTT.Microseconds())/1000.0,
				float64(v.MaxRTT.Microseconds())/1000.0,
				float64(v.StdDev.Microseconds())/1000.0)
		}
		fmt.Fprintln(out)
	}
	return anyReply
}
