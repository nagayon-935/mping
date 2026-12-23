package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nagayon-935/mping/internal/hostsfile"
	"github.com/nagayon-935/mping/internal/remote"
)

func TestStartupAndReloadValidateEffectiveConfig(t *testing.T) {
	cases := []struct {
		name, yaml string
		args       []string
		valid      bool
	}{
		{name: "zero interval", yaml: "interval: 0"},
		{name: "negative interval", yaml: "interval: -1"},
		{name: "large interval", yaml: "interval: 60001"},
		{name: "zero timeout", yaml: "timeout: 0"},
		{name: "negative size", yaml: "size: -1"},
		{name: "large size", yaml: "size: 9873"},
		{name: "negative count", yaml: "count: -1"},
		{name: "invalid group", yaml: "groups: [{name: empty, hosts: []}]"},
		{name: "invalid thresholds", yaml: "thresholds: {rtt-warn: 300}"},
		{name: "zero web port", yaml: "web-port: 0"},
		{name: "large web port", yaml: "web-port: 65536"},
		{name: "web enabled from YAML", yaml: "web: true\nweb-port: 18080", valid: true},
		{name: "CLI interval wins", yaml: "interval: 0", args: []string{"-i", "200"}, valid: true},
		{name: "CLI web port wins", yaml: "web-port: 0", args: []string{"--web-port", "18080"}, valid: true},
		{name: "CLI thresholds win", yaml: "thresholds: {rtt-warn: 300}", args: []string{"--rtt-crit", "500"}, valid: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "hosts.yaml")
			if err := os.WriteFile(path, []byte("hosts: [127.0.0.1]\n"+tc.yaml+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
			args := append([]string{"-4", "-f", path}, tc.args...)
			var out, errs bytes.Buffer
			_, _, ok := parseAndLoadHosts(args, &out, &errs)
			if ok != tc.valid {
				t.Fatalf("startup accepted=%v want=%v: %s", ok, tc.valid, errs.String())
			}
			cfg, hosts, fs, _, err := parseArgs(args)
			if err != nil {
				t.Fatal(err)
			}
			rc := newReloadCoordinator(fs, cfg, hosts)
			sig := newReloadSignal()
			logs := make(chan string, 1)
			rc.requestFileReload(sig, path, logs)
			select {
			case <-sig.ch:
				if !tc.valid {
					t.Fatal("invalid reload stopped the running iteration")
				}
			default:
				if tc.valid {
					t.Fatal("valid reload was rejected")
				}
			}
			if !tc.valid {
				select {
				case msg := <-logs:
					if !strings.Contains(msg, "validation") {
						t.Fatalf("missing validation error: %s", msg)
					}
				default:
					t.Fatal("rejected reload did not report a validation error")
				}
			}
		})
	}
}

func TestConfigOnlyFileAllowsCLIHosts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("interval: 200\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var out, errs bytes.Buffer
	sp, _, ok := parseAndLoadHosts([]string{"-4", "-f", path, "127.0.0.1"}, &out, &errs)
	if !ok || len(sp.hosts) != 1 || sp.cfg.intervalMs != 200 {
		t.Fatalf("config-only file failed: %s", errs.String())
	}
	rc := newReloadCoordinator(sp.fs, sp.cliCfg, sp.cliHosts)
	sig := newReloadSignal()
	rc.requestFileReload(sig, path, make(chan string, 1))
	select {
	case <-sig.ch:
	default:
		t.Fatal("config-only file cannot reload with CLI hosts")
	}
}

// ptrTo returns a pointer to v, for the optional (pointer) fields of
// hostsfile.Document.
func ptrTo[T any](v T) *T { return &v }

