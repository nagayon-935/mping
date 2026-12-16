package main

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nagayon-935/mping/internal/mtr"
	"github.com/nagayon-935/mping/internal/pinger"
	"github.com/nagayon-935/mping/internal/remote"
	"github.com/nagayon-935/mping/internal/stats"
)

// fakePingerEnv makes a child `mping __probe` (see TestMain) measure with a
// fakeProbePinger: raw sockets need privileges.
const fakePingerEnv = "MPING_TEST_FAKE_PINGER"

// fakeProbePinger has one reply and one probe in flight for every target.
type fakeProbePinger struct {
	pingerController
	targets []*stats.TargetStats
	fail    bool
	pending []stats.Probe
}

func (p *fakeProbePinger) Start(_, _ time.Duration) error {
	if p.fail {
		return errors.New("listen ip4:icmp 0.0.0.0: socket: operation not permitted")
	}
	for _, t := range p.targets {
		t.SetIP("127.0.0.1")
		probe := t.NewProbe()
		probe.IncSent()
		probe.OnSuccess(5*time.Millisecond, 64)
		probe.IncSent()
		p.pending = append(p.pending, probe)
	}
	return nil
}

func (p *fakeProbePinger) Stop() {
	for _, probe := range p.pending {
		probe.OnCancelled()
	}
	p.pending = nil
}

func (*fakeProbePinger) Wait()  {}
func (*fakeProbePinger) Close() {}

func (*fakeProbePinger) MTRProber() mtr.HopProber { return fakeProbeHopProber{} }

// fakeProbeHopProber answers TTL 1 with a router and TTL >= 2 as the destination.
type fakeProbeHopProber struct{}

type fakeProbeHopSocket struct{}

func (fakeProbeHopSocket) Close() {}

func (fakeProbeHopProber) OpenHopSocket(context.Context, string) (mtr.HopSocket, error) {
	return fakeProbeHopSocket{}, nil
}

func (fakeProbeHopProber) ProbeHop(_ context.Context, _ mtr.HopSocket, _ string, ttl, _ int, _ time.Duration) (pinger.HopReply, error) {
	if ttl == 1 {
		return pinger.HopReply{SrcIP: "198.51.100.1", RTT: 2 * time.Millisecond, Responded: true}, nil
	}
	return pinger.HopReply{SrcIP: "127.0.0.1", RTT: 5 * time.Millisecond, Responded: true, ReachedDest: true}, nil
}

func (fakeProbeHopProber) NextTraceID() int                                  { return 1 }
func (fakeProbeHopProber) ASNInfoFor(context.Context, string) pinger.ASNInfo { return pinger.ASNInfo{} }
func (fakeProbeHopProber) PTRFor(context.Context, string) string             { return "" }

