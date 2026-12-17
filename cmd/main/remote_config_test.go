package main

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	ui "github.com/nagayon-935/mping/internal/ui"
)

func TestFromRejectsWhatItCannotDo(t *testing.T) {
	fakeSSH(t, "exit 1")
	tests := []struct {
		name string
		args []string
		want string
	}{
		{"pmtu", []string{"-m", "127.0.0.1"}, "-m/--discovery-mtu"},
		{"port and http", []string{"-p", "443", "-H", "http://127.0.0.1/", "127.0.0.1"}, "-p/--port, -H/--http"},
		{"count", []string{"-c", "3", "127.0.0.1"}, "-c/--count"},
		{"resolve all", []string{"--resolve-all", "127.0.0.1"}, "--resolve-all"},
		{"source", []string{"-S", "127.0.0.1", "127.0.0.1"}, "-S/--source"},
		{"interface", []string{"-I", "lo0", "127.0.0.1"}, "-I/--interface"},
		{"dns server", []string{"-d", "127.0.0.1", "127.0.0.1"}, "-d/--dns-server"},
		{"duplicate", []string{"--from", "tokyo", "127.0.0.1"}, "given twice"},
		{"option as a host", []string{"--from", "-oProxyCommand=id", "127.0.0.1"}, "invalid ssh host"},
		{"target the probe would refuse", []string{"a\tb"}, "invalid host"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stubRunSeams(t, func(ui.RunOptions) error { t.Error("started"); return nil })
			var out, errOut bytes.Buffer
			code := run(append([]string{"--from", "tokyo"}, tt.args...), &out, &errOut)
			if code != 1 || !strings.Contains(errOut.String(), tt.want) {
				t.Fatalf("run = %d %q, want 1 and %q", code, errOut.String(), tt.want)
			}
		})
	}
	t.Run("root", func(t *testing.T) {
		remoteRealUID = func() int { return 0 }
		stubRunSeams(t, func(ui.RunOptions) error { t.Error("started"); return nil })
		var out, errOut bytes.Buffer
		if code := run([]string{"--from", "tokyo", "127.0.0.1"}, &out, &errOut); code != 1 || !strings.Contains(errOut.String(), "root") {
			t.Fatalf("run = %d %q, want root refused", code, errOut.String())
		}
	})
}

