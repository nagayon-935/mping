package main

import (
	"fmt"
	"slices"
	"strings"

	"github.com/nagayon-935/mping/internal/hostsfile"
	"github.com/nagayon-935/mping/internal/remote"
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
