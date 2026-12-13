package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"sync"
	"time"

	"github.com/nagayon-935/mping/internal/pinger"
	"github.com/nagayon-935/mping/internal/stats"
	"github.com/rivo/tview"
)

// makePingerFactory returns a closure that creates a configured pinger instance
// with the given payload size. The returned factory is called each time a new
// pinger is needed (initial start and after restart).
func makePingerFactory(targets []*stats.TargetStats, opts pinger.Options, cfg config, bind pinger.BindConfig) func(size int) pingerController {
	return func(size int) pingerController {
		o := opts
		o.Bind = bind
		o.Size = size
		o.Count = cfg.count
		o.ResolveInterval = dnsResolveInterval
		return newPinger(targets, o)
	}
}

const (
	pmtuWorkers      = 8
	pmtuProbeTimeout = 8 * time.Second
	ipv6MinMTU       = 1280
)

type deferredPMTU func(context.Context, func(string))

// runPMTUWorkers bounds both resolver and probe concurrency and joins all work.
func runPMTUWorkers(ctx context.Context, count int, work func(int)) {
	var next int
	var mu sync.Mutex
	var wg sync.WaitGroup
	for range min(count, pmtuWorkers) {
		wg.Go(func() {
			for {
				mu.Lock()
				if next >= count || ctx.Err() != nil {
					mu.Unlock()
					return
				}
				i := next
				next++
				mu.Unlock()
				work(i)
			}
		})
	}
	wg.Wait()
}

func pmtuLog(line string) string {
	return logLine("", tview.Escape(line))
}

// setupPMTU resolves targets and discovers IPv4 paths before choosing Size.
// IPv6 paths are returned as background work to start after regular ping.
// ctx (the --duration context, or Background) bounds the initial probes.
func setupPMTU(ctx context.Context, makePinger func(size int) pingerController, cfg config, ifaceMTU int, targets []*stats.TargetStats, errOut io.Writer) (packetSize int, preLogs []string, deferred deferredPMTU) {
	packetSize = cfg.packetSize
	if !cfg.mtuEnabled {
		return
	}
	probe := makePinger(cfg.packetSize)
	defer probe.Close()
	defer probe.Stop()
	startPayload := pmtuMaxPayload
	if ifaceMTU > pmtuHeaderBytes {
		startPayload = ifaceMTU - pmtuHeaderBytes
	}
	results := probeInitialPMTU(ctx, probe, targets, startPayload, cfg.packetSize)
	if ctx.Err() != nil {
		return
	}
	allIPv4, minPayload := true, 0
	var ipv6Targets []int
	for i, t := range targets {
		r := results[i]
		preLogs = append(preLogs, r.logs...)
		if r.addr != nil && r.addr.IP.To4() == nil && r.err == nil {
			allIPv4 = false
			ipv6Targets = append(ipv6Targets, i)
			continue
		}
		if r.err != nil {
			fmt.Fprintf(errOut, "PMTU discovery failed for %s: %v\n", t.Host(), r.err)
			continue
		}
		t.SetPathMTU(r.info)
		if minPayload == 0 || r.info.Payload < minPayload {
			minPayload = r.info.Payload
		}
	}
	if allIPv4 && minPayload > 0 {
		packetSize = minPayload
	}
	if len(ipv6Targets) == 0 {
		return
	}
	deferred = deferredIPv6PMTU(makePinger, targets, results, ipv6Targets, startPayload, cfg.packetSize)
	return
}

type pmtuOutcome struct {
	addr *net.IPAddr
	info pinger.PathMTUResult
	err  error
	logs []string
}

// probeInitialPMTU resolves every target and probes IPv4 paths concurrently.
// Results retain target order so the caller emits diagnostics in that order.
func probeInitialPMTU(ctx context.Context, probe pingerController, targets []*stats.TargetStats, startPayload, packetSize int) []pmtuOutcome {
	results := make([]pmtuOutcome, len(targets))
	runPMTUWorkers(ctx, len(targets), func(i int) {
		ctx, cancel := context.WithTimeout(ctx, pmtuProbeTimeout)
		defer cancel()
		r := &results[i]
		r.addr, r.err = probe.ResolveTarget(ctx, targets[i].ResolveAddress())
		if r.err != nil {
			return
		}
		if r.addr == nil || r.addr.IP == nil {
			r.err = fmt.Errorf("resolver returned no IP address")
			return
		}
		if r.addr.IP.To4() == nil {
			return
		}
		r.info, r.err = probe.DiscoverPathMTU(ctx, r.addr.String(), startPayload, packetSize, func(line string) {
			r.logs = append(r.logs, pmtuLog(line))
		})
	})
	return results
}

// deferredIPv6PMTU returns background discovery to run after regular ping starts.
// Its independent probe is stopped and closed before the work returns.
func deferredIPv6PMTU(makePinger func(int) pingerController, targets []*stats.TargetStats, results []pmtuOutcome, ipv6Targets []int, startPayload, packetSize int) deferredPMTU {
	return func(ctx context.Context, logf func(string)) {
		if ctx.Err() != nil {
			return
		}
		backgroundProbe := makePinger(packetSize)
		defer backgroundProbe.Close()
		defer backgroundProbe.Stop()
		var logMu sync.Mutex
		log := func(line string) {
			logMu.Lock()
			defer logMu.Unlock()
			if logf != nil {
				logf(pmtuLog(line))
			}
		}
		runPMTUWorkers(ctx, len(ipv6Targets), func(j int) {
			i := ipv6Targets[j]
			probeCtx, cancel := context.WithTimeout(ctx, pmtuProbeTimeout)
			defer cancel()
			info, err := backgroundProbe.DiscoverPathMTU(probeCtx, results[i].addr.String(), startPayload, packetSize, log)
			if ctx.Err() != nil {
				return
			}
			if err != nil {
				log(fmt.Sprintf("PMTU discovery failed for %s: %v", targets[i].Host(), err))
				if info.Source != "os" || info.MTU < ipv6MinMTU {
					return
				}
				info.Status = "estimated"
			}
			targets[i].SetPathMTUForIP(results[i].addr.String(), info)
		})
	}
}

// setupPortChecker starts a PortChecker for the parsed specs, or returns nil
// when there are none. bind is the source/interface pair used by ICMP probes,
// so port checks use the same egress path.
func setupPortChecker(targets []*stats.TargetStats, portSpecs []pinger.PortSpec, interval, timeout time.Duration, bind pinger.BindConfig, reuse bool) *pinger.PortChecker {
	if len(portSpecs) == 0 {
		return nil
	}
	newChecker := pinger.NewPortChecker
	if reuse {
		newChecker = pinger.NewPortCheckerReusingResults
	}
	pc := newChecker(targets, portSpecs, interval, timeout, bind)
	pc.Start()
	return pc
}
