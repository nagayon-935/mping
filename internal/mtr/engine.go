// Package mtr discovers the route to each target and, unless configured for
// the path only, monitors per-hop loss and latency MTR-style.
package mtr

import (
	"context"
	"errors"
	"net"
	"slices"
	"sync"
	"time"

	"github.com/nagayon-935/mping/internal/pinger"
	"github.com/nagayon-935/mping/internal/stats"
)

const (
	defaultMaxHops         = 30
	unresponsiveMaxHops    = 20
	defaultProbeInterval   = 1 * time.Second
	defaultHopTimeout      = 1 * time.Second
	defaultRediscoverEvery = 10 * time.Minute
	// defaultMaxConcurrentProbes bounds the number of ProbeHop calls in
	// flight at once across the whole Engine (all targets combined). Without
	// this, discover()'s per-TTL fan-out (up to MaxHops goroutines) times a
	// large host count can burst to thousands of simultaneous goroutines and
	// heavy contention on the shared pinger's trace-channel registry.
	defaultMaxConcurrentProbes = 50
)

// HopSocket is the interface satisfied by *pinger.HopSocket.
// Abstracted here so the engine can be tested without real sockets.
type HopSocket interface {
	Close()
}

// HopProber provides the primitives the engine needs to send TTL-limited
// probes, receive replies, and resolve hop annotations.
type HopProber interface {
	OpenHopSocket(ctx context.Context, dest string) (HopSocket, error)
	ProbeHop(ctx context.Context, sock HopSocket, dest string, ttl, traceID int, timeout time.Duration) (pinger.HopReply, error)
	// NextTraceID reserves an ID for one probe; ProbeHop takes ownership and
	// releases it on return. A negative ID signals exhaustion.
	NextTraceID() int
	// ASNInfoFor and PTRFor give up when ctx is cancelled (target stopped).
	ASNInfoFor(ctx context.Context, ip string) pinger.ASNInfo
	// PTRFor returns ip's reverse DNS name, or "" when unknown or disabled.
	PTRFor(ctx context.Context, ip string) string
}

// Config holds tunable parameters for the MTR engine.
type Config struct {
	// PathOnly limits the engine to discovering the route, at start and every
	// RediscoverEvery, without probing each hop every ProbeInterval.
	PathOnly bool
	// DisableASN and DisablePTR skip hop ASN or reverse-DNS lookups when the
	// corresponding feature (-a / -r) is disabled, avoiding background retry
	// loops for annotations the prober will never populate.
	DisableASN bool
	DisablePTR bool
	// MaxHops defaults to 30, or 20 when the destination does not answer Echo.
	// An explicit limit applies regardless of destination reachability.
	MaxHops         int
	ProbeInterval   time.Duration
	HopTimeout      time.Duration
	RediscoverEvery time.Duration
	// MaxConcurrentProbes bounds the number of ProbeHop calls in flight at
	// once across the entire Engine (all targets combined, not per target —
	// a per-target limit would still allow NumTargets × MaxHops goroutines
	// at once). Defaults to defaultMaxConcurrentProbes when <= 0.
	MaxConcurrentProbes int
	// OnFlap is called in the target's monitor goroutine when a route change is detected.
	// host is the target's display name (TargetStats.DisplayName); desc
	// summarises what changed.
	OnFlap func(host, desc string)
	// AnnotationRetry is how long an incomplete ASN/PTR result is kept before
	// it is looked up again. Defaults to defaultAnnotationRetry when <= 0.
	AnnotationRetry time.Duration

	limitUnresponsive bool
}

func (c *Config) withDefaults() Config {
	out := *c
	if out.MaxHops <= 0 {
		out.MaxHops = defaultMaxHops
		out.limitUnresponsive = true
	}
	if out.ProbeInterval <= 0 {
		out.ProbeInterval = defaultProbeInterval
	}
	if out.HopTimeout <= 0 {
		out.HopTimeout = defaultHopTimeout
	}
	if out.RediscoverEvery <= 0 {
		out.RediscoverEvery = defaultRediscoverEvery
	}
	if out.MaxConcurrentProbes <= 0 {
		out.MaxConcurrentProbes = defaultMaxConcurrentProbes
	}
	if out.AnnotationRetry <= 0 {
		out.AnnotationRetry = defaultAnnotationRetry
	}
	return out
}

