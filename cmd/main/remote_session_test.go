package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/nagayon-935/mping/internal/pinger"
	"github.com/nagayon-935/mping/internal/report"
	"github.com/nagayon-935/mping/internal/stats"
	ui "github.com/nagayon-935/mping/internal/ui"
)

// osakaRefuses is an ssh that reaches every host but osaka.
const osakaRefuses = `case " $* " in
*" osaka "*) echo 'ssh: connect to host osaka port 22: Connection refused' >&2; exit 255;;
esac
exec "$MPING" __probe`

func probeStates(set ui.TargetSet) map[string]string {
	states := map[string]string{}
	for _, g := range set.Groups {
		if g.Probe != nil {
			states[g.Name] = g.Probe.State
		}
	}
	return states
}

func TestRunMeasuresFromEveryProbe(t *testing.T) {
	// Arrange
	fakeSSH(t, osakaRefuses)
	t.Setenv(fakePingerEnv, "ok")
	path := filepath.Join(t.TempDir(), "report.json")
	var set ui.TargetSet
	started := stubRunSeams(t, nil)
	var measured []*stats.TargetStats
	newPinger = func(targets []*stats.TargetStats, _ pinger.Options) pingerController {
		measured = targets
		return &fakePinger{}
	}
	uiRun = func(opts ui.RunOptions) error {
		waitUntil(t, "tokyo's results and osaka's failure", func() bool {
			set = opts.TargetSource()
			states := probeStates(set)
			return states["tokyo"] == ui.ProbeConnected && states["osaka"] == stats.StateDisconnected &&
				set.Targets[1].GetView().Sent == 2 && set.Targets[1].GetView().SourceIP != ""
		})
		if opts.ReadOnly == "" {
			t.Error("the TUI still offers to change the measurements")
		}
		for name, err := range map[string]error{
			"add": opts.OnAddHost("192.0.2.9"), "delete": opts.OnDeleteTarget(set.Targets[0].ID()), "restart": opts.OnRestart(),
		} {
			if !errors.Is(err, errRemoteReadOnly) {
				t.Errorf("%s = %v, want it refused", name, err)
			}
		}
		resp := webDo(t, started(), http.MethodPost, "api/v1/reset", "")
		if resp != http.StatusConflict {
			t.Errorf("web reset = %d, want a conflict", resp)
		}
		return opts.OnSaveReport(path, "json", 0)
	}

	// Act
	var out, errOut bytes.Buffer
	code := run([]string{"--web", "--from", "tokyo,local,osaka", "127.0.0.1"}, &out, &errOut)

	// Assert
	if code != exitCodeProbeFailed {
		t.Errorf("exit code = %d, want %d: %s", code, exitCodeProbeFailed, errOut.String())
	}
	var names []string
	for _, v := range set.Targets {
		names = append(names, v.DisplayName())
	}
	if want := []string{"127.0.0.1", "127.0.0.1 @tokyo", "127.0.0.1 @osaka"}; !slices.Equal(names, want) {
		t.Errorf("rows = %q, want %q", names, want)
	}
	if len(measured) != 1 || measured[0] != set.Targets[0] {
		t.Errorf("this host measured %d rows, want only its own", len(measured))
	}
	// This host's stop of tokyo's second ping is the same as a local one's.
	for _, want := range []string{
		"127.0.0.1 @tokyo (127.0.0.1): 2 packets transmitted, 1 received",
		"tokyo: ok\n",
		"osaka: never started measuring (ssh exit code 255): ssh failed: ssh: connect to host osaka port 22: Connection refused\n",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("summary lacks %q:\n%s", want, out.String())
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var r report.Report
	if err := json.Unmarshal(data, &r); err != nil {
		t.Fatal(err)
	}
	if len(r.Probes) != 2 || r.Probes[0].State != ui.ProbeConnected || r.Probes[0].LastSeen == nil ||
		r.Probes[1].ExitCode == nil || *r.Probes[1].ExitCode != 255 {
		t.Errorf("probes = %+v", r.Probes)
	}
	if got := r.Targets[1]; got.Statistics.Probe != "tokyo" || got.Group != "tokyo" || r.Targets[0].Statistics.Probe != "" || r.Targets[0].Group != localProbeName {
		t.Errorf("targets = %+v", r.Targets)
	}
}

func TestRunWithHealthyProbesSucceeds(t *testing.T) {
	fakeSSH(t, `exec "$MPING" __probe`)
	t.Setenv(fakePingerEnv, "ok")
	stubRunSeams(t, func(opts ui.RunOptions) error {
		waitUntil(t, "tokyo to connect", func() bool { return probeStates(opts.TargetSource())["tokyo"] == ui.ProbeConnected })
		return nil
	})
	var out, errOut bytes.Buffer
	if code := run([]string{"--from", "tokyo", "127.0.0.1"}, &out, &errOut); code != 0 {
		t.Fatalf("exit code = %d: %s%s", code, out.String(), errOut.String())
	}
}

func TestExitWhileAProbeIsStillConnectingIsAFailure(t *testing.T) {
	fakeSSH(t, `exec sleep 60`)
	stubRunSeams(t, func(ui.RunOptions) error { return nil })
	var out, errOut bytes.Buffer
	if code := run([]string{"--from", "tokyo", "127.0.0.1"}, &out, &errOut); code != exitCodeProbeFailed {
		t.Fatalf("exit code = %d, want %d: %s", code, exitCodeProbeFailed, errOut.String())
	}
	if !strings.Contains(out.String(), "tokyo: never started measuring") {
		t.Errorf("summary:\n%s", out.String())
	}
}

func TestHostsFileChangesAreNotAppliedWithProbes(t *testing.T) {
	// Arrange
	fakeSSH(t, `exec "$MPING" __probe`)
	t.Setenv(fakePingerEnv, "ok")
	path := writeHostsYAML(t, "hosts:\n  - 127.0.0.1\n")
	runs := 0
	stubRunSeams(t, func(opts ui.RunOptions) error {
		runs++
		// Act
		if !rewriteHostsUntil(t, path, "hosts:\n  - 127.0.0.1\n  - 127.0.0.2\n", func() bool {
			select {
			case line := <-opts.ExternalLogCh:
				return strings.Contains(line, "Restart mping")
			default:
				return false
			}
		}) {
			t.Error("the change was not mentioned in the Log")
		}
		// Assert
		if got := len(opts.TargetSource().Targets); got != 2 || closed(opts.ExternalCloseCh) {
			t.Errorf("%d rows, want the 2 of before", got)
		}
		return nil
	})
	var out, errOut bytes.Buffer
	run([]string{"--from", "tokyo", "-f", path}, &out, &errOut)
	if runs != 1 {
		t.Errorf("the UI ran %d times, want 1: %s", runs, errOut.String())
	}
}

func TestRunMeasuresRoutesFromRemoteProbe(t *testing.T) {
	tests := []struct {
		name      string
		flag      string
		wantProbs bool
	}{
		{"mtr", "-M", true},
		{"traceroute", "-T", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeSSH(t, `exec "$MPING" __probe`)
			t.Setenv(fakePingerEnv, "ok")
			var gotHops []stats.HopView
			stubRunSeams(t, func(opts ui.RunOptions) error {
				waitUntil(t, "remote route hops", func() bool {
					set := opts.TargetSource()
					if len(set.Targets) < 2 {
						return false
					}
					v := set.Targets[1].GetView()
					if len(v.MTRHops) != 2 {
						return false
					}
					if tt.wantProbs && v.MTRHops[0].Sent == 0 {
						return false
					}
					gotHops = v.MTRHops
					return true
				})
				return nil
			})
			var out, errOut bytes.Buffer
			if code := run([]string{"--from", "tokyo", tt.flag, "127.0.0.1"}, &out, &errOut); code != 0 {
				t.Fatalf("exit code = %d: %s%s", code, out.String(), errOut.String())
			}
			if gotHops[0].IP != "198.51.100.1" || gotHops[1].IP != "127.0.0.1" {
				t.Errorf("remote hops = %+v, want 198.51.100.1 -> 127.0.0.1", gotHops)
			}
			if !tt.wantProbs && gotHops[0].Sent != 0 {
				t.Errorf("traceroute mode probed hops: Sent = %d, want 0", gotHops[0].Sent)
			}
		})
	}
}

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

