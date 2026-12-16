package main

import (
	"bytes"
	"fmt"
	"strings"
	"time"

	"github.com/nagayon-935/mping/internal/stats"
	"github.com/spf13/pflag"
)

// thresholdFlags holds the raw ms/pct values pflag fills in for the
// colour-coding / alert thresholds (warn = orange, crit = red). These are
// bound to local vars rather than cfg directly since cfg.thresholds is a
// stats.Thresholds: the raw values are converted to stats.Thresholds once,
// right after a successful parse (see parseArgs).
type thresholdFlags struct {
	rttWarnMs, rttCritMs, jitterWarnMs, jitterCritMs int
	lossWarnPct, lossCritPct                         float64
}

// registerFlags declares every mping flag on fs, binding values into cfg and
// th. This is the single source of truth for the CLI's flag surface: both
// parseArgs (real runs) and the completion generator (cmd/main/completion.go)
// call it so the two can never drift apart.
func registerFlags(fs *pflag.FlagSet, cfg *config, th *thresholdFlags) {
	fs.IntVarP(&cfg.intervalMs, "interval", "i", 1000, "ping interval in ms")
	fs.IntVarP(&cfg.timeoutMs, "timeout", "t", 1000, "ping timeout in ms")
	fs.StringVarP(&cfg.hostsFile, "file", "f", "", "hosts YAML file, or a NetBox IP addresses CSV export")
	fs.BoolVarP(&cfg.mtuEnabled, "discovery-mtu", "m", false, "discover path MTU (IPv4 DF probes; IPv6 OS PMTU with echo confirmation)")
	fs.BoolVarP(&cfg.trace, "traceroute", "T", false, "show each target's route, rediscovered every 10 minutes (not with -M)")
	fs.BoolVarP(&cfg.asnEnabled, "asn", "a", false, "lookup and display AS numbers for target and hop IPs")
	fs.BoolVarP(&cfg.ptrEnabled, "ptr", "r", false, "lookup and display PTR (reverse DNS) records for target and hop IPs")
	fs.StringVarP(&cfg.ifaceName, "interface", "I", "", "interface name to bind to (e.g. eth0)")
	fs.StringVarP(&cfg.sourceAddr, "source", "S", "", "source IP address to bind to")
	fs.IntVarP(&cfg.packetSize, "size", "s", defaultPacketSize, "packet size in bytes (payload)")
	fs.IntVarP(&cfg.count, "count", "c", 0, "stop after sending count packets")
	fs.DurationVar(&cfg.duration, "duration", 0, "stop after this much time has elapsed (e.g. 30s, 5m, 1h30m); 0 disables the limit")
	fs.BoolVarP(&cfg.ipv4Only, "ipv4", "4", false, "force IPv4 only")
	fs.BoolVarP(&cfg.ipv6Only, "ipv6", "6", false, "force IPv6 only")
	fs.StringSliceVarP(&cfg.portSpecs, "port", "p", nil, "port(s) to check, e.g. 443/tcp,53/udp or 443 (defaults to tcp)")
	fs.StringSliceVarP(&cfg.httpURLs, "http", "H", nil, "URL(s) to health-check, e.g. https://example.com/health (comma-separated or repeated)")
	fs.BoolVarP(&cfg.mtr, "mtr", "M", false, "show each target's route and probe every hop each second, MTR-style (not with -T)")
	fs.StringVarP(&cfg.dnsServer, "dns-server", "d", "", "custom DNS server IP to use for hostname resolution")
	fs.BoolVar(&cfg.resolveAll, "resolve-all", false, "resolve target hostname to all IP addresses and monitor them concurrently")
	fs.StringSliceVar(&cfg.from, "from", nil, "also measure from these hosts over ssh (names from ~/.ssh/config, comma-separated; mping must be installed there)")
	fs.BoolVar(&cfg.webEnabled, "web", false, "serve a browser dashboard on http://127.0.0.1:<web-port>/ (this machine only)")
	fs.IntVar(&cfg.webPort, "web-port", 8080, "port for --web (1-65535)")
	fs.BoolVar(&cfg.checkConfig, "check-config", false, "validate and print effective configuration without starting measurements or writing files")
	fs.IntVar(&cfg.healthFailures, "health-failures", 3, "consecutive failures before declaring a target down")
	fs.IntVar(&cfg.healthRecoveries, "health-recoveries", 2, "consecutive replies required to clear a down state")
	fs.DurationVar(&cfg.healthWindow, "health-window", time.Minute, "recent loss window (1s-1h)")
	fs.BoolVar(&cfg.httpFollowRedirects, "http-follow-redirects", true, "follow HTTP redirects (up to 10)")

	fs.IntVar(&th.rttWarnMs, "rtt-warn", 50, "RTT warn threshold in ms (orange)")
	fs.IntVar(&th.rttCritMs, "rtt-crit", 200, "RTT crit threshold in ms (red)")
	fs.IntVar(&th.jitterWarnMs, "jitter-warn", 10, "jitter warn threshold in ms (orange)")
	fs.IntVar(&th.jitterCritMs, "jitter-crit", 50, "jitter crit threshold in ms (red)")
	fs.Float64Var(&th.lossWarnPct, "loss-warn", 20, "loss warn threshold in percent (orange)")
	fs.Float64Var(&th.lossCritPct, "loss-crit", 80, "loss crit threshold in percent (red)")
}