// Engine manages one MTR goroutine per target.
type Engine struct {
	prober  HopProber
	targets []*stats.TargetStats
	cfg     Config
	// sem bounds total concurrent ProbeHop calls across all targets; see
	// Config.MaxConcurrentProbes.
	sem chan struct{}

	mu         sync.Mutex
	started    bool
	targetRuns map[*stats.TargetStats]*targetRun
	ctx        context.Context
	cancel     context.CancelFunc
	wg         sync.WaitGroup
}

// NewEngine creates an Engine. Call Start to begin probing.
func NewEngine(prober HopProber, targets []*stats.TargetStats, cfg Config) *Engine {
	resolved := cfg.withDefaults()
	ctx, cancel := context.WithCancel(context.Background())
	return &Engine{
		prober:     prober,
		targets:    slices.Clone(targets),
		cfg:        resolved,
		sem:        make(chan struct{}, resolved.MaxConcurrentProbes),
		targetRuns: make(map[*stats.TargetStats]*targetRun, len(targets)),
		ctx:        ctx,
		cancel:     cancel,
	}
}

// Start launches one goroutine per target. Calling Start more than once is a no-op.
func (e *Engine) Start() {
	e.mu.Lock()
	if e.started {
		e.mu.Unlock()
		return
	}
	e.started = true
	initial := slices.Clone(e.targets)
	e.mu.Unlock()
	for _, t := range initial {
		e.AddTarget(t)
	}
}

// Stop signals all goroutines to exit and waits for them to finish.
func (e *Engine) Stop() {
	e.mu.Lock()
	cancel := e.cancel
	e.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	e.wg.Wait()
}