func TestExitSummaryLeavesInterruptedProbesOut(t *testing.T) {
	target := stats.NewTargetStats("a @tokyo")
	p := target.NewProbe()
	p.IncSent()
	p.OnSuccess(1, 64)
	p.IncSent()
	p.OnInterrupted()
	var out bytes.Buffer
	printExitSummary(&out, []*stats.TargetStats{target})
	if want := "2 packets transmitted, 1 received, 0.0% packet loss, 1 interrupted by the lost connection\n"; !strings.Contains(out.String(), want) {
		t.Fatalf("summary lacks %q:\n%s", want, out.String())
	}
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

// Two names for one host compare its interfaces; one it does not have ends
// only that probe.
func TestAProbeWithAnUnknownInterfaceFailsAlone(t *testing.T) {
	// Arrange
	fakeSSH(t, `exec "$MPING" __probe`)
	t.Setenv(fakePingerEnv, "ok")
	path := writeHostsYAML(t, "hosts:\n  - 127.0.0.1\nprobes:\n  - tokyo\n  - name: tokyo-b\n    ssh: tokyo\n    interface: mping-none0\n")
	stubRunSeams(t, func(opts ui.RunOptions) error {
		waitUntil(t, "one probe to connect and the other to fail", func() bool {
			states := probeStates(opts.TargetSource())
			return states["tokyo"] == ui.ProbeConnected && states["tokyo-b"] == stats.StateDisconnected
		})
		return nil
	})

	// Act
	var out, errOut bytes.Buffer
	code := run([]string{"-f", path}, &out, &errOut)

	// Assert
	if code != 3 || !strings.Contains(out.String(), "tokyo: ok\n") {
		t.Errorf("run = %d, want 3 with tokyo ok:\n%s%s", code, out.String(), errOut.String())
	}
	if want := "tokyo-b: never started measuring (ssh exit code 11): the remote probe failed: interface mping-none0: "; !strings.Contains(out.String(), want) {
		t.Errorf("summary lacks %q:\n%s", want, out.String())
	}
}

func TestRunUsesProbesFromHostsFile(t *testing.T) {
	// Arrange: only probes: in the hosts file, with distinct name and ssh destination.
	outFile := fakeSSH(t, `printf '%s\n' "$@" > "$OUT"; exec "$MPING" __probe`)
	t.Setenv(fakePingerEnv, "ok")
	path := writeHostsYAML(t, "hosts:\n  - 127.0.0.1\nprobes:\n  - name: osaka\n    ssh: osaka-vps\n")
	var set ui.TargetSet
	stubRunSeams(t, func(opts ui.RunOptions) error {
		waitUntil(t, "osaka to connect", func() bool {
			set = opts.TargetSource()
			return probeStates(set)["osaka"] == ui.ProbeConnected && set.Targets[1].GetView().Sent == 2
		})
		if opts.ReadOnly == "" {
			t.Error("expected ReadOnly to be set with YAML probes")
		}
		return nil
	})

	// Act
	var out, errOut bytes.Buffer
	code := run([]string{"-f", path}, &out, &errOut)

	// Assert: ssh received osaka-vps, while rows, groups and summary show osaka.
	if code != 0 {
		t.Fatalf("exit code = %d: %s%s", code, out.String(), errOut.String())
	}
	args, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatal(err)
	}
	wantSSH, err := sshArgs("osaka-vps")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Split(strings.TrimSpace(string(args)), "\n"); !slices.Equal(got, wantSSH) {
		t.Errorf("ssh got %q, want %q", got, wantSSH)
	}
	var names []string
	for _, v := range set.Targets {
		names = append(names, v.DisplayName())
	}
	if want := []string{"127.0.0.1", "127.0.0.1 @osaka"}; !slices.Equal(names, want) {
		t.Errorf("rows = %q, want %q", names, want)
	}
	if len(set.Groups) != 2 || set.Groups[0].Name != localProbeName || set.Groups[1].Name != "osaka" {
		t.Errorf("groups = %+v, want [local, osaka]", set.Groups)
	}
	if !strings.Contains(out.String(), "osaka: ok\n") {
		t.Errorf("summary lacks osaka: ok:\n%s", out.String())
	}
}