// fakeSSH puts an ssh first on the PATH that runs script instead of
// connecting anywhere. It returns the file the script's $OUT names.
func fakeSSH(t *testing.T, script string) (out string) {
	t.Helper()
	origUID := remoteRealUID
	t.Cleanup(func() { remoteRealUID = origUID })
	remoteRealUID = func() int { return 501 } // CI may run the tests as root
	dir := t.TempDir()
	out = filepath.Join(dir, "out")
	if err := os.WriteFile(filepath.Join(dir, "ssh"), []byte("#!/bin/sh\n"+script+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("OUT", out)
	t.Setenv("MPING", os.Args[0])
	return out
}

// connect runs a connection to the host "tokyo" until the test ends or it
// fails.
func connect(t *testing.T, target *stats.TargetStats) (cancel context.CancelFunc, done <-chan error) {
	t.Helper()
	c := &remote.Conn{
		Start:    func() (*remote.Process, error) { return startSSH("tokyo") },
		Targets:  []remote.Target{{ID: 1, Host: "router.example"}},
		Settings: remote.Start{IntervalMS: 1000, TimeoutMS: 1000, Size: 56, Network: "ip"},
		Ingest:   remote.NewIngest(map[uint32]*stats.TargetStats{1: target}, 0),
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	ch := make(chan error, 1)
	go func() { ch <- c.Run(ctx) }()
	return cancel, ch
}

func waitConn(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(20 * time.Second):
		t.Fatal("the connection did not end")
		return nil
	}
}

func waitUntil(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func TestRemoteProbeMeasuresThroughSSH(t *testing.T) {
	// Arrange
	out := fakeSSH(t, `printf '%s\n' "$@" > "$OUT"; exec "$MPING" __probe`)
	t.Setenv(fakePingerEnv, "ok")
	target := stats.NewTargetStats("router.example")

	// Act
	cancel, done := connect(t, target)
	waitUntil(t, "results and metadata", func() bool {
		v := target.GetView()
		return v.Sent == 2 && v.IP != ""
	})
	cancel()

	// Assert
	if err := waitConn(t, done); err != nil {
		t.Fatalf("Run = %v, want nil after cancel", err)
	}
	v := target.GetView()
	if v.Recv != 1 || v.LastRTT != 5*time.Millisecond || v.Cancelled != 1 || v.Interrupted != 0 {
		t.Errorf("recv=%d rtt=%v cancelled=%d interrupted=%d, want 1, 5ms, 1 and 0", v.Recv, v.LastRTT, v.Cancelled, v.Interrupted)
	}
	if v.IP != "127.0.0.1" || v.IfaceMTU == 0 {
		t.Errorf("ip=%q mtu=%d, want 127.0.0.1 and the loopback's MTU", v.IP, v.IfaceMTU)
	}
	args, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	want, err := sshArgs("tokyo")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Split(strings.TrimSpace(string(args)), "\n"); !slices.Equal(got, want) {
		t.Errorf("ssh got %q, want %q", got, want)
	}
}

// The settings are looked up on the probe's host, and the metadata it reports
// describes the path they select, not its default route.
func TestProbeMeasuresThroughItsInterfaceOrSource(t *testing.T) {
	origIface, origIP, origRoute := interfaceByName, getInterfaceIPFn, getPreferredOutboundIPBoundFn
	t.Cleanup(func() {
		interfaceByName, getInterfaceIPFn, getPreferredOutboundIPBoundFn = origIface, origIP, origRoute
	})
	interfaceByName = func(name string) (*net.Interface, error) {
		if name != "ens19" {
			return nil, errors.New("no such network interface")
		}
		return &net.Interface{Name: name, MTU: 1400}, nil
	}
	getInterfaceIPFn = func(_ string, v6 bool) (string, error) {
		if v6 {
			return "2001:db8::5", nil
		}
		return "192.0.2.5", nil
	}
	var routed pinger.BindConfig
	getPreferredOutboundIPBoundFn = func(_, _ string, bind pinger.BindConfig) string {
		routed = bind
		return "192.0.2.5"
	}
	for _, tt := range []struct {
		name string
		cfg  config
		want pinger.BindConfig
	}{
		{"neither", config{}, pinger.BindConfig{}},
		{"interface", config{ifaceName: "ens19"}, pinger.BindConfig{Interface: "ens19", SourceV4: "192.0.2.5", SourceV6: "2001:db8::5"}},
		{"interface and one family", config{ifaceName: "ens19", ipv6Only: true}, pinger.BindConfig{Interface: "ens19", Source: "2001:db8::5"}},
		{"source", config{sourceAddr: "192.0.2.9"}, pinger.BindConfig{Source: "192.0.2.9"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			bind, err := probeBind(tt.cfg)
			if err != nil || bind != tt.want {
				t.Fatalf("probeBind = %+v, %v, want %+v", bind, err, tt.want)
			}

			target := stats.NewTargetStats("a")
			target.SetIP("198.51.100.1")
			ctx, cancel := context.WithCancel(context.Background())
			var meta remote.TargetMeta
			reportMeta(ctx, []remote.Target{{ID: 1}}, []*stats.TargetStats{target}, bind, func(m remote.TargetMeta, _ time.Time) {
				meta = m
				cancel()
			})
			if routed != tt.want || meta.SourceIP != "192.0.2.5" {
				t.Errorf("source looked up through %+v = %q, want through %+v", routed, meta.SourceIP, tt.want)
			}
			if tt.cfg.ifaceName != "" && meta.MTU != 1400 {
				t.Errorf("MTU = %d, want the interface's 1400", meta.MTU)
			}
		})
	}
	if _, err := probeBind(config{ifaceName: "ens99"}); err == nil || !strings.Contains(err.Error(), "interface ens99") {
		t.Errorf("unknown interface: %v, want it named", err)
	}
}

func TestProbeRefreshesSourceAndMTUForSameTargetIP(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		origIface, origRoute := interfaceByName, getPreferredOutboundIPBoundFn
		t.Cleanup(func() { interfaceByName, getPreferredOutboundIPBoundFn = origIface, origRoute })
		var mu sync.Mutex
		var source string
		var mtu, lookupCount int
		var sent []remote.TargetMeta
		setRoute := func(addr string, size int) {
			mu.Lock()
			source, mtu = addr, size
			mu.Unlock()
		}
		observe := func() ([]remote.TargetMeta, int) {
			synctest.Wait()
			mu.Lock()
			defer mu.Unlock()
			return slices.Clone(sent), lookupCount
		}
		interfaceByName = func(name string) (*net.Interface, error) {
			mu.Lock()
			defer mu.Unlock()
			if mtu == 0 {
				return nil, errors.New("interface unavailable")
			}
			return &net.Interface{Name: name, MTU: mtu}, nil
		}
		getPreferredOutboundIPBoundFn = func(string, string, pinger.BindConfig) string {
			mu.Lock()
			defer mu.Unlock()
			lookupCount++
			return source
		}
		target := stats.NewTargetStats("a")
		target.SetIP("198.51.100.1")
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		defer func() {
			cancel()
			<-done
		}()
		go func() {
			defer close(done)
			reportMeta(ctx, []remote.Target{{ID: 1}}, []*stats.TargetStats{target}, pinger.BindConfig{Interface: "ens19"},
				func(m remote.TargetMeta, _ time.Time) {
					mu.Lock()
					sent = append(sent, m)
					mu.Unlock()
				})
		}()
		reports, lookups := observe()
		if len(reports) != 1 || reports[0].SourceIP != "" || reports[0].MTU != 0 || lookups != 1 {
			t.Fatalf("initial reports = %+v, lookups = %d", reports, lookups)
		}
		setRoute("192.0.2.1", 1500)
		time.Sleep(sourceMissTTL + metaPollInterval)
		reports, lookups = observe()
		if len(reports) != 2 || reports[1].SourceIP != "192.0.2.1" || reports[1].MTU != 1500 || lookups != 2 {
			t.Fatalf("reports after recovery = %+v, lookups = %d", reports, lookups)
		}
		setRoute("192.0.2.2", 1400)
		time.Sleep(sourceHintTTL - 2*metaPollInterval)
		reports, lookups = observe()
		if len(reports) != 2 || lookups != 2 {
			t.Fatalf("reported or looked up too soon: reports = %+v, lookups = %d", reports, lookups)
		}
		time.Sleep(2 * metaPollInterval)
		reports, lookups = observe()
		if len(reports) != 3 || reports[2].IP != reports[1].IP || reports[2].SourceIP != "192.0.2.2" || reports[2].MTU != 1400 || lookups != 3 {
			t.Fatalf("reports after route change = %+v, lookups = %d", reports, lookups)
		}
		time.Sleep(sourceHintTTL + metaPollInterval)
		reports, lookups = observe()
		if len(reports) != 3 || lookups != 4 {
			t.Fatalf("unchanged refresh: reports = %+v, lookups = %d", reports, lookups)
		}
		setRoute("192.0.2.2", 0)
		time.Sleep(sourceHintTTL + metaPollInterval)
		reports, lookups = observe()
		if len(reports) != 4 || reports[3].MTU != 0 || lookups != 5 {
			t.Fatalf("reports after MTU lookup failure = %+v, lookups = %d", reports, lookups)
		}
		setRoute("192.0.2.2", 1300)
		time.Sleep(sourceMissTTL + metaPollInterval)
		reports, lookups = observe()
		if len(reports) != 5 || reports[4].MTU != 1300 || lookups != 6 {
			t.Fatalf("reports after MTU recovery = %+v, lookups = %d", reports, lookups)
		}
	})
}

func TestRemoteProbeFailuresAreExplained(t *testing.T) {
	tests := []struct {
		name, script, pinger string
		wantExit             int
		want                 string
	}{
		{"no raw socket", `exec "$MPING" __probe`, "fail", remote.ExitRawSocket, "operation not permitted"},
		{"ssh refused", `echo 'ssh: connect to host tokyo port 22: Connection refused' >&2; exit 255`, "", 255, "Connection refused"},
		{"mping missing", `echo 'sh: mping: command not found' >&2; exit 127`, "", 127, "not found"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeSSH(t, tt.script)
			t.Setenv(fakePingerEnv, tt.pinger)
			_, done := connect(t, stats.NewTargetStats("router.example"))
			var f *remote.Failure
			if err := waitConn(t, done); !errors.As(err, &f) || f.Exit != tt.wantExit || !strings.Contains(f.Message, tt.want) {
				t.Fatalf("Run = %+v, want exit %d and %q", f, tt.wantExit, tt.want)
			}
		})
	}
}

