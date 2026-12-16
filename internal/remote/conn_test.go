package remote

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nagayon-935/mping/internal/stats"
)

// fakeProcess is an ssh whose remote side is remote, run on pipes. remote's
// result is the exit code.
type fakeProcess struct {
	killed atomic.Bool
	stderr string
	remote func(stdin io.Reader, stdout io.Writer, killed <-chan struct{}) int
}

func (f *fakeProcess) start() (*Process, error) {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	killed := make(chan struct{})
	code := make(chan int, 1)
	go func() {
		c := f.remote(inR, outW, killed)
		_ = inR.Close()
		_ = outW.Close()
		code <- c
	}()
	return &Process{
		Stdin: inW, Stdout: outR,
		Stderr: func() string { return f.stderr },
		Wait:   func() int { return <-code },
		Kill: func() {
			if f.killed.CompareAndSwap(false, true) {
				close(killed)
				_ = outW.Close()
			}
		},
	}, nil
}

func say(w io.Writer, messages ...Message) {
	for _, m := range messages {
		b, err := Encode(m)
		if err == nil {
			_, err = w.Write(b)
		}
		if err != nil {
			return
		}
	}
}

func testConn(start func() (*Process, error), target *stats.TargetStats) *Conn {
	return &Conn{
		Start:    start,
		Targets:  []Target{{ID: 1, Host: "a"}},
		Settings: *validStart(),
		Ingest:   NewIngest(map[uint32]*stats.TargetStats{1: target}, 0),
		limits: connLimits{hello: 5 * time.Second, ready: 5 * time.Second,
			heartbeat: 20 * time.Millisecond, grace: 100 * time.Millisecond},
	}
}

func runConn(t *testing.T, ctx context.Context, c *Conn) <-chan error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()
	return done
}

func wait(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return")
		return nil
	}
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func TestConnMeasuresUntilCancelled(t *testing.T) {
	// Arrange: the real probe side at the other end.
	remoteTarget := stats.NewTargetStats("a")
	var probe stats.Probe
	p := &fakeProcess{remote: func(in io.Reader, out io.Writer, _ <-chan struct{}) int {
		return (&Probe{Version: "v1", heartbeatTimeout: 2 * time.Second, Measure: func(plan *Plan, r *Reporter) (func(), error) {
			r.Observe(plan.Targets[0].ID, remoteTarget)
			probe = remoteTarget.NewProbe()
			probe.IncSent()
			probe.OnSuccess(time.Millisecond, 64)
			probe.IncSent()
			return func() { probe.OnCancelled() }, nil
		}}).Serve(context.Background(), in, out)
	}}
	target := stats.NewTargetStats("a")
	c := testConn(p.start, target)
	var ready atomic.Bool
	c.OnReady = func() { ready.Store(true) }
	c.limits.grace = 5 * time.Second
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Act
	done := runConn(t, ctx, c)
	eventually(t, "the results", func() bool { return target.GetView().Sent == 2 })
	cancel()

	// Assert: a clean end, with the probe's own account of what it stopped.
	if err := wait(t, done); err != nil {
		t.Fatalf("Run = %v, want nil after cancel", err)
	}
	v := target.GetView()
	if v.Recv != 1 || v.Cancelled != 1 || v.Interrupted != 0 || v.Loss != 0 {
		t.Errorf("recv=%d cancelled=%d interrupted=%d loss=%d, want 1 1 0 0", v.Recv, v.Cancelled, v.Interrupted, v.Loss)
	}
	if !ready.Load() {
		t.Error("OnReady was not called")
	}
	if p.killed.Load() {
		t.Error("the process was killed although it ended by itself")
	}
}

