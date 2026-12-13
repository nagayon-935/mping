package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// fakeWatchRun scripts one call of the injected watchPaths. ready reports
// whether the run registers its watches (calls onReady); before runs ahead of
// onReady, e.g. to edit a file during the outage. stop ends the script: the
// run cancels the supervisor's ctx and returns once it is done, like a
// healthy watcher being shut down. after runs once the watcher is up and
// receives the run's onChange, so it can model a change the watcher either
// delivered (calls onChange) or still held in its debounce window (does not).
type fakeWatchRun struct {
	before func()
	ready  bool
	after  func(onChange func())
	err    error
	stop   bool
}

type watchHarness struct {
	t      *testing.T
	runs   []fakeWatchRun
	calls  int
	sleeps []time.Duration
	logCh  chan string
	cancel context.CancelFunc
	// baseline is handed to superviseWatcher; nil lets it record its own.
	baseline *watchBaseline
}

func newWatchHarness(t *testing.T, runs ...fakeWatchRun) *watchHarness {
	t.Helper()
	h := &watchHarness{t: t, runs: runs, logCh: make(chan string, 64)}

	origWatch, origSleep, origHealthy := watchPaths, watchSleep, watchHealthyAfter
	origInit, origMax := watchRetryInitial, watchRetryMax
	t.Cleanup(func() {
		watchPaths, watchSleep, watchHealthyAfter = origWatch, origSleep, origHealthy
		watchRetryInitial, watchRetryMax = origInit, origMax
	})
	watchRetryInitial, watchRetryMax = time.Second, 8*time.Second
	watchHealthyAfter = time.Hour

	watchPaths = func(ctx context.Context, _ func() []string, onChange, onReady func()) error {
		if h.calls >= len(h.runs) {
			h.cancel() // script exhausted: stop the supervisor
			<-ctx.Done()
			return nil
		}
		run := h.runs[h.calls]
		h.calls++
		if run.before != nil {
			run.before()
		}
		if run.ready && onReady != nil {
			onReady()
		}
		if run.after != nil {
			run.after(onChange)
		}
		if run.stop {
			h.cancel()
			<-ctx.Done()
			return nil
		}
		return run.err
	}
	watchSleep = func(ctx context.Context, d time.Duration) bool {
		h.sleeps = append(h.sleeps, d)
		return ctx.Err() == nil
	}
	return h
}

// run drives superviseWatcher to completion and returns the logged lines.
func (h *watchHarness) run(paths []string, onFileChange func()) []string {
	h.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	h.cancel = cancel
	defer cancel()

	done := make(chan struct{})
	go func() {
		defer close(done)
		superviseWatcher(ctx, func() []string { return paths }, h.baseline, onFileChange, h.logCh)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		h.t.Fatal("superviseWatcher did not return")
	}
	close(h.logCh)
	var lines []string
	for l := range h.logCh {
		lines = append(lines, l)
	}
	return lines
}

func countContaining(lines []string, sub string) int {
	n := 0
	for _, l := range lines {
		if strings.Contains(l, sub) {
			n++
		}
	}
	return n
}

func TestSuperviseWatcher_RestartsAfterWatcherEnds(t *testing.T) {
	type wantLog struct {
		sub string
		n   int
	}
	tests := []struct {
		name     string
		runs     []fakeWatchRun
		wantLogs []wantLog
	}{
		{
			name: "runtime error announces the retry and the recovery",
			runs: []fakeWatchRun{
				{ready: true, err: errors.New("fsnotify: queue overflow")},
				{ready: true, stop: true},
			},
			wantLogs: []wantLog{{"queue overflow", 1}, {"retrying in 1s", 1}, {"auto-reload re-enabled", 1}},
		},
		{
			// nil without cancellation means the event channels closed.
			name: "an unexpected nil return is retried",
			runs: []fakeWatchRun{
				{ready: true, err: nil},
				{ready: true, stop: true},
			},
			wantLogs: []wantLog{{"stopped unexpectedly", 1}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Arrange
			h := newWatchHarness(t, tt.runs...)

			// Act
			lines := h.run(nil, func() {})

			// Assert
			if h.calls != 2 {
				t.Fatalf("watchPaths calls = %d, want 2 (logs = %q)", h.calls, lines)
			}
			for _, w := range tt.wantLogs {
				if got := countContaining(lines, w.sub); got != w.n {
					t.Errorf("log lines containing %q = %d, want %d, got %q", w.sub, got, w.n, lines)
				}
			}
		})
	}
}