// A stuck ssh is killed together with its ProxyCommand, which would
// otherwise live on and keep the output pipe open.
func TestStuckSSHIsKilledWithItsChildren(t *testing.T) {
	// Arrange
	out := fakeSSH(t, `sleep 60 & echo $! > "$OUT.tmp"; mv "$OUT.tmp" "$OUT"; wait`)
	cancel, done := connect(t, stats.NewTargetStats("router.example"))
	waitUntil(t, "ssh to start its child", func() bool { _, err := os.Stat(out); return err == nil })
	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatal(err)
	}

	// Act
	cancel()

	// Assert
	if err := waitConn(t, done); err != nil {
		t.Fatalf("Run = %v, want nil after cancel", err)
	}
	waitUntil(t, "the child to be gone", func() bool { return syscall.Kill(pid, 0) != nil })
}

func TestProbeProcessEndsOnHangup(t *testing.T) {
	cmd := exec.Command(os.Args[0], probeProcessCommand)
	stdin, err := cmd.StdinPipe() // kept open: only the signal can end it
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	reports := remote.NewReportReader(stdout)
	if m, err := reports.Next(); err != nil {
		t.Fatalf("hello = %+v, %v", m, err)
	}
	if err := cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	if m, err := reports.Next(); err != nil {
		t.Fatalf("no reason given: %v", err)
	} else if e, ok := m.(*remote.Error); !ok || !strings.Contains(e.Message, "signal") {
		t.Fatalf("got %+v, want an error about a signal", m)
	}
	_ = cmd.Wait()
	if code := cmd.ProcessState.ExitCode(); code != remote.ExitFailure {
		t.Fatalf("exit code = %d, want %d", code, remote.ExitFailure)
	}
}

