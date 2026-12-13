package main

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeProc is a scripted stand-in for `mping __watch`: behave plays the
// child over in-memory pipes. Like a real pipe, a write to its stdin blocks
// until behave reads it, and fails once the "process" is gone.
type fakeProc struct {
	killed atomic.Bool
	kill   chan struct{}
}

// useFakeWatchChild makes watchPathsViaProcess start behave instead of a
// real process, with short timeouts. behave returns when the child exits.
func useFakeWatchChild(t *testing.T, behave func(in io.Reader, out io.Writer, killed <-chan struct{})) *fakeProc {
	t.Helper()
	origStart, origStop, origReady := startWatchChild, watchProcessStopTimeout, watchProcessReadyTimeout
	t.Cleanup(func() {
		startWatchChild, watchProcessStopTimeout, watchProcessReadyTimeout = origStart, origStop, origReady
	})
	watchProcessStopTimeout, watchProcessReadyTimeout = 100*time.Millisecond, 5*time.Second

	f := &fakeProc{kill: make(chan struct{})}
	startWatchChild = func() (*watchChild, error) {
		stdinR, stdinW := io.Pipe()
		stdoutR, stdoutW := io.Pipe()
		exited := make(chan struct{})
		go func() {
			behave(stdinR, stdoutW, f.kill)
			_ = stdinR.Close() // a dead process reads nothing more
			_ = stdoutW.Close()
			close(exited)
		}()
		var killOnce sync.Once
		return &watchChild{
			stdin:  stdinW,
			stdout: stdoutR,
			wait:   func() error { <-exited; return nil },
			kill: func() {
				killOnce.Do(func() {
					f.killed.Store(true)
					close(f.kill)
				})
			},
		}, nil
	}
	return f
}

// watchOnce runs watchPathsViaProcess with a bounded wait for its result.
func watchOnce(ctx context.Context, t *testing.T, paths func() []string) (onReady, onChange int, err error) {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		done <- watchPathsViaProcess(ctx, paths, func() { onChange++ }, func() { onReady++ })
	}()
	select {
	case err = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("watchPathsViaProcess did not return")
	}
	return onReady, onChange, err
}

func onePath() []string { return []string{"/tmp/hosts.yaml"} }

func TestWatchPathsViaProcessReturnsTheErrorTheChildReportedBeforeExiting(t *testing.T) {
	// Arrange: the child never reads its input; it reports and is gone.
	useFakeWatchChild(t, func(_ io.Reader, out io.Writer, _ <-chan struct{}) {
		_, _ = io.WriteString(out, "error watch directory \"/x\": nope\n")
	})

	// Act
	_, _, err := watchOnce(context.Background(), t, onePath)

	// Assert: the report wins over the failed write to the dead child.
	if err == nil || err.Error() != `watch directory "/x": nope` {
		t.Fatalf("err = %v, want the child's report", err)
	}
}

func TestWatchPathsViaProcessSilentExitIsAnUnexpectedExit(t *testing.T) {
	// Arrange
	useFakeWatchChild(t, func(io.Reader, io.Writer, <-chan struct{}) {})

	// Act
	_, _, err := watchOnce(context.Background(), t, onePath)

	// Assert
	if err == nil || !strings.Contains(err.Error(), "exited unexpectedly") {
		t.Fatalf("err = %v, want an unexpected exit", err)
	}
}

func TestWatchPathsViaProcessCancelDoesNotDependOnTheChildReadingItsInput(t *testing.T) {
	// Arrange: the child neither reads stdin nor says ready, and only a kill
	// ends it.
	f := useFakeWatchChild(t, func(_ io.Reader, _ io.Writer, killed <-chan struct{}) { <-killed })
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- watchPathsViaProcess(ctx, onePath, func() {}, func() {}) }()

	// Act
	cancel()

	// Assert: a clean return, after the child was killed and reaped.
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("err = %v, want nil after cancel", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("watchPathsViaProcess did not return after cancel")
	}
	if !f.killed.Load() {
		t.Fatal("the stuck child was not killed")
	}
}

func TestWatchPathsViaProcessCancelLetsAWellBehavedChildExitOnItsOwn(t *testing.T) {
	// Arrange: the child says ready, then exits when its stdin closes.
	f := useFakeWatchChild(t, func(in io.Reader, out io.Writer, _ <-chan struct{}) {
		_, _ = io.WriteString(out, "ready\n")
		_, _ = io.Copy(io.Discard, in)
	})
	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- watchPathsViaProcess(ctx, onePath, func() {}, func() { close(ready) })
	}()
	waitSignal(t, ready, "ready")

	// Act
	cancel()

	// Assert
	if err := <-done; err != nil {
		t.Fatalf("err = %v, want nil", err)
	}
	if f.killed.Load() {
		t.Fatal("a child that exits on stdin EOF must not be killed")
	}
}

func TestWatchPathsViaProcessTimesOutWaitingForReady(t *testing.T) {
	// Arrange: it reads the path set but never registers its watches.
	f := useFakeWatchChild(t, func(in io.Reader, _ io.Writer, killed <-chan struct{}) {
		_, _ = bufio.NewReader(in).ReadString('\n')
		<-killed
	})
	watchProcessReadyTimeout = 50 * time.Millisecond

	// Act
	onReady, _, err := watchOnce(context.Background(), t, onePath)

	// Assert
	if err == nil || !strings.Contains(err.Error(), "not ready within") || onReady != 0 {
		t.Fatalf("err = %v, onReady = %d, want a ready timeout", err, onReady)
	}
	if !f.killed.Load() {
		t.Fatal("the unready child was not stopped")
	}
}