func TestValidateHostsDoc(t *testing.T) {
	tests := []struct {
		name string
		doc  hostsfile.Document
		// wantErr is a substring the error must contain.
		wantErr string
		// wantAnyErr marks cases that must fail without a message pin.
		// Cases with neither field set must validate.
		wantAnyErr bool
	}{
		{
			name: "valid document",
			doc: hostsfile.Document{
				Hosts: hostEntries("a.com", "b.com"), IntervalMs: ptrTo(500), TimeoutMs: ptrTo(1000),
				PacketSize: ptrTo(56), Count: ptrTo(0),
			},
		},
		{name: "empty hosts", doc: hostsfile.Document{Hosts: hostEntries()}, wantAnyErr: true},
		{name: "nil hosts", doc: hostsfile.Document{}, wantAnyErr: true},
		{name: "blank host entry", doc: hostsfile.Document{Hosts: hostEntries("a.com", "  ")}, wantAnyErr: true},
		{name: "interval below minimum", doc: hostsfile.Document{Hosts: hostEntries("a.com"), IntervalMs: ptrTo(50)}, wantAnyErr: true},
		{name: "interval above maximum", doc: hostsfile.Document{Hosts: hostEntries("a.com"), IntervalMs: ptrTo(99999)}, wantAnyErr: true},
		{name: "timeout below minimum", doc: hostsfile.Document{Hosts: hostEntries("a.com"), TimeoutMs: ptrTo(5)}, wantAnyErr: true},
		{name: "size below minimum", doc: hostsfile.Document{Hosts: hostEntries("a.com"), PacketSize: ptrTo(0)}, wantAnyErr: true},
		{name: "negative count", doc: hostsfile.Document{Hosts: hostEntries("a.com"), Count: ptrTo(-1)}, wantAnyErr: true},
		{name: "valid duration", doc: hostsfile.Document{Hosts: hostEntries("a.com"), Duration: ptrTo("5m")}},
		{name: "malformed duration", doc: hostsfile.Document{Hosts: hostEntries("a.com"), Duration: ptrTo("not-a-duration")}, wantAnyErr: true},
		{name: "negative duration", doc: hostsfile.Document{Hosts: hostEntries("a.com"), Duration: ptrTo("-5s")}, wantAnyErr: true},
		{name: "ipv4 and ipv6 both true", doc: hostsfile.Document{Hosts: hostEntries("a.com"), Ipv4Only: ptrTo(true), Ipv6Only: ptrTo(true)}, wantAnyErr: true},

		// Thresholds.
		{
			name: "thresholds with warn >= crit",
			doc: hostsfile.Document{Hosts: hostEntries("a.com"), Thresholds: &hostsfile.Thresholds{
				RTTWarn: ptrTo(200), RTTCrit: ptrTo(100),
			}},
			wantAnyErr: true,
		},
		{
			name: "valid thresholds",
			doc: hostsfile.Document{Hosts: hostEntries("a.com"), Thresholds: &hostsfile.Thresholds{
				RTTWarn: ptrTo(30), RTTCrit: ptrTo(120), LossWarn: ptrTo(10.0), LossCrit: ptrTo(70.0),
			}},
		},

		// Groups.
		{name: "groups only", doc: hostsfile.Document{Groups: []hostsfile.Group{{Name: "DC1", Hosts: hostEntries("192.168.1.1", "192.168.1.2")}}}},
		{
			name: "hosts and groups mixed",
			doc: hostsfile.Document{
				Hosts:  hostEntries("google.com"),
				Groups: []hostsfile.Group{{Name: "DC1", Hosts: hostEntries("192.168.1.1")}},
			},
		},
		{name: "empty group name", doc: hostsfile.Document{Groups: []hostsfile.Group{{Name: "", Hosts: hostEntries("192.168.1.1")}}}, wantAnyErr: true},
		{name: "group without hosts", doc: hostsfile.Document{Groups: []hostsfile.Group{{Name: "DC1", Hosts: hostEntries()}}}, wantAnyErr: true},
		{name: "blank host entry in group", doc: hostsfile.Document{Groups: []hostsfile.Group{{Name: "DC1", Hosts: hostEntries("192.168.1.1", "  ")}}}, wantAnyErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateHostsDoc(tt.doc)
			switch {
			case tt.wantErr != "":
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("validateHostsDoc error = %v, want one containing %q", err, tt.wantErr)
				}
			case tt.wantAnyErr:
				if err == nil {
					t.Fatal("validateHostsDoc accepted an invalid document")
				}
			default:
				if err != nil {
					t.Fatalf("validateHostsDoc rejected a valid document: %v", err)
				}
			}
		})
	}
}

// A remote probe checks its settings itself; a value mping accepts must not
// be refused there, nor the other way round.
func TestRemoteProbeAcceptsTheSameSettings(t *testing.T) {
	for _, v := range []struct{ interval, timeout, size int }{
		{minIntervalMs, 1000, 56}, {minIntervalMs - 1, 1000, 56}, {maxIntervalMs, 1000, 56}, {maxIntervalMs + 1, 1000, 56},
		{1000, 10, 56}, {1000, 9, 56}, {1000, 30000, 56}, {1000, 30001, 56},
		{1000, 1000, 1}, {1000, 1000, 0}, {1000, 1000, pmtuMaxPayload}, {1000, 1000, pmtuMaxPayload + 1},
	} {
		local := validateHostsDoc(hostsfile.Document{Hosts: []hostsfile.Entry{{Host: "a"}},
			IntervalMs: &v.interval, TimeoutMs: &v.timeout, PacketSize: &v.size})
		_, probe := remote.Encode(&remote.Start{IntervalMS: v.interval, TimeoutMS: v.timeout, Size: v.size, Network: "ip"})
		if (local == nil) != (probe == nil) {
			t.Errorf("%+v: mping says %v, the probe protocol says %v", v, local, probe)
		}
	}
}
