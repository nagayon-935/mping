package pinger

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/nagayon-935/mping/internal/stats"
)

// PortSpec represents a single port/protocol combination to check.
type PortSpec struct {
	Port     int
	Protocol string // "tcp" or "udp"
}

// ParsePortSpec parses a port specification string.
// Accepted formats: "443", "443/tcp", "53/udp" (defaults to tcp).
func ParsePortSpec(s string) (PortSpec, error) {
	s = strings.TrimSpace(s)
	parts := strings.SplitN(s, "/", 2)
	port, err := strconv.Atoi(strings.TrimSpace(parts[0]))
	if err != nil || port < 1 || port > 65535 {
		return PortSpec{}, fmt.Errorf("invalid port: %q", parts[0])
	}
	proto := "tcp"
	if len(parts) == 2 {
		proto = strings.ToLower(strings.TrimSpace(parts[1]))
		if proto != "tcp" && proto != "udp" {
			return PortSpec{}, fmt.Errorf("invalid protocol %q: must be tcp or udp", parts[1])
		}
	}
	return PortSpec{Port: port, Protocol: proto}, nil
}

// PortChecker runs TCP/UDP port checks for a set of targets.
type PortChecker struct {
	targets []*stats.TargetStats
	specs   []PortSpec
	// results[i][j] is the PortCheckResult for targets[i] × specs[j].
	// Kept here because a target's own results are private to stats: the
	// loops need the live *PortCheckResult, not a view.
	results  [][]*stats.PortCheckResult
	interval time.Duration
	timeout  time.Duration
	bind     BindConfig
	// Per-protocol dialers built once from bind: net.Dialer.LocalAddr must be
	// a *net.TCPAddr for tcp and a *net.UDPAddr for udp, so the two cannot
	// share one dialer.
	tcpDialer  *net.Dialer
	udpDialer  *net.Dialer
	ctx        context.Context
	cancel     context.CancelFunc
	targetMu   sync.Mutex
	targetRuns map[*stats.TargetStats]*portTargetRun
	wg         sync.WaitGroup
}

// NewPortChecker creates a PortChecker and initialises PortResults on each
// target. bind carries the -S source address and -I interface name so port
// checks leave the host by the same path as the ICMP probes; a zero BindConfig
// leaves dialling to the OS defaults.
func NewPortChecker(targets []*stats.TargetStats, specs []PortSpec, interval, timeout time.Duration, bind BindConfig) *PortChecker {
	return newPortChecker(targets, specs, interval, timeout, bind, false)
}

// NewPortCheckerReusingResults is NewPortChecker for a restart: a target's
// existing result for the same port and protocol is kept, so cumulative
// statistics survive Stop and Start. Specs without a match start fresh.
func NewPortCheckerReusingResults(targets []*stats.TargetStats, specs []PortSpec, interval, timeout time.Duration, bind BindConfig) *PortChecker {
	return newPortChecker(targets, specs, interval, timeout, bind, true)
}

func newPortChecker(targets []*stats.TargetStats, specs []PortSpec, interval, timeout time.Duration, bind BindConfig, reuse bool) *PortChecker {
	results := make([][]*stats.PortCheckResult, len(targets))
	for i, t := range targets {
		if reuse {
			results[i] = reusePortResults(t.PortResults(), specs)
		} else {
			results[i] = newPortResults(specs)
		}
		t.SetPortResults(results[i])
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &PortChecker{
		targets:    targets,
		specs:      specs,
		results:    results,
		targetRuns: make(map[*stats.TargetStats]*portTargetRun),
		interval:   interval,
		timeout:    timeout,
		bind:       bind,
		tcpDialer:  NewBoundDialer("tcp", timeout, bind),
		udpDialer:  NewBoundDialer("udp", timeout, bind),
		ctx:        ctx,
		cancel:     cancel,
	}
}

// BindConfig returns the source/interface binding the checks are dialling
// with.
func (pc *PortChecker) BindConfig() BindConfig { return pc.bind }

// Start launches one goroutine per (target, spec) pair.
func (pc *PortChecker) Start() {
	for i, t := range pc.targets {
		pc.launchTarget(t, pc.results[i])
	}
}

// Stop signals all goroutines to exit. Safe to call multiple times.
func (pc *PortChecker) Stop() {
	pc.cancel()
}

// Wait blocks until all check goroutines have exited. Call Stop first.
func (pc *PortChecker) Wait() {
	pc.wg.Wait()
}

// maxDNSWait bounds how long the first port check waits for the pinger to
// resolve the target IP. Without this the initial check is silently skipped
// when IP is still empty, leaving the status stuck at "Checking...".
const maxDNSWait = 5 * time.Second

// waitForTargetIP waits up to maxDNSWait for the pinger to resolve t's IP so
// the initial port check reports a real Open/Closed/Filtered result rather than
// skipping the first tick. Returns false if ctx is cancelled while waiting.
func waitForTargetIP(ctx context.Context, t *stats.TargetStats) bool {
	if t.CurrentIP() != "" {
		return true
	}
	waitTicker := time.NewTicker(100 * time.Millisecond)
	defer waitTicker.Stop()
	deadline := time.Now().Add(maxDNSWait)
	for t.CurrentIP() == "" && time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return false
		case <-waitTicker.C:
		}
	}
	return ctx.Err() == nil
}

func (pc *PortChecker) loop(ctx context.Context, t *stats.TargetStats, spec PortSpec, result *stats.PortCheckResult) {
	runPeriodic(ctx, pc.interval, func() { pc.check(ctx, t, spec, result) })
}