// removedFlags maps deleted long flags to the reason shown when a script still
// passes one; pflag alone would only report "unknown flag".
var removedFlags = map[string]string{
	"dscp":         "DSCP marking is no longer supported",
	"http-status":  "HTTP checks always treat 200-399 as up",
	"http-header":  "custom HTTP request headers are no longer supported",
	"no-tui":       "mping always runs with the terminal UI",
	"output":       snapshotInstead,
	"json-output":  snapshotInstead,
	"event-output": snapshotInstead,
}

// defaultPacketSize is the ICMP payload size when -s is not given.
const defaultPacketSize = 56

// snapshotInstead points users of the removed continuous outputs to the
// on-demand snapshot.
const snapshotInstead = "save a statistics snapshot with the w key or the Web UI's Report button instead"

// removedShorthands maps the short forms of removed flags to their long names.
var removedShorthands = map[byte]string{'o': "output", 'j': "json-output"}

// removedFlagError returns an error naming the first removed flag in args,
// or nil. It only runs after pflag rejected args, so a removed flag's name
// given as another flag's value (-o --dscp) is never misreported.
func removedFlagError(args []string) error {
	for _, arg := range args {
		if arg == "--" {
			return nil
		}
		if len(arg) > 1 && arg[0] == '-' && arg[1] != '-' {
			if name, ok := removedShorthands[arg[1]]; ok {
				return fmt.Errorf("-%c/--%s was removed: %s", arg[1], name, removedFlags[name])
			}
			continue
		}
		name, ok := strings.CutPrefix(arg, "--")
		if !ok {
			continue
		}
		name, _, _ = strings.Cut(name, "=")
		if why, ok := removedFlags[name]; ok {
			return fmt.Errorf("--%s was removed: %s", name, why)
		}
	}
	return nil
}

func parseArgs(args []string) (config, []string, *pflag.FlagSet, string, error) {
	var cfg config
	var th thresholdFlags
	var usageBuf bytes.Buffer

	fs := pflag.NewFlagSet("mping", pflag.ContinueOnError)
	fs.SetOutput(&usageBuf)

	registerFlags(fs, &cfg, &th)

	fs.Usage = func() {
		fmt.Fprintln(&usageBuf, "Usage: mping [options] host1 host2 ...")
		fmt.Fprintln(&usageBuf, "       mping completion bash|zsh|fish")
		fmt.Fprintln(&usageBuf, "Options:")
		fs.PrintDefaults()
		fmt.Fprintln(&usageBuf, "Note: This program usually requires root privileges (sudo) for raw sockets.")
	}

	if err := fs.Parse(args); err != nil {
		if removed := removedFlagError(args); removed != nil {
			err = removed
		}
		return config{}, nil, nil, usageBuf.String(), err
	}

	cfg.thresholds = stats.Thresholds{
		RTTWarn:    time.Duration(th.rttWarnMs) * time.Millisecond,
		RTTCrit:    time.Duration(th.rttCritMs) * time.Millisecond,
		JitterWarn: time.Duration(th.jitterWarnMs) * time.Millisecond,
		JitterCrit: time.Duration(th.jitterCritMs) * time.Millisecond,
		LossWarn:   th.lossWarnPct,
		LossCrit:   th.lossCritPct,
	}

	hosts := fs.Args()
	if len(hosts) == 0 && cfg.hostsFile == "" {
		fs.Usage()
		return config{}, nil, nil, usageBuf.String(), fmt.Errorf("no hosts provided")
	}

	if cfg.ipv4Only && cfg.ipv6Only {
		return config{}, nil, nil, usageBuf.String(), fmt.Errorf("cannot use both -4 and -6")
	}

	var err error
	if cfg.from, err = parseProbeNames(cfg.from); err != nil {
		return config{}, nil, nil, usageBuf.String(), err
	}

	if cfg.duration < 0 {
		return config{}, nil, nil, usageBuf.String(), fmt.Errorf("--duration must be >= 0, got %s", cfg.duration)
	}

	if cfg.intervalMs < minIntervalMs || cfg.intervalMs > maxIntervalMs {
		return config{}, nil, nil, usageBuf.String(),
			fmt.Errorf("-i/--interval: must be %d–%d ms, got %d", minIntervalMs, maxIntervalMs, cfg.intervalMs)
	}

	if cfg.webPort < 1 || cfg.webPort > 65535 {
		return config{}, nil, nil, usageBuf.String(), fmt.Errorf("--web-port: must be 1–65535, got %d", cfg.webPort)
	}

	return cfg, hosts, fs, usageBuf.String(), nil
}
