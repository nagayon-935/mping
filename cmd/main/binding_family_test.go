package main

import (
	"testing"
	"time"

	"github.com/nagayon-935/mping/internal/hostsfile"
	"github.com/nagayon-935/mping/internal/stats"
	"github.com/spf13/pflag"
)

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