func (pc *PortChecker) check(ctx context.Context, t *stats.TargetStats, spec PortSpec, result *stats.PortCheckResult) {
	if ctx.Err() != nil {
		return
	}
	ip := t.CurrentIP()
	if ip == "" {
		return
	}
	addr := net.JoinHostPort(ip, strconv.Itoa(spec.Port))

	var status string
	var rtt time.Duration
	switch spec.Protocol {
	case "tcp":
		status, rtt = checkTCP(ctx, pc.tcpDialer, addr)
	case "udp":
		status, rtt = checkUDP(ctx, pc.udpDialer, addr, udpProbePayload(spec.Port), pc.timeout)
	}
	if ctx.Err() != nil {
		return // shutdown is not a failed health check
	}
	previous := result.CurrentStatus()
	result.SetResult(status, rtt)
	if previous != status {
		t.RecordEvent("port", fmt.Sprintf("%d/%s: %s → %s", spec.Port, spec.Protocol, previous, status))
	}
}

func checkTCP(ctx context.Context, dialer *net.Dialer, addr string) (string, time.Duration) {
	start := time.Now()
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	rtt := time.Since(start)
	if err != nil {
		return classifyTCPError(err), rtt
	}
	conn.Close()
	return "Open", replyRTT(rtt)
}

// classifyTCPError maps a failed TCP connect to a port status. Only a refusal
// (RST) proves the port is closed and only silence proves it filtered; any
// other failure (no route, unusable source address, ...) is local and says
// nothing about the remote port, so it is reported as Error.
func classifyTCPError(err error) string {
	switch {
	case errors.Is(err, syscall.ECONNREFUSED), errors.Is(err, syscall.ECONNRESET):
		return "Closed"
	case isTimeout(err), errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return "Filtered"
	default:
		return "Error"
	}
}

// checkUDP sends payload (see udpProbePayload) to addr and classifies the
// outcome: any reply is Open, an ICMP port unreachable is Closed, and silence
// until timeout is Open|Filtered.
func checkUDP(ctx context.Context, dialer *net.Dialer, addr string, payload []byte, timeout time.Duration) (string, time.Duration) {
	conn, err := dialer.DialContext(ctx, "udp", addr)
	if err != nil {
		return "Error", 0
	}
	defer conn.Close()

	defer closeOnCancel(ctx, func() { _ = conn.Close() })()

	start := time.Now()
	if err := conn.SetDeadline(time.Now().Add(timeout)); err != nil {
		return "Error", 0
	}
	if _, err := conn.Write(payload); err != nil {
		return "Error", 0
	}

	// One byte is enough: only the arrival of a reply matters.
	_, err = conn.Read(make([]byte, 1))
	rtt := time.Since(start)
	if err != nil {
		return classifyUDPReadError(err), rtt
	}
	return "Open", replyRTT(rtt)
}

// classifyUDPReadError maps a failed read on the connected UDP socket to a
// port status. Only an ICMP port unreachable (ECONNREFUSED) proves the port
// closed; silence, or the socket closed by a cancelled check, leaves it
// open or filtered. Any other ICMP error (host, network or administratively
// unreachable) says nothing about the port and is reported as Error.
func classifyUDPReadError(err error) string {
	switch {
	case errors.Is(err, syscall.ECONNREFUSED):
		return "Closed"
	case isTimeout(err), errors.Is(err, net.ErrClosed):
		return "Open|Filtered"
	default:
		return "Error"
	}
}

func isTimeout(err error) bool {
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

type portTargetRun struct {
	cancel context.CancelFunc
	done   chan struct{}
}

func (pc *PortChecker) launchTarget(t *stats.TargetStats, results []*stats.PortCheckResult) {
	pc.targetMu.Lock()
	if _, exists := pc.targetRuns[t]; exists {
		pc.targetMu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(pc.ctx)
	run := &portTargetRun{cancel: cancel, done: make(chan struct{})}
	pc.targetRuns[t] = run
	pc.targetMu.Unlock()
	pc.wg.Go(func() {
		defer close(run.done)
		if !waitForTargetIP(ctx, t) {
			return
		}
		var wg sync.WaitGroup
		for j, spec := range pc.specs {
			result := results[j]
			wg.Go(func() {
				pc.loop(ctx, t, spec, result)
			})
		}
		wg.Wait()
	})
}

// AddTarget initializes t's port results and launches its checks.
func (pc *PortChecker) AddTarget(t *stats.TargetStats) {
	results := newPortResults(pc.specs)
	t.SetPortResults(results)
	pc.launchTarget(t, results)
}

// RemoveTarget cancels and joins all port checks for t.
func (pc *PortChecker) RemoveTarget(t *stats.TargetStats) {
	pc.targetMu.Lock()
	r := pc.targetRuns[t]
	delete(pc.targetRuns, t)
	pc.targetMu.Unlock()
	if r != nil {
		r.cancel()
		<-r.done
	}
}

// reusePortResults pairs each spec with an unused existing result of the same
// port and protocol, creating a fresh one when none matches.
func reusePortResults(existing []*stats.PortCheckResult, specs []PortSpec) []*stats.PortCheckResult {
	used := make([]bool, len(existing))
	results := make([]*stats.PortCheckResult, len(specs))
	for i, spec := range specs {
		for j, r := range existing {
			if !used[j] && r.Matches(spec.Port, spec.Protocol) {
				used[j] = true
				results[i] = r
				break
			}
		}
		if results[i] == nil {
			results[i] = stats.NewPortCheckResult(spec.Port, spec.Protocol)
		}
	}
	return results
}

// newPortResults keeps initial and dynamically added targets identical.
func newPortResults(specs []PortSpec) []*stats.PortCheckResult {
	results := make([]*stats.PortCheckResult, len(specs))
	for i, spec := range specs {
		results[i] = stats.NewPortCheckResult(spec.Port, spec.Protocol)
	}
	return results
}
