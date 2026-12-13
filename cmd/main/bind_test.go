package main

import (
	"testing"
	"time"

	"github.com/nagayon-935/mping/internal/hostsfile"
	"github.com/nagayon-935/mping/internal/pinger"
	"github.com/nagayon-935/mping/internal/stats"
	"github.com/spf13/pflag"
)

// testBind is the -S/-I pair used throughout this file. 192.0.2.5 is TEST-NET-1
// (RFC 5737), so nothing here can accidentally reach a real host.
var testBind = pinger.BindConfig{Source: "192.0.2.5", Interface: "eth0"}

// TestCheckerBindConfig pins the rule that the port and HTTP checkers are
// handed exactly the (source, interface) pair makePingerFactory feeds the ICMP
// pinger via pinger.Options.Bind — the whole point of this wiring is that
// one mping invocation cannot use different egress paths for different
// checks. With neither flag given they must receive a zero BindConfig, which
// leaves their dialling untouched.
func TestCheckerBindConfig(t *testing.T) {
	tests := []struct {
		name   string
		cfg    config
		bindIP string
		want   pinger.BindConfig
	}{
		{"mirrors the pinger binding", config{ifaceName: "eth0"}, "192.0.2.5", pinger.BindConfig{Source: "192.0.2.5", Interface: "eth0"}},
		{"unset flags yield the zero value", config{}, "", pinger.BindConfig{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := checkerBindConfig(tt.cfg, tt.bindIP)

			if got != tt.want {
				t.Errorf("checkerBindConfig() = %+v, want %+v", got, tt.want)
			}
			if tt.want == (pinger.BindConfig{}) && !got.IsZero() {
				t.Errorf("checkerBindConfig() = %+v, want IsZero()", got)
			}
		})
	}
}