func TestSSHHostCannotCarryOptionsOrCommands(t *testing.T) {
	for _, host := range []string{"tokyo", "web-1.example.com", "10.0.2.5", "db_1"} {
		if _, err := sshArgs(host); err != nil {
			t.Errorf("sshArgs(%q) = %v, want it accepted", host, err)
		}
	}
	for _, host := range []string{"", "-oProxyCommand=id", "a b", "a;id", "$(id)", "`id`", "user@host", "ssh://host", "a\nb", "a%h", strings.Repeat("a", 254)} {
		if _, err := sshArgs(host); err == nil {
			t.Errorf("sshArgs(%q) was accepted", host)
		}
	}
}

func TestSSHRunsAsTheUserWhoStartedMping(t *testing.T) {
	// Arrange: a setuid-root mping.
	fakeSSH(t, "")
	origStart, origEuid := startCmd, processEuid
	t.Cleanup(func() { startCmd, processEuid = origStart, origEuid })
	processEuid = func() int { return 0 }
	var started *exec.Cmd
	startCmd = func(cmd *exec.Cmd) error { started = cmd; return errors.New("not started") }

	// Act
	_, err := startSSH("tokyo")

	// Assert
	if err == nil || started == nil {
		t.Fatalf("startSSH = %v, command %v", err, started)
	}
	c := started.SysProcAttr.Credential
	if c == nil || c.Uid != uint32(os.Getuid()) || c.Gid != uint32(os.Getgid()) || !c.NoSetGroups {
		t.Fatalf("Credential = %+v, want the invoking user with their groups", c)
	}

	// A real root (sudo) has no such user: refuse.
	started = nil
	remoteRealUID = func() int { return 0 }
	if _, err := startSSH("tokyo"); err == nil || started != nil {
		t.Fatalf("startSSH as root = %v, command %v; want it refused", err, started)
	}
}
