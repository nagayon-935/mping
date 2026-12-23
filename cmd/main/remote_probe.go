package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"runtime/debug"
	"sync"
	"syscall"
	"time"

	"github.com/nagayon-935/mping/internal/mtr"
	"github.com/nagayon-935/mping/internal/pinger"
	"github.com/nagayon-935/mping/internal/remote"
	"github.com/nagayon-935/mping/internal/stats"
)

// mping measures from another host by running itself there over ssh, as
// `mping __probe` (see internal/remote). Nothing listens on the network and
// nothing stays behind: the probe lives as long as the connection.

// probeProcessCommand is the hidden subcommand the remote side runs as.
const probeProcessCommand = "__probe"

// metaPollInterval is how often a probe looks for changed target metadata.
const metaPollInterval = 500 * time.Millisecond

// routePollInterval is how often a probe looks for changed route snapshots.
const routePollInterval = time.Second

// runProbeProcess is `mping __probe`. Anyone who may run a privileged mping
// can start it by hand, so it takes nothing but measurement settings, all
// checked by internal/remote. It keeps its privileges for the raw sockets,
// which are opened inside privilege.Privileged as always, and opens no files.
// It returns the process exit code.
func runProbeProcess(in io.Reader, out io.Writer) int {
	// SIGHUP is how sshd ends a session. With SIGPIPE caught, writing to a
	// closed stdout is an error rather than the end of the process.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGPIPE)
	defer stop()
	p := &remote.Probe{Version: buildVersion(), Measure: measurePlan}
	return p.Serve(ctx, in, out)
}

// buildVersion is what the Go toolchain recorded about this build.
func buildVersion() string {
	info, ok := debug.ReadBuildInfo()
	if !ok || info.Main.Version == "" {
		return "unknown"
	}
	return info.Main.Version
}

// measurePlan pings the plan's targets and reports the outcomes through r.
func measurePlan(plan *remote.Plan, r *remote.Reporter) (func(), error) {
	cfg := config{
		asnEnabled: plan.Start.ASN, ptrEnabled: plan.Start.PTR,
		ipv4Only: plan.Start.Network == "ip4", ipv6Only: plan.Start.Network == "ip6",
		ifaceName: plan.Start.Interface, sourceAddr: plan.Start.Source,
	}
	bind, err := probeBind(cfg)
	if err != nil {
		return nil, &remote.Error{Code: remote.CodeInput, Message: err.Error()}
	}
	targets := make([]*stats.TargetStats, len(plan.Targets))
	for i, t := range plan.Targets {
		targets[i] = stats.NewTargetStats(t.Host)
		r.Observe(t.ID, targets[i])
	}
	opts := buildPingerOptions(cfg, bind, resolveNetwork(cfg), newCustomResolver("", bind))
	p := makePingerFactory(targets, opts, cfg, bind)(plan.Start.Size)
	interval := time.Duration(plan.Start.IntervalMS) * time.Millisecond
	if err := p.Start(interval, time.Duration(plan.Start.TimeoutMS)*time.Millisecond); err != nil {
		p.Stop()
		p.Wait()
		p.Close()
		return nil, err
	}

	var routeEngine *mtr.Engine
	if plan.Start.Route != remote.RouteOff {
		routeEngine = mtr.NewEngine(p.MTRProber(), targets, mtr.Config{
			PathOnly:   plan.Start.Route == remote.RoutePath,
			DisableASN: !plan.Start.ASN,
			DisablePTR: !plan.Start.PTR,
		})
		routeEngine.Start()
	}

	ctx, cancel := context.WithCancel(context.Background())
	var reporters sync.WaitGroup
	reporters.Go(func() { reportMeta(ctx, plan.Targets, targets, bind, r.Meta) })
	if routeEngine != nil {
		reporters.Go(func() { reportRoutes(ctx, plan.Targets, targets, r.Route) })
	}
	return func() {
		cancel()
		if routeEngine != nil {
			// Stop before the pinger: the engine probes through it.
			routeEngine.Stop()
		}
		p.Stop()
		p.Wait()
		p.Close()
		reporters.Wait()
	}, nil
}

// probeBind is what a probe measures through, checked on its own host.
func probeBind(cfg config) (pinger.BindConfig, error) {
	if err := validateBinding(cfg); err != nil {
		return pinger.BindConfig{}, err
	}
	bindIP, _, _, err := determineSourceIPs(cfg, nil)
	if err != nil {
		return pinger.BindConfig{}, err
	}
	return checkerBindConfig(cfg, bindIP), nil
}

// pollTargets visits each target immediately and then once per interval.
func pollTargets(ctx context.Context, interval time.Duration, targets []*stats.TargetStats, visit func(int, *stats.TargetStats)) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		for i, t := range targets {
			if ctx.Err() != nil {
				return
			}
			visit(i, t)
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return
		}
	}
}