func TestSuperviseWatcher_HealthyFirstStartLogsNothing(t *testing.T) {
	// Arrange
	h := newWatchHarness(t, fakeWatchRun{ready: true, stop: true})

	// Act
	lines := h.run(nil, func() {})

	// Assert
	if len(lines) != 0 || len(h.sleeps) != 0 {
		t.Errorf("logs = %q, sleeps = %v; want none", lines, h.sleeps)
	}
}

func TestSuperviseWatcher_BackoffSleeps(t *testing.T) {
	setupErr := errors.New("watch directory: no such file")
	tests := []struct {
		name         string
		runs         []fakeWatchRun
		healthyAfter time.Duration // 0 treats any ready run as healthy
		want         []time.Duration
	}{
		{
			// Five setup failures never reach onReady.
			name: "doubles up to the max while setup keeps failing",
			runs: []fakeWatchRun{
				{err: setupErr}, {err: setupErr}, {err: setupErr}, {err: setupErr}, {err: setupErr},
			},
			healthyAfter: time.Hour,
			want:         []time.Duration{1 * time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 8 * time.Second},
		},
		{
			name: "resets after a healthy run",
			runs: []fakeWatchRun{
				{err: setupErr},                     // sleep 1s
				{err: setupErr},                     // sleep 2s
				{ready: true, err: errors.New("x")}, // healthy run -> reset, sleep 1s
			},
			healthyAfter: 0,
			want:         []time.Duration{time.Second, 2 * time.Second, time.Second},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Arrange
			h := newWatchHarness(t, tt.runs...)
			watchHealthyAfter = tt.healthyAfter

			// Act
			h.run(nil, func() {})

			// Assert
			if !reflect.DeepEqual(h.sleeps, tt.want) {
				t.Fatalf("sleeps = %v, want %v", h.sleeps, tt.want)
			}
		})
	}
}

func TestSuperviseWatcher_CancelDuringBackoffStopsWithoutRetry(t *testing.T) {
	// Arrange
	h := newWatchHarness(t, fakeWatchRun{ready: true, err: errors.New("boom")})
	watchSleep = func(ctx context.Context, d time.Duration) bool {
		h.cancel()
		return false
	}

	// Act
	h.run(nil, func() {})

	// Assert
	if h.calls != 1 {
		t.Errorf("watchPaths calls = %d, want 1", h.calls)
	}
}

