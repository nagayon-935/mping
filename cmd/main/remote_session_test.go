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