func TestConnSendsHeartbeats(t *testing.T) {
	beats := make(chan struct{}, 100)
	p := &fakeProcess{remote: func(in io.Reader, out io.Writer, _ <-chan struct{}) int {
		say(out, &Hello{Protocol: ProtocolVersion, Version: "v1"}, &Ready{})
		for r := NewCommandReader(in); ; {
			m, err := r.Next()
			if err != nil {
				return 0
			}
			if _, ok := m.(*Heartbeat); ok {
				beats <- struct{}{}
			}
		}
	}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := runConn(t, ctx, testConn(p.start, stats.NewTargetStats("a")))
	for range 3 {
		select {
		case <-beats:
		case <-time.After(10 * time.Second):
			t.Fatal("no heartbeat")
		}
	}
	cancel()
	if err := wait(t, done); err != nil {
		t.Fatalf("Run = %v", err)
	}
}

func TestConnDetectsSilenceAfterReady(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &fakeProcess{remote: func(in io.Reader, out io.Writer, killed <-chan struct{}) int {
			say(out, &Hello{Protocol: ProtocolVersion}, &Ready{})
			go func() { _, _ = io.Copy(io.Discard, in) }() // SSH keeps accepting heartbeats.
			time.Sleep(65 * time.Second)
			say(out, &Ping{Events: []Event{{ID: 1, Kind: KindUnsent, Reason: "DNS Error"}}})
			<-killed
			return -1
		}}
		target := stats.NewTargetStats("a")
		c := testConn(p.start, target)
		c.Settings.IntervalMS = 60000
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := runConn(t, ctx, c)

		time.Sleep(100 * time.Second)
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("the DNS report did not extend the deadline: %v", err)
		default:
		}

		time.Sleep(time.Minute)
		synctest.Wait()
		select {
		case err := <-done:
			var f *Failure
			if !errors.As(err, &f) || !strings.Contains(f.Message, "no reports") || !p.killed.Load() {
				t.Fatalf("Run = %v, killed = %v, want a report timeout and a stopped process", err, p.killed.Load())
			}
		default:
			t.Fatal("the silent probe did not disconnect")
		}
	})
}

func TestConnExplainsFailures(t *testing.T) {
	hello := &Hello{Protocol: ProtocolVersion, Version: "v1"}
	exit := func(code int, messages ...Message) func(io.Reader, io.Writer, <-chan struct{}) int {
		return func(in io.Reader, out io.Writer, _ <-chan struct{}) int {
			go func() { _, _ = io.Copy(io.Discard, in) }()
			say(out, messages...)
			return code
		}
	}
	// hang never reads its input nor ends until it is killed.
	hang := func(output string) func(io.Reader, io.Writer, <-chan struct{}) int {
		return func(_ io.Reader, out io.Writer, killed <-chan struct{}) int {
			_, _ = io.WriteString(out, output)
			<-killed
			return -1
		}
	}
	tests := []struct {
		name     string
		process  *fakeProcess
		limits   func(*connLimits)
		wantExit int
		want     string
	}{
		{"ssh cannot connect", &fakeProcess{remote: exit(255), stderr: "Welcome!\nssh: connect to host tokyo port 22: Connection refused\r\n"},
			nil, 255, "ssh: connect to host tokyo port 22: Connection refused"},
		{"mping not installed", &fakeProcess{remote: exit(127), stderr: "sh: mping: command not found\n"}, nil, 127, "not found"},
		{"mping not executable", &fakeProcess{remote: exit(126)}, nil, 126, "cannot be executed"},
		{"the probe's own error", &fakeProcess{remote: exit(12, hello, &Error{Code: CodeRawSocket, Message: "operation not permitted"})},
			nil, 12, "operation not permitted"},
		{"an exit code alone", &fakeProcess{remote: exit(12, hello)}, nil, 12, "raw ICMP socket"},
		{"ssh killed on this host", &fakeProcess{remote: exit(-1, hello)}, nil, -1, "ssh process on this host was killed"},
		{"a clean exit nobody asked for", &fakeProcess{remote: exit(0, hello)}, nil, 0, "unexpectedly"},
		{"an mping without __probe", &fakeProcess{remote: exit(1), stderr: "Error: terminal not supported\n"}, nil, 1, "too old"},
		{"another protocol", &fakeProcess{remote: exit(0, &Hello{Protocol: 99, Version: "v9"})}, nil, 0, "protocol 99"},
		{"output that is not the protocol", &fakeProcess{remote: hang("Last login: today\n")}, nil, -1, "remote probe support"},
		{"no hello", &fakeProcess{remote: hang("")}, func(l *connLimits) { l.hello = 50 * time.Millisecond }, -1, "no answer"},
		{"never ready", &fakeProcess{remote: hang(string(encode(t, hello)))}, func(l *connLimits) { l.ready = 50 * time.Millisecond }, -1, "did not start"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := testConn(tt.process.start, stats.NewTargetStats("a"))
			if tt.limits != nil {
				tt.limits(&c.limits)
			}
			err := wait(t, runConn(t, context.Background(), c))
			var f *Failure
			if !errors.As(err, &f) {
				t.Fatalf("Run = %v, want a *Failure", err)
			}
			if f.Exit != tt.wantExit || !strings.Contains(f.Error(), tt.want) {
				t.Fatalf("failure = %d %q, want exit %d and %q", f.Exit, f, tt.wantExit, tt.want)
			}
		})
	}
}