// TestSuperviseWatcher_ReloadsOnlyChangesTheWatcherNeverDelivered covers the
// reload decision: a change made while no watcher was up (outage, debounce
// window, before the first watcher is ready) is reloaded once, while a change
// that was delivered or never happened is not reloaded again.
func TestSuperviseWatcher_ReloadsOnlyChangesTheWatcherNeverDelivered(t *testing.T) {
	tests := []struct {
		name        string
		runs        func(edit func()) []fakeWatchRun
		wantReloads int
		wantNoLogs  bool
	}{
		{
			name: "reloads when the file changed during an outage",
			runs: func(edit func()) []fakeWatchRun {
				return []fakeWatchRun{
					{ready: true, err: errors.New("boom")},
					{before: edit, ready: true, stop: true},
				}
			},
			wantReloads: 1,
		},
		{
			name: "no reload when the files are unchanged during an outage",
			runs: func(func()) []fakeWatchRun {
				return []fakeWatchRun{
					{ready: true, err: errors.New("boom")},
					{ready: true, stop: true},
				}
			},
		},
		{
			// The file changes while the watcher holds the event in its
			// debounce window, then the watcher fails (queue overflow
			// typically follows exactly such a burst) before calling onChange.
			name: "reloads a change lost in the debounce window",
			runs: func(edit func()) []fakeWatchRun {
				return []fakeWatchRun{
					{ready: true, after: func(func()) { edit() }, err: errors.New("fsnotify: queue overflow")},
					{ready: true, stop: true},
				}
			},
			wantReloads: 1,
		},
		{
			// The watcher delivers the change, then fails.
			name: "a delivered change is not reloaded again on recovery",
			runs: func(edit func()) []fakeWatchRun {
				return []fakeWatchRun{
					{ready: true, after: func(onChange func()) {
						edit()
						onChange()
					}, err: errors.New("boom")},
					{ready: true, stop: true},
				}
			},
			wantReloads: 1,
		},
		{
			// hosts is edited after mping loaded it but before the first
			// watcher has registered its watches (a `mping __watch` child
			// takes a moment to start).
			name: "reloads a change made before the first watcher is ready",
			runs: func(edit func()) []fakeWatchRun {
				return []fakeWatchRun{{before: edit, ready: true, stop: true}}
			},
			wantReloads: 1,
			wantNoLogs:  true,
		},
		{
			name: "no reload when nothing changed before the first watcher is ready",
			runs: func(func()) []fakeWatchRun {
				return []fakeWatchRun{{ready: true, stop: true}}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Arrange
			dir := t.TempDir()
			path := writeTestFile(t, dir, "hosts.yaml", "hosts: [a]\n")
			edit := func() { writeTestFile(t, dir, "hosts.yaml", "hosts: [a, b]\n") }
			h := newWatchHarness(t, tt.runs(edit)...)
			reloads := 0

			// Act
			lines := h.run([]string{path}, func() { reloads++ })

			// Assert
			if reloads != tt.wantReloads {
				t.Errorf("reloads = %d, want %d", reloads, tt.wantReloads)
			}
			if tt.wantNoLogs && len(lines) != 0 {
				t.Errorf("logs = %q, want none for a healthy first start", lines)
			}
		})
	}
}

// An edit made after the hosts file was loaded but before the watcher was
// supervised (web UI start, PMTU probing) is reloaded at the first ready.
func TestSuperviseWatcher_ReloadsAnEditMadeBetweenTheLoadAndSupervision(t *testing.T) {
	// Arrange
	path := filepath.Join(t.TempDir(), "hosts.yaml")
	if err := os.WriteFile(path, []byte("a"), 0o600); err != nil {
		t.Fatal(err)
	}
	baseline := &watchBaseline{}
	baseline.record([]string{path}) // the state the initial load read
	if err := os.WriteFile(path, []byte("edited"), 0o600); err != nil {
		t.Fatal(err)
	}
	h := newWatchHarness(t, fakeWatchRun{ready: true, stop: true})
	h.baseline = baseline
	reloads := 0

	// Act
	h.run([]string{path}, func() { reloads++ })

	// Assert
	if reloads != 1 {
		t.Fatalf("reloads = %d, want 1", reloads)
	}
}

// A reload that needs a full restart stops this watcher; an edit made before
// the next iteration's watcher is up is compared against what that reload
// read, not against the file as the new watcher first sees it.
func TestSuperviseWatcher_NextWatcherCatchesAnEditMadeDuringAFullReload(t *testing.T) {
	// Arrange
	path := filepath.Join(t.TempDir(), "hosts.yaml")
	if err := os.WriteFile(path, []byte("a"), 0o600); err != nil {
		t.Fatal(err)
	}
	baseline := &watchBaseline{}
	baseline.record([]string{path})
	first := newWatchHarness(t, fakeWatchRun{ready: true, stop: true, after: func(onChange func()) {
		if err := os.WriteFile(path, []byte("bb"), 0o600); err != nil {
			t.Error(err)
		}
		onChange() // the delivered change that triggers the full reload
	}})
	first.baseline = baseline
	reloads := 0
	first.run([]string{path}, func() { reloads++ })
	if err := os.WriteFile(path, []byte("ccc"), 0o600); err != nil { // during the restart
		t.Fatal(err)
	}
	second := newWatchHarness(t, fakeWatchRun{ready: true, stop: true})
	second.baseline = baseline

	// Act
	second.run([]string{path}, func() { reloads++ })

	// Assert
	if reloads != 2 {
		t.Fatalf("reloads = %d, want 2 (the delivered change and the one made during the restart)", reloads)
	}
}