// runTarget is the per-target goroutine: discover the route, rediscover it
// every RediscoverEvery and, unless PathOnly, probe every hop each
// ProbeInterval. A failed socket open is recorded on the target's MTRStats
// and retried at the next rediscovery. Explicit unreachable replies pause
// per-hop monitoring until discovery succeeds again.
func runTarget(ctx context.Context, prober HopProber, ts *stats.TargetStats, cfg Config, sem chan struct{}) {
	mtr := ts.MTR()
	ann := newHopAnnotator(ctx, prober, mtr, cfg.AnnotationRetry, !cfg.DisableASN, !cfg.DisablePTR)
	defer ann.close()
	var sock HopSocket
	var dest string
	defer func() {
		if sock != nil {
			sock.Close()
		}
	}()
	hopCount := 0
	var length lengthCheck
	waitingForRoute := false

	// sendFailed marks an error shown because no probe could be sent; the
	// next round that sends clears it.
	var sendFailed bool
	// routeDest is the destination the displayed route belongs to. It is
	// tracked apart from sock/dest so a failed socket open for a new
	// destination cannot leave the previous destination's route behind.
	routeDest := ts.EffectiveAddress()
	// haveRoute records that a discovery actually sent probes for routeDest.
	// Until then there is no baseline to flap against, however many probe
	// slots exist.
	haveRoute := false
	// adoptResolved keeps the route when a target opened by name gets the
	// very address its socket resolved: that is the same destination, not a
	// move (the pinger's first lookup usually finishes after the route
	// engine has started).
	adoptResolved := func() {
		current := ts.EffectiveAddress()
		if current == routeDest || sock == nil || net.ParseIP(routeDest) != nil {
			return
		}
		if a, ok := sock.(interface{ Addr() string }); ok && a.Addr() == current {
			routeDest, dest = current, current
		}
	}
	checkFlap := func(prevIPs []string) {
		if changed, desc := mtr.CheckFlap(prevIPs, time.Now()); changed && cfg.OnFlap != nil {
			cfg.OnFlap(ts.DisplayName(), desc)
		}
	}
	rediscover := func() {
		adoptResolved()
		current := ts.EffectiveAddress()
		if current != routeDest {
			// Nothing learned about the old destination applies to the new
			// one, and its route is not a flap of the old one.
			if sock != nil {
				sock.Close()
				sock, dest = nil, ""
			}
			mtr.TruncateLen(0)
			hopCount, haveRoute, sendFailed = 0, false, false
			routeDest = current
		}
		if sock == nil {
			next, err := prober.OpenHopSocket(ctx, current)
			if err != nil {
				waitingForRoute = true
				if ctx.Err() == nil {
					mtr.SetError(err.Error())
				}
				return
			}
			sock, dest = next, current
		}
		prevIPs := mtr.RouteSnapshot()
		newHopCount, err := discover(ctx, prober, sock, mtr, dest, cfg, sem, ann)
		if ctx.Err() != nil {
			return
		}
		var sendErr *routeSendError
		if err != nil && !errors.As(err, &sendErr) {
			waitingForRoute = true
			mtr.SetError(err.Error())
			return
		}
		waitingForRoute = false
		// A round where nothing could be sent keeps its slots for later
		// probes but must not look like a clean, silent route, and it has
		// no new path to compare for flaps.
		first := !haveRoute
		hopCount, length = newHopCount, lengthCheck{}
		if sendErr != nil {
			sendFailed = true
			mtr.SetError(err.Error())
			return
		}
		sendFailed = false
		haveRoute = true
		mtr.SetError("")
		if !first {
			checkFlap(prevIPs)
		}
	}
	rediscover()

	rediscoverTicker := time.NewTicker(cfg.RediscoverEvery)
	defer rediscoverTicker.Stop()
	// PathOnly sends nothing at this tick, but still follows a DNS change
	// (or retries a socket that failed to open) here.
	probeTicker := time.NewTicker(cfg.ProbeInterval)
	defer probeTicker.Stop()
	probeC := probeTicker.C

	for {
		select {
		case <-ctx.Done():
			return
		case <-rediscoverTicker.C:
			rediscover()
		case <-probeC:
			// Follow a DNS change (or retry a socket that failed to
			// open) at the probe tick, not at the next rediscovery.
			adoptResolved()
			if sock == nil || ts.EffectiveAddress() != dest {
				rediscover()
				continue
			}
			if !cfg.PathOnly && hopCount > 0 && !waitingForRoute {
				replies, err := probe(ctx, prober, sock, mtr, dest, hopCount, cfg, sem, ann)
				var sendErr *routeSendError
				switch {
				case ctx.Err() != nil:
				case errors.As(err, &sendErr):
					// Nothing could be sent this round: show it, but keep
					// probing so the route resumes as soon as sends work.
					sendFailed = true
					mtr.SetError(err.Error())
				case err != nil:
					waitingForRoute = true
					mtr.SetError(err.Error())
				default:
					if sendFailed {
						sendFailed = false
						mtr.SetError("")
					}
					ttl := destTTL(replies)
					if n := length.observe(ttl, hopCount); n > 0 {
						prevIPs := mtr.RouteSnapshot()
						hopCount = n
						mtr.TruncateLen(n)
						ip := replies[ttl-1].SrcIP
						mtr.SetIP(n, ip, ann.cached(ip))
						// Discovery may have missed the destination.
						// Losing a known router confirms a route change.
						if haveRoute && n <= len(prevIPs) && slices.ContainsFunc(prevIPs[n-1:], func(oldIP string) bool {
							return oldIP != "" && oldIP != ip
						}) {
							checkFlap(prevIPs)
						}
					}
				}
			}
		}
	}
}

// Each target has its own lifetime, while all share the engine's probe limit.
type targetRun struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// AddTarget registers t for monitoring unless it is already active. If called
// before Start, t is queued and launched when Start runs.
func (e *Engine) AddTarget(t *stats.TargetStats) {
	if t == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.started {
		if !slices.Contains(e.targets, t) {
			e.targets = append(e.targets, t)
		}
		return
	}
	if _, exists := e.targetRuns[t]; exists || e.ctx.Err() != nil {
		return
	}
	ctx, cancel := context.WithCancel(e.ctx)
	r := &targetRun{cancel: cancel, done: make(chan struct{})}
	e.targetRuns[t] = r
	e.wg.Go(func() { defer close(r.done); runTarget(ctx, e.prober, t, e.cfg, e.sem) })
}

// RemoveTarget cancels and joins t's monitor; an unregistered target is a no-op,
// including when called before Start.
func (e *Engine) RemoveTarget(t *stats.TargetStats) {
	e.mu.Lock()
	if !e.started {
		e.targets = slices.DeleteFunc(e.targets, func(cand *stats.TargetStats) bool { return cand == t })
		e.mu.Unlock()
		return
	}
	r := e.targetRuns[t]
	delete(e.targetRuns, t)
	e.mu.Unlock()
	if r != nil {
		r.cancel()
		<-r.done
	}
}