func TestWatchPathsViaProcessRejectsProtocolViolations(t *testing.T) {
	cases := []struct {
		name  string
		lines string
		want  string
	}{
		{"garbage", "hello there\n", `unexpected output "hello there"`},
		{"change before ready", "change\n", "change before ready"},
		{"ready twice", "ready\nready\n", "ready twice"},
		{"line too long", strings.Repeat("x", maxWatchOutputLine+10) + "\n", "too long"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Arrange
			useFakeWatchChild(t, func(_ io.Reader, out io.Writer, killed <-chan struct{}) {
				_, _ = io.WriteString(out, tc.lines)
				<-killed
			})

			// Act
			_, _, err := watchOnce(context.Background(), t, onePath)

			// Assert
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}

func TestWatchPathsViaProcessAnswersEachChangeWithTheCurrentPaths(t *testing.T) {
	// Arrange: ready, one change, then it reads the path set sent in answer
	// and reports the failure the way the real child does.
	var got []string
	useFakeWatchChild(t, func(in io.Reader, out io.Writer, _ <-chan struct{}) {
		r := bufio.NewReader(in)
		first, _ := r.ReadString('\n')
		_, _ = io.WriteString(out, "ready\nchange\n")
		second, _ := r.ReadString('\n')
		got = []string{first, second}
		_, _ = io.WriteString(out, "error boom\n")
	})
	n := 0
	paths := func() []string { n++; return []string{"/p" + string(rune('0'+n))} }

	// Act
	onReady, onChange, err := watchOnce(context.Background(), t, paths)

	// Assert
	if err == nil || err.Error() != "boom" || onReady != 1 || onChange != 1 {
		t.Fatalf("err = %v, onReady = %d, onChange = %d", err, onReady, onChange)
	}
	if len(got) != 2 || got[0] != "[\"/p1\"]\n" || got[1] != "[\"/p2\"]\n" {
		t.Fatalf("path sets sent = %q", got)
	}
}

func TestWatchPathsViaProcessRefusesAnOversizedPathSet(t *testing.T) {
	// Arrange
	f := useFakeWatchChild(t, func(_ io.Reader, _ io.Writer, killed <-chan struct{}) { <-killed })
	big := []string{strings.Repeat("a", maxWatchInputLine)}

	// Act
	_, _, err := watchOnce(context.Background(), t, func() []string { return big })

	// Assert: refused up front, not sent to be rejected (and retried) by the child.
	if err == nil || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("err = %v, want a size error", err)
	}
	if !f.killed.Load() {
		t.Fatal("the child was left running")
	}
}

func TestWatchPathsViaProcessReportsAStartFailure(t *testing.T) {
	// Arrange
	orig := startWatchChild
	t.Cleanup(func() { startWatchChild = orig })
	startWatchChild = func() (*watchChild, error) { return nil, errors.New("no exe") }

	// Act
	_, _, err := watchOnce(context.Background(), t, onePath)

	// Assert
	if err == nil || !strings.Contains(err.Error(), "no exe") {
		t.Fatalf("err = %v", err)
	}
}

// failingWriter is a stdout nobody is listening to.
type failingWriter struct{ err error }

func (w failingWriter) Write([]byte) (int, error) { return 0, w.err }

func TestRunWatchProcessStopsWhenItsOutputCannotBeWritten(t *testing.T) {
	// Arrange
	orig := dropWatchProcess
	t.Cleanup(func() { dropWatchProcess = orig })
	dropWatchProcess = func() error { return nil }
	dir := t.TempDir()
	in := strings.NewReader(`["` + filepath.Join(dir, "hosts.yaml") + `"]` + "\n")
	// Keep stdin open after the set so only the write error can end it.
	pr, pw := io.Pipe()
	t.Cleanup(func() { _ = pw.Close() })
	go func() { _, _ = io.Copy(pw, in) }()
	done := make(chan int, 1)

	// Act
	go func() { done <- runWatchProcess(pr, failingWriter{errors.New("broken pipe")}) }()

	// Assert
	select {
	case code := <-done:
		if code == 0 {
			t.Fatal("exit code 0, want a failure")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("runWatchProcess kept running with nobody listening")
	}
}

func TestRunWatchProcessEndsQuietlyWhenStdinClosesWhileWaitingForTheNextPaths(t *testing.T) {
	// Arrange: ready, one change reported, then the parent goes away
	// instead of sending the next path set.
	orig := dropWatchProcess
	t.Cleanup(func() { dropWatchProcess = orig })
	dropWatchProcess = func() error { return nil }
	hosts := filepath.Join(t.TempDir(), "hosts.yaml")
	if err := os.WriteFile(hosts, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	done := make(chan int, 1)
	go func() { done <- runWatchProcess(inR, outW); _ = outW.Close() }()
	if _, err := io.WriteString(inW, `["`+hosts+`"]`+"\n"); err != nil {
		t.Fatal(err)
	}
	r := bufio.NewReader(outR)
	if line, _ := r.ReadString('\n'); line != "ready\n" {
		t.Fatalf("first line = %q", line)
	}
	go func() {
		for i := 0; ; i++ {
			if err := os.WriteFile(hosts, []byte(strings.Repeat("x", i+1)), 0o600); err != nil {
				return
			}
			time.Sleep(300 * time.Millisecond)
			select {
			case <-done:
				return
			default:
			}
		}
	}()
	if line, _ := r.ReadString('\n'); line != "change\n" {
		t.Fatalf("second line = %q", line)
	}

	// Act
	_ = inW.Close()

	// Assert
	select {
	case code := <-done:
		rest, _ := io.ReadAll(r)
		if code != 0 || len(rest) != 0 {
			t.Fatalf("exit = %d, trailing output %q; want a quiet 0", code, rest)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("runWatchProcess did not end on stdin EOF")
	}
}