// reportRoutes skips the initial empty snapshot but reports a cleared route.
func reportRoutes(ctx context.Context, ids []remote.Target, targets []*stats.TargetStats, send func(uint32, stats.RouteView, time.Time)) {
	sent := make([]stats.RouteView, len(targets))
	pollTargets(ctx, routePollInterval, targets, func(i int, t *stats.TargetStats) {
		v := t.MTR().Snapshot()
		if !v.Equal(sent[i]) {
			sent[i] = v
			send(ids[i].ID, v, time.Now())
		}
	})
}

// reportMeta sends each target's metadata whenever it changes.
func reportMeta(ctx context.Context, ids []remote.Target, targets []*stats.TargetStats, bind pinger.BindConfig, send func(remote.TargetMeta, time.Time)) {
	states := make([]metaState, len(targets))
	pollTargets(ctx, metaPollInterval, targets, func(i int, t *stats.TargetStats) {
		states[i].report(ids[i].ID, t, bind, send)
	})
}

type metaState struct {
	sent      remote.TargetMeta
	refreshAt time.Time
}

func (s *metaState) report(id uint32, t *stats.TargetStats, bind pinger.BindConfig, send func(remote.TargetMeta, time.Time)) {
	v, resolvedAt := t.Metadata()
	if v.IP == "" {
		return
	}

	m := s.sent
	at := time.Now()
	ipChanged := m.IP != v.IP
	// The source and MTU can change even if DNS still returns the same IP.
	if ipChanged || !at.Before(s.refreshAt) {
		source := getPreferredOutboundIPBoundFn(v.IP, "udp", bind)
		mtu, err := getInterfaceMTU(bind.Interface, source, "", nil, "")
		m.ID, m.IP, m.SourceIP, m.MTU = id, v.IP, source, mtu
		ttl := sourceHintTTL
		if source == "" || err != nil {
			ttl = sourceMissTTL
		}
		at = time.Now()
		s.refreshAt = at.Add(ttl)
		if ipChanged && !resolvedAt.IsZero() {
			at = resolvedAt
		}
	}
	m.ASN, m.Country, m.Org, m.PTR = v.ASN, v.Country, v.Org, v.PTR
	if m != s.sent {
		s.sent = m
		send(m, at)
	}
}

// sshHost is what may name a remote host: a Host alias of ~/.ssh/config or a
// host name. User names, ports and options belong in ~/.ssh/config, whose
// ProxyCommand and Match exec can pass the name to a shell.
var sshHost = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,252}$`)

// sshArgs is the ssh command line for a probe on host. The remote command is
// fixed: ssh hands it to the login shell there as text.
func sshArgs(host string) ([]string, error) {
	if !sshHost.MatchString(host) {
		return nil, fmt.Errorf("invalid ssh host %q: use a host name or an alias from ~/.ssh/config (letters, digits, '.', '_' and '-')", host)
	}
	return []string{
		"-T",
		"-o", "BatchMode=yes", // never prompt over the TUI
		"-o", "ConnectTimeout=5",
		"-o", "ServerAliveInterval=5",
		"-o", "ServerAliveCountMax=3",
		// An existing shared connection is used, but this ssh must not
		// become one: it is killed when it does not stop.
		"-o", "ControlMaster=no",
		"--", host, "mping", probeProcessCommand,
	}, nil
}

var errRemoteAsRoot = errors.New("remote probes (--from / probes:) cannot be used as root or with sudo: start mping as a regular user")

// remoteRealUID is the user mping was started by; a seam for tests.
var remoteRealUID = os.Getuid

// startSSH starts ssh to host as the user who started mping, whatever
// privileges mping itself has.
func startSSH(host string) (*remote.Process, error) {
	if remoteRealUID() == 0 {
		// Under sudo it is unclear whose ~/.ssh and agent to use.
		return nil, errRemoteAsRoot
	}
	args, err := sshArgs(host)
	if err != nil {
		return nil, err
	}
	cmd := exec.Command("ssh", args...)
	cmd.Env = webProcessEnv(os.Environ())
	// Wait must not hang on a ProxyCommand that has kept stderr open.
	cmd.WaitDelay = time.Second
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("start ssh: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("start ssh: %w", err)
	}
	stderr := &remote.TailBuffer{}
	cmd.Stderr = stderr
	// Not startUnprivileged: its no_new_privs would break a ProxyCommand
	// using sudo and ssh's own setuid ssh-keysign.
	if err := startChildAs(cmd, identity{uid: os.Getuid(), gid: os.Getgid(), keepGroups: true}); err != nil {
		return nil, fmt.Errorf("start ssh: %w", err)
	}
	return &remote.Process{
		Stdin: stdin, Stdout: stdout, Stderr: stderr.String,
		Wait: func() int {
			_ = cmd.Wait() // the exit code says it all
			return cmd.ProcessState.ExitCode()
		},
		// ssh leads a process group of its own (see childSysProcAttr);
		// its ProxyCommand must go with it.
		Kill: func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) },
	}, nil
}
