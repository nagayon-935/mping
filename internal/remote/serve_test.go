package remote

import (
	"context"
	"errors"
	"io"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nagayon-935/mping/internal/stats"
)

// probeRun is a Serve running on pipes.
type probeRun struct {
	stdin   *io.PipeWriter
	reports *Reader
	code    chan int
	stopped atomic.Bool
}

func startServe(t *testing.T, ctx context.Context, p *Probe) *probeRun {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	r := &probeRun{stdin: inW, reports: NewReportReader(outR), code: make(chan int, 1)}
	if p.Measure == nil {
		p.Measure = func(plan *Plan, rep *Reporter) (func(), error) {
			target := stats.NewTargetStats(plan.Targets[0].Host)
			rep.Observe(plan.Targets[0].ID, target)
			probe := target.NewProbe()
			probe.IncSent()
			return func() { r.stopped.Store(true); probe.OnCancelled() }, nil
		}
	}
	go func() {
		code := p.Serve(ctx, inR, outW)
		_ = outW.Close()
		r.code <- code
	}()
	t.Cleanup(func() { _ = inW.Close(); _ = outR.Close() })
	return r
}

func (r *probeRun) command(t *testing.T, m Message) {
	t.Helper()
	if _, err := r.stdin.Write(encode(t, m)); err != nil {
		t.Fatalf("write %T: %v", m, err)
	}
}

// next returns the next report, which must be an M.
func next[M Message](t *testing.T, r *Reader) M {
	t.Helper()
	m, err := r.Next()
	if err != nil {
		t.Fatalf("Next: %v", err)
	}
	want, ok := m.(M)
	if !ok {
		t.Fatalf("got %T %+v, want %T", m, m, want)
	}
	return want
}

func (r *probeRun) wantExit(t *testing.T, want int) {
	t.Helper()
	select {
	case got := <-r.code:
		if got != want {
			t.Fatalf("exit code = %d, want %d", got, want)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the probe did not end")
	}
}

func (r *probeRun) startMeasuring(t *testing.T) {
	t.Helper()
	h := next[*Hello](t, r.reports)
	if want := []string{"ping", "route", "bind"}; !slices.Equal(h.Features, want) {
		t.Fatalf("hello features = %q, want %q", h.Features, want)
	}
	r.command(t, &Targets{Targets: []Target{{ID: 4, Host: "a"}}})
	start := validStart()
	start.Epoch = 9
	r.command(t, start)
	next[*Ready](t, r.reports)
}

func TestProbeMeasuresUntilItsStdinCloses(t *testing.T) {
	// Arrange
	r := startServe(t, context.Background(), &Probe{Version: "v1"})
	r.startMeasuring(t)
	if e := next[*Ping](t, r.reports).Events[0]; e.ID != 4 || e.Epoch != 9 || e.Kind != KindSent {
		t.Fatalf("event = %+v, want a send of target 4 in epoch 9", e)
	}

	// Act
	_ = r.stdin.Close()

	// Assert: what the stop cancelled is still delivered.
	if e := next[*Ping](t, r.reports).Events[0]; e.Kind != KindCancelled {
		t.Fatalf("event = %+v, want the probe in flight cancelled", e)
	}
	if _, err := r.reports.Next(); err != io.EOF {
		t.Fatalf("after the stop: %v, want EOF", err)
	}
	r.wantExit(t, ExitOK)
	if !r.stopped.Load() {
		t.Fatal("the measurement was not stopped")
	}
}

func TestProbeExplainsWhyItEnds(t *testing.T) {
	tests := []struct {
		name     string
		probe    *Probe
		act      func(t *testing.T, r *probeRun, cancel context.CancelFunc)
		wantCode string
		wantExit int
	}{
		{"bad input", &Probe{}, func(t *testing.T, r *probeRun, _ context.CancelFunc) {
			next[*Hello](t, r.reports)
			_, _ = io.WriteString(r.stdin, "rm -rf /\n")
		}, CodeInput, ExitInput},
		{"bad sequence", &Probe{}, func(t *testing.T, r *probeRun, _ context.CancelFunc) {
			next[*Hello](t, r.reports)
			r.command(t, validStart())
		}, CodeInput, ExitInput},
		{"measurement cannot start", &Probe{Measure: func(*Plan, *Reporter) (func(), error) {
			return nil, errors.New("socket: operation not permitted")
		}}, func(t *testing.T, r *probeRun, _ context.CancelFunc) {
			next[*Hello](t, r.reports)
			r.command(t, &Targets{Targets: []Target{{ID: 1, Host: "a"}}})
			r.command(t, validStart())
		}, CodeRawSocket, ExitRawSocket},
		{"settings this host cannot follow", &Probe{Measure: func(*Plan, *Reporter) (func(), error) {
			return nil, &Error{Code: CodeInput, Message: "no such interface"}
		}}, func(t *testing.T, r *probeRun, _ context.CancelFunc) {
			next[*Hello](t, r.reports)
			r.command(t, &Targets{Targets: []Target{{ID: 1, Host: "a"}}})
			r.command(t, validStart())
		}, CodeInput, ExitInput},
		{"no heartbeat", &Probe{heartbeatTimeout: 50 * time.Millisecond}, func(t *testing.T, r *probeRun, _ context.CancelFunc) {
			next[*Hello](t, r.reports)
		}, CodeHeartbeat, ExitHeartbeat},
		{"terminated", &Probe{}, func(t *testing.T, r *probeRun, cancel context.CancelFunc) {
			next[*Hello](t, r.reports)
			cancel()
		}, CodeInternal, ExitFailure},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			r := startServe(t, ctx, tt.probe)
			tt.act(t, r, cancel)
			if e := next[*Error](t, r.reports); e.Code != tt.wantCode || e.Message == "" {
				t.Fatalf("error = %+v, want code %s and a message", e, tt.wantCode)
			}
			r.wantExit(t, tt.wantExit)
		})
	}
}

func TestHeartbeatsKeepTheProbeRunning(t *testing.T) {
	r := startServe(t, context.Background(), &Probe{heartbeatTimeout: 300 * time.Millisecond})
	next[*Hello](t, r.reports)
	for range 10 {
		time.Sleep(60 * time.Millisecond)
		r.command(t, &Heartbeat{})
	}
	select {
	case code := <-r.code:
		t.Fatalf("ended with %d despite heartbeats", code)
	default:
	}
	_ = r.stdin.Close()
	r.wantExit(t, ExitOK)
}

// With nobody reading its output, the probe can neither flush nor explain
// itself; it must end all the same.
func TestProbeEndsWhileItsOutputIsStuck(t *testing.T) {
	inR, inW := io.Pipe()
	w := &blockedWriter{release: make(chan struct{})}
	defer close(w.release)
	code := make(chan int, 1)
	p := &Probe{stopGrace: 50 * time.Millisecond, Measure: func(*Plan, *Reporter) (func(), error) { return func() {}, nil }}
	go func() { code <- p.Serve(context.Background(), inR, w) }()
	_ = inW.Close()
	select {
	case <-code:
	case <-time.After(5 * time.Second):
		t.Fatal("the probe hangs on its output")
	}
}

func TestProbeEndsWhenItsMeasurementWillNotStop(t *testing.T) {
	hang := make(chan struct{})
	defer close(hang)
	r := startServe(t, context.Background(), &Probe{stopGrace: 50 * time.Millisecond,
		Measure: func(*Plan, *Reporter) (func(), error) { return func() { <-hang }, nil }})
	r.startMeasuring(t)
	_ = r.stdin.Close()
	r.wantExit(t, ExitOK)
}