func TestProbeResolutionAndValidation(t *testing.T) {
	file := writeHostsYAML(t, `hosts: [127.0.0.1]
probes:
  - tokyo-vps
  - name: osaka
    ssh: osaka-vps
    interface: ens19
    source: "::ffff:192.0.2.5"
  - local
`)
	type wantProbe struct {
		Name      string `json:"name"`
		SSH       string `json:"ssh"`
		Interface string `json:"interface"`
		Source    string `json:"source"`
	}
	checkProbes := func(t *testing.T, args []string) []wantProbe {
		t.Helper()
		var out, errOut bytes.Buffer
		code := run(append([]string{"--check-config"}, args...), &out, &errOut)
		if code != 0 {
			t.Fatalf("check-config %v = %d: %s", args, code, errOut.String())
		}
		var body struct {
			Settings map[string]json.RawMessage `json:"settings"`
		}
		if err := json.Unmarshal(out.Bytes(), &body); err != nil {
			t.Fatalf("unmarshal: %v\n%s", err, out.String())
		}
		if _, hasFrom := body.Settings["from"]; hasFrom {
			t.Errorf("settings still contains \"from\": %s", out.String())
		}
		raw, ok := body.Settings["probes"]
		if !ok {
			t.Fatalf("settings lacks \"probes\": %s", out.String())
		}
		var got []wantProbe
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatalf("unmarshal probes %s: %v", string(raw), err)
		}
		if got == nil {
			t.Errorf("probes encoded as null, want []: %s", string(raw))
		}
		return got
	}

	t.Run("no probes produces empty list", func(t *testing.T) {
		got := checkProbes(t, []string{"127.0.0.1"})
		if len(got) != 0 {
			t.Fatalf("probes = %+v, want empty", got)
		}
	})

	t.Run("YAML probes apply when --from is absent", func(t *testing.T) {
		got := checkProbes(t, []string{"-f", file})
		want := []wantProbe{
			{Name: "tokyo-vps", SSH: "tokyo-vps"},
			{Name: "osaka", SSH: "osaka-vps", Interface: "ens19", Source: "192.0.2.5"},
		}
		if !slices.Equal(got, want) {
			t.Fatalf("probes = %+v, want %+v", got, want)
		}
	})

	t.Run("--from overrides YAML and looks up settings by name", func(t *testing.T) {
		got := checkProbes(t, []string{"-f", file, "--from", "osaka,fukuoka"})
		want := []wantProbe{
			{Name: "osaka", SSH: "osaka-vps", Interface: "ens19", Source: "192.0.2.5"},
			{Name: "fukuoka", SSH: "fukuoka"},
		}
		if !slices.Equal(got, want) {
			t.Fatalf("probes = %+v, want %+v", got, want)
		}
	})

	t.Run("--from local disables YAML probes", func(t *testing.T) {
		got := checkProbes(t, []string{"-f", file, "--from", "local"})
		if len(got) != 0 {
			t.Fatalf("probes = %+v, want empty", got)
		}
	})

	// Validation errors through --check-config for both probes: and --from.
	badFiles := []struct {
		name    string
		yaml    string
		extra   []string
		wantErr []string
	}{
		{"invalid probe name", "hosts: [127.0.0.1]\nprobes:\n  - name: bad name\n    ssh: tokyo\n", nil, []string{"probes:"}},
		{"invalid ssh destination", "hosts: [127.0.0.1]\nprobes:\n  - name: tokyo\n    ssh: -oProxyCommand=id\n", nil, []string{"probes:", "invalid ssh host"}},
		{"duplicate probe name", "hosts: [127.0.0.1]\nprobes:\n  - tokyo\n  - name: tokyo\n    ssh: tokyo-2\n", nil, []string{"probes:", "twice"}},
		{"reserved local with different ssh", "hosts: [127.0.0.1]\nprobes:\n  - name: local\n    ssh: other\n", nil, []string{"probes:", "reserved"}},
		{"unused invalid YAML probe still checked when --from overrides", "hosts: [127.0.0.1]\nprobes:\n  - tokyo\n  - name: bad\n    ssh: -oProxyCommand=id\n", []string{"--from", "tokyo"}, []string{"probes:", "invalid ssh host"}},
		{"unused invalid YAML probe still checked with --from local", "hosts: [127.0.0.1]\nprobes:\n  - name: local\n    ssh: other\n", []string{"--from", "local"}, []string{"probes:", "reserved"}},
		{"invalid --from name", "hosts: [127.0.0.1]\n", []string{"--from", "-oProxyCommand=id"}, []string{"--from:", "invalid ssh host"}},
		{"duplicate --from name", "hosts: [127.0.0.1]\n", []string{"--from", "tokyo,tokyo"}, []string{"--from:", "twice"}},
		{"invalid probe interface", "hosts: [127.0.0.1]\nprobes:\n  - name: tokyo\n    interface: en 0\n", nil, []string{"probes: tokyo:", "invalid interface"}},
		{"invalid probe source", "hosts: [127.0.0.1]\nprobes:\n  - name: tokyo\n    source: ens19\n", nil, []string{"probes: tokyo:", "expected an IP address"}},
		{"probe source of the other family", "hosts: [127.0.0.1]\nprobes:\n  - name: tokyo\n    source: 192.0.2.5\n", []string{"-6"}, []string{"probes: tokyo:", "IP family"}},
		{"local with an interface", "hosts: [127.0.0.1]\nprobes:\n  - name: local\n    ssh: local\n    interface: en0\n", nil, []string{"probes:", "remote hosts"}},
		{"unsupported option with YAML probes", "hosts: [127.0.0.1]\nprobes: [tokyo]\ndiscovery-mtu: true\n", nil, []string{"-m/--discovery-mtu"}},
	}
	for _, tt := range badFiles {
		t.Run(tt.name, func(t *testing.T) {
			p := writeHostsYAML(t, tt.yaml)
			var out, errOut bytes.Buffer
			args := append([]string{"--check-config", "-f", p}, tt.extra...)
			code := run(args, &out, &errOut)
			if code != 1 {
				t.Fatalf("check-config = %d (out=%s), want 1", code, out.String())
			}
			for _, sub := range tt.wantErr {
				if !strings.Contains(errOut.String(), sub) {
					t.Errorf("stderr = %q, want it to contain %q", errOut.String(), sub)
				}
			}
		})
	}
}