func TestReloadAddingProbesWarnsAndKeepsStartupProbes(t *testing.T) {
	t.Run("live reload", func(t *testing.T) {
		sshMarker := fakeSSH(t, `touch "$OUT"; exit 1`)
		path := writeHostsYAML(t, "hosts:\n  - 127.0.0.1\n")
		stubRunSeams(t, nil)
		newPinger = func([]*stats.TargetStats, pinger.Options) pingerController { return newLiveFakePinger() }

		runs := 0
		var sawNotice bool
		uiRun = func(opts ui.RunOptions) error {
			runs++
			if opts.ReadOnly != "" {
				t.Errorf("unexpected ReadOnly before reload: %q", opts.ReadOnly)
			}
			updated := "hosts:\n  - 127.0.0.1\n  - 127.0.0.2\nprobes:\n  - tokyo\n"
			if !rewriteHostsUntil(t, path, updated, func() bool {
				for {
					select {
					case line := <-opts.ExternalLogCh:
						if strings.Contains(line, "probes: change detected") {
							sawNotice = true
						}
					default:
						return sawNotice && len(opts.TargetSource().Targets) == 2
					}
				}
			}) {
				t.Error("live reload did not apply added host and log probes notice")
			}
			// Must still allow live edits (not read-only).
			if err := opts.OnAddHost("127.0.0.3"); err != nil {
				t.Errorf("OnAddHost after reload = %v, want editable session", err)
			}
			if closed(opts.ExternalCloseCh) {
				t.Error("live reload unexpectedly triggered a full rebuild")
			}
			return nil
		}

		var out, errOut bytes.Buffer
		if code := run([]string{"-f", path}, &out, &errOut); code != 0 {
			t.Fatalf("exit code = %d: %s%s", code, out.String(), errOut.String())
		}
		if runs != 1 {
			t.Errorf("uiRun called %d times, want 1", runs)
		}
		if _, err := os.Stat(sshMarker); !os.IsNotExist(err) {
			t.Fatal("ssh was started by a hosts-file reload")
		}
	})

	t.Run("rebuild reload", func(t *testing.T) {
		sshMarker := fakeSSH(t, `touch "$OUT"; exit 1`)
		path := writeHostsYAML(t, "hosts:\n  - 127.0.0.1\ninterval: 1000\n")
		stubRunSeams(t, nil)

		runs := 0
		var sawNotice, secondReadOnly bool
		var secondTargets int
		var secondInterval int64
		uiRun = func(opts ui.RunOptions) error {
			runs++
			if runs == 1 {
				updated := "hosts:\n  - 127.0.0.1\n  - 127.0.0.2\ninterval: 500\nprobes:\n  - tokyo\n"
				if !rewriteHostsUntil(t, path, updated, func() bool { return closed(opts.ExternalCloseCh) }) {
					t.Error("rebuild reload did not close ExternalCloseCh")
				}
				return nil
			}
			sawNotice = containsSubstring(opts.InitialLogs, "probes: change detected")
			secondReadOnly = opts.ReadOnly != ""
			secondTargets = len(opts.Targets)
			secondInterval = opts.Interval.Milliseconds()
			return nil
		}

		var out, errOut bytes.Buffer
		if code := run([]string{"-f", path}, &out, &errOut); code != 0 {
			t.Fatalf("exit code = %d: %s%s", code, out.String(), errOut.String())
		}
		if runs != 2 {
			t.Fatalf("uiRun called %d times, want 2", runs)
		}
		if !sawNotice {
			t.Error("rebuild reload did not log probes notice in InitialLogs")
		}
		if secondReadOnly {
			t.Error("UI became read-only after rebuild reload added probes:")
		}
		if secondTargets != 2 || secondInterval != 500 {
			t.Errorf("second iteration targets=%d interval=%dms, want 2 and 500ms", secondTargets, secondInterval)
		}
		if _, err := os.Stat(sshMarker); !os.IsNotExist(err) {
			t.Fatal("ssh was started by a hosts-file reload")
		}
	})

	t.Run("--from local does not warn when probes: is added", func(t *testing.T) {
		path := writeHostsYAML(t, "hosts:\n  - 127.0.0.1\n")
		stubRunSeams(t, nil)
		newPinger = func([]*stats.TargetStats, pinger.Options) pingerController { return newLiveFakePinger() }

		var logs []string
		uiRun = func(opts ui.RunOptions) error {
			updated := "hosts:\n  - 127.0.0.1\n  - 127.0.0.2\nprobes:\n  - tokyo\n"
			if !rewriteHostsUntil(t, path, updated, func() bool {
				for {
					select {
					case line := <-opts.ExternalLogCh:
						logs = append(logs, line)
					default:
						return len(opts.TargetSource().Targets) == 2 && len(logs) > 0
					}
				}
			}) {
				t.Error("live reload did not apply added host")
			}
			return nil
		}

		var out, errOut bytes.Buffer
		if code := run([]string{"--from", "local", "-f", path}, &out, &errOut); code != 0 {
			t.Fatalf("exit code = %d: %s%s", code, out.String(), errOut.String())
		}
		if containsSubstring(logs, "probes: change detected") {
			t.Errorf("unexpected probes drift warning when --from local overrides probes:: %v", logs)
		}
	})
}