func TestConnLossInterruptsProbesInFlight(t *testing.T) {
	p := &fakeProcess{stderr: "Timeout, server tokyo not responding.", remote: func(in io.Reader, out io.Writer, _ <-chan struct{}) int {
		go func() { _, _ = io.Copy(io.Discard, in) }()
		say(out, &Hello{Protocol: ProtocolVersion, Version: "v1"}, &Ready{}, &Ping{Events: []Event{sent(1), sent(2), replied(3)}})
		return 255
	}}
	target := stats.NewTargetStats("a")
	if err := wait(t, runConn(t, context.Background(), testConn(p.start, target))); err == nil {
		t.Fatal("Run = nil, want the lost connection reported")
	}
	if v := target.GetView(); v.Sent != 2 || v.Recv != 1 || v.Loss != 0 || v.Interrupted != 1 {
		t.Fatalf("sent=%d recv=%d loss=%d interrupted=%d, want 2 1 0 1", v.Sent, v.Recv, v.Loss, v.Interrupted)
	}
}

func TestConnKillsAProcessThatIgnoresTheStop(t *testing.T) {
	p := &fakeProcess{remote: func(_ io.Reader, out io.Writer, killed <-chan struct{}) int {
		say(out, &Hello{Protocol: ProtocolVersion, Version: "v1"})
		<-killed
		return -1
	}}
	ctx, cancel := context.WithCancel(context.Background())
	done := runConn(t, ctx, testConn(p.start, stats.NewTargetStats("a")))
	cancel()
	if err := wait(t, done); err != nil {
		t.Fatalf("Run = %v, want nil after cancel", err)
	}
	if !p.killed.Load() {
		t.Fatal("the process was left running")
	}
}

func TestConnReportsAFailedStart(t *testing.T) {
	c := testConn(func() (*Process, error) { return nil, errors.New("ssh: not found") }, stats.NewTargetStats("a"))
	if err := wait(t, runConn(t, context.Background(), c)); err == nil || !strings.Contains(err.Error(), "ssh: not found") {
		t.Fatalf("Run = %v, want the start error", err)
	}
}

func TestTailBufferKeepsTheEnd(t *testing.T) {
	var b TailBuffer
	for range 100 {
		_, _ = b.Write([]byte(strings.Repeat("banner ", 100)))
	}
	_, _ = b.Write([]byte(strings.Repeat("x", 2*tailBufferSize) + "\nthe error"))
	if got := b.String(); len(got) != tailBufferSize || !strings.HasSuffix(got, "\nthe error") {
		t.Fatalf("kept %d bytes ending in %q", len(got), got[max(0, len(got)-20):])
	}
}

func TestConnRejectsAProbeTooOldForItsSettingsBeforeSendingThePlan(t *testing.T) {
	for _, tt := range []struct {
		name     string
		features []string
		set      func(*Start)
		want     string
	}{
		{"mtr", []string{"ping"}, func(s *Start) { s.Route = RouteMTR }, "too old for -M/-T"},
		{"traceroute", []string{"ping"}, func(s *Start) { s.Route = RoutePath }, "too old for -M/-T"},
		{"interface", []string{"ping", "route"}, func(s *Start) { s.Interface = "ens19" }, "too old for interface/source"},
		{"source", []string{"ping", "route"}, func(s *Start) { s.Source = "192.0.2.5" }, "too old for interface/source"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var received atomic.Int64
			p := &fakeProcess{remote: func(in io.Reader, out io.Writer, _ <-chan struct{}) int {
				say(out, &Hello{Protocol: ProtocolVersion, Version: "v0.1.0", Features: tt.features})
				n, _ := io.Copy(io.Discard, in)
				received.Store(n)
				return 0
			}}
			c := testConn(p.start, stats.NewTargetStats("a"))
			tt.set(&c.Settings)
			err := wait(t, runConn(t, context.Background(), c))
			var f *Failure
			if !errors.As(err, &f) || !strings.Contains(f.Message, tt.want) {
				t.Fatalf("Run = %v, want a *Failure with %q", err, tt.want)
			}
			if received.Load() != 0 {
				t.Fatalf("sent %d bytes to old probe before rejecting it, want 0", received.Load())
			}
		})
	}

	t.Run("ping only still works with old probe", func(t *testing.T) {
		p := &fakeProcess{remote: func(in io.Reader, out io.Writer, _ <-chan struct{}) int {
			say(out, &Hello{Protocol: ProtocolVersion, Version: "v0.1.0", Features: []string{"ping"}})
			r := NewCommandReader(in)
			for {
				m, err := r.Next()
				if err != nil {
					return 0
				}
				if _, ok := m.(*Start); ok {
					say(out, &Ready{})
				}
			}
		}}
		c := testConn(p.start, stats.NewTargetStats("a"))
		ctx, cancel := context.WithCancel(context.Background())
		c.OnReady = cancel
		if err := wait(t, runConn(t, ctx, c)); err != nil {
			t.Fatalf("Run = %v, want nil for ping-only against an old probe", err)
		}
	})
}