// TestResolverBindConfig covers expandTargets' -S/-I lookup helper: an
// explicit -S is carried straight through without any network I/O
// (determineSourceIPs returns cfg.sourceAddr as-is), unset flags keep
// --resolve-all's DNS lookups unbound, and an -I interface that cannot
// supply a source address is an error rather than an unbound lookup that
// would leave through the wrong interface.
func TestResolverBindConfig(t *testing.T) {
	tests := []struct {
		name    string
		cfg     config
		want    pinger.BindConfig
		wantErr bool
	}{
		{"explicit -S and -I are carried through", config{sourceAddr: "192.0.2.5", ifaceName: "eth0"}, pinger.BindConfig{Source: "192.0.2.5", Interface: "eth0"}, false},
		{"unset flags yield the zero value", config{}, pinger.BindConfig{}, false},
		{"explicit -I without a usable address is an error", config{ifaceName: "no-such-iface-xyz-mping-test"}, pinger.BindConfig{}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := resolverBindConfig(tt.cfg)
			if (err != nil) != tt.wantErr {
				t.Fatalf("resolverBindConfig() error = %v, wantErr %v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Errorf("resolverBindConfig() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestSetupHTTPChecker_NoURLs(t *testing.T) {
	sup := newSupervisor(supervisorConfig{interval: time.Second, timeout: time.Second})
	if hc := sup.setupHTTPChecker(nil); hc != nil {
		t.Error("expected nil HTTPChecker for empty URL list")
	}
}

// newBindTestSupervisor builds a supervisor that owns both a port checker and
// an HTTP checker, configured with testBind and intervals long enough that no
// periodic check fires during the test.
func newBindTestSupervisor() *supervisor {
	return newSupervisor(supervisorConfig{
		makePinger: fixedPinger(&fakePinger{}),
		targets:    []*stats.TargetStats{stats.NewTargetStats("example.com")},
		interval:   time.Hour,
		timeout:    100 * time.Millisecond,
		portSpecs:  []pinger.PortSpec{{Port: 443, Protocol: "tcp"}},
		httpURLs:   []string{"http://127.0.0.1:1"},
		bind:       testBind,
		logCh:      make(chan string, 8),
	})
}

// TestSupervisor_StartAllPassesBindConfigToCheckers verifies the supervisor
// forwards its configured binding when it first brings the checkers up
// (through setupPortChecker / setupHTTPChecker).
func TestSupervisor_StartAllPassesBindConfigToCheckers(t *testing.T) {
	sup := newBindTestSupervisor()
	if err := sup.handle(command{kind: cmdStart}); err != nil {
		t.Fatalf("cmdStart: %v", err)
	}
	defer sup.tearDownAll()

	if got := sup.portChecker.BindConfig(); got != testBind {
		t.Errorf("portChecker.BindConfig() = %+v, want %+v", got, testBind)
	}
	if got := sup.httpChecker.BindConfig(); got != testBind {
		t.Errorf("httpChecker.BindConfig() = %+v, want %+v", got, testBind)
	}
}

// TestSupervisor_RestartCheckersPassBindConfig covers the reset paths ('p' and
// 'h' in the TUI), which build brand-new checkers and would otherwise be able
// to drop the binding the initial start applied.
func TestSupervisor_RestartCheckersPassBindConfig(t *testing.T) {
	sup := newBindTestSupervisor()
	if err := sup.handle(command{kind: cmdStart}); err != nil {
		t.Fatalf("cmdStart: %v", err)
	}
	defer sup.tearDownAll()

	sup.restartPortChecker()
	if got := sup.portChecker.BindConfig(); got != testBind {
		t.Errorf("after restartPortChecker: BindConfig() = %+v, want %+v", got, testBind)
	}

	sup.restartHTTPChecker()
	if got := sup.httpChecker.BindConfig(); got != testBind {
		t.Errorf("after restartHTTPChecker: BindConfig() = %+v, want %+v", got, testBind)
	}
}

func TestValidateBindingUnmapsIPv4MappedSource(t *testing.T) {
	tests := []struct {
		name    string
		cfg     config
		wantErr bool
	}{
		{"-6 with mapped IPv4 source", config{ipv6Only: true, sourceAddr: "::ffff:192.0.2.1"}, true},
		{"-4 with mapped IPv4 source", config{ipv4Only: true, sourceAddr: "::ffff:192.0.2.1"}, false},
		{"-4 with zoned mapped IPv4 source", config{ipv4Only: true, sourceAddr: "::ffff:192.0.2.1%en0"}, true},
		{"-6 with native IPv6 source", config{ipv6Only: true, sourceAddr: "2001:db8::1"}, false},
		{"-4 with native IPv6 source", config{ipv4Only: true, sourceAddr: "2001:db8::1"}, true},
		{"-6 with IPv4 source", config{ipv6Only: true, sourceAddr: "192.0.2.1"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := validateBinding(tt.cfg); (err != nil) != tt.wantErr {
				t.Fatalf("validateBinding error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestSourceAddrNormalizesIPv4MappedAtInput(t *testing.T) {
	fs := pflag.NewFlagSet("test", pflag.ContinueOnError)
	cfg := config{
		intervalMs:       1000,
		timeoutMs:        1000,
		packetSize:       56,
		webPort:          8080,
		healthFailures:   3,
		healthRecoveries: 2,
		healthWindow:     10 * time.Second,
		thresholds:       stats.DefaultThresholds(),
		ipv4Only:         true,
		sourceAddr:       "::ffff:192.0.2.1",
	}
	_, _, merged, err := mergeHostsDocument(cfg, fs, hostsfile.Document{}, []string{"192.0.2.2"})
	if err != nil {
		t.Fatalf("mergeHostsDocument: %v", err)
	}
	if merged.sourceAddr != "192.0.2.1" {
		t.Fatalf("merged.sourceAddr = %q, want 192.0.2.1", merged.sourceAddr)
	}
	bind, v4, v6, err := determineSourceIPs(config{sourceAddr: "::ffff:192.0.2.1"}, nil)
	if err != nil {
		t.Fatalf("determineSourceIPs: %v", err)
	}
	if bind != "192.0.2.1" || v4 != "192.0.2.1" || v6 != "" {
		t.Fatalf("determineSourceIPs = (%q, %q, %q), want (192.0.2.1, 192.0.2.1, \"\")", bind, v4, v6)
	}
}
