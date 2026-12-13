package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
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

func TestSuperviseWatcher_RestartsAfterRuntimeErrorAndAnnouncesRecovery(t *testing.T) {
	// Arrange
	h := newWatchHarness(t,
		fakeWatchRun{ready: true, err: errors.New("fsnotify: queue overflow")},
		fakeWatchRun{ready: true, stop: true},
	)

	// Act
	lines := h.run(nil, func() {})

	// Assert
	if h.calls != 2 {
		t.Fatalf("watchPaths calls = %d, want 2", h.calls)
	}
	if countContaining(lines, "queue overflow") != 1 || countContaining(lines, "retrying in 1s") != 1 {
		t.Errorf("missing error/retry log, got %q", lines)
	}
	if countContaining(lines, "auto-reload re-enabled") != 1 {
		t.Errorf("missing recovery log, got %q", lines)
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

func TestSuperviseWatcher_BackoffDoublesUpToMaxWhileSetupKeepsFailing(t *testing.T) {
	// Arrange: five setup failures never reach onReady.
	setupErr := errors.New("watch directory: no such file")
	h := newWatchHarness(t,
		fakeWatchRun{err: setupErr}, fakeWatchRun{err: setupErr},
		fakeWatchRun{err: setupErr}, fakeWatchRun{err: setupErr},
		fakeWatchRun{err: setupErr},
	)

	// Act
	h.run(nil, func() {})

	// Assert
	want := []time.Duration{1 * time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 8 * time.Second}
	if len(h.sleeps) != len(want) {
		t.Fatalf("sleeps = %v, want %v", h.sleeps, want)
	}
	for i := range want {
		if h.sleeps[i] != want[i] {
			t.Fatalf("sleeps = %v, want %v", h.sleeps, want)
		}
	}
}

func TestSuperviseWatcher_BackoffResetsAfterHealthyRun(t *testing.T) {
	// Arrange
	setupErr := errors.New("setup failed")
	h := newWatchHarness(t,
		fakeWatchRun{err: setupErr},                     // sleep 1s
		fakeWatchRun{err: setupErr},                     // sleep 2s
		fakeWatchRun{ready: true, err: errors.New("x")}, // healthy run → reset, sleep 1s
	)
	watchHealthyAfter = 0

	// Act
	h.run(nil, func() {})

	// Assert
	want := []time.Duration{time.Second, 2 * time.Second, time.Second}
	if len(h.sleeps) != 3 || h.sleeps[0] != want[0] || h.sleeps[1] != want[1] || h.sleeps[2] != want[2] {
		t.Fatalf("sleeps = %v, want %v", h.sleeps, want)
	}
}

func TestSuperviseWatcher_UnexpectedNilReturnIsRetried(t *testing.T) {
	// Arrange: nil without cancellation means the event channels closed.
	h := newWatchHarness(t,
		fakeWatchRun{ready: true, err: nil},
		fakeWatchRun{ready: true, stop: true},
	)

	// Act
	lines := h.run(nil, func() {})

	// Assert
	if h.calls != 2 || countContaining(lines, "stopped unexpectedly") != 1 {
		t.Errorf("calls = %d, logs = %q", h.calls, lines)
	}
}

func TestSuperviseWatcher_ReloadsWhenFileChangedDuringOutage(t *testing.T) {
	// Arrange
	path := filepath.Join(t.TempDir(), "hosts.yaml")
	if err := os.WriteFile(path, []byte("hosts: [a]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	edit := func() {
		if err := os.WriteFile(path, []byte("hosts: [a, b]\n"), 0o600); err != nil {
			t.Error(err)
		}
	}
	h := newWatchHarness(t,
		fakeWatchRun{ready: true, err: errors.New("boom")},
		fakeWatchRun{before: edit, ready: true, stop: true},
	)
	reloads := 0

	// Act
	h.run([]string{path}, func() { reloads++ })

	// Assert
	if reloads != 1 {
		t.Errorf("reloads = %d, want 1", reloads)
	}
}

func TestSuperviseWatcher_NoReloadWhenFilesUnchangedDuringOutage(t *testing.T) {
	// Arrange
	path := filepath.Join(t.TempDir(), "hosts.yaml")
	if err := os.WriteFile(path, []byte("hosts: [a]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	h := newWatchHarness(t,
		fakeWatchRun{ready: true, err: errors.New("boom")},
		fakeWatchRun{ready: true, stop: true},
	)
	reloads := 0

	// Act
	h.run([]string{path}, func() { reloads++ })

	// Assert
	if reloads != 0 {
		t.Errorf("reloads = %d, want 0", reloads)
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

func TestSuperviseWatcher_ReloadsChangeLostInDebounceWindow(t *testing.T) {
	// Arrange: the file changes while the watcher holds the event in its
	// debounce window, then the watcher fails (queue overflow typically
	// follows exactly such a burst) before calling onChange.
	dir := t.TempDir()
	path := writeTestFile(t, dir, "hosts.yaml", "hosts: [a]\n")
	h := newWatchHarness(t,
		fakeWatchRun{ready: true, after: func(func()) {
			writeTestFile(t, dir, "hosts.yaml", "hosts: [a, b]\n")
		}, err: errors.New("fsnotify: queue overflow")},
		fakeWatchRun{ready: true, stop: true},
	)
	reloads := 0

	// Act
	h.run([]string{path}, func() { reloads++ })

	// Assert
	if reloads != 1 {
		t.Errorf("reloads = %d, want 1 (the change was never delivered)", reloads)
	}
}

func TestSuperviseWatcher_DeliveredChangeIsNotReloadedAgainOnRecovery(t *testing.T) {
	// Arrange: the watcher delivers the change, then fails.
	dir := t.TempDir()
	path := writeTestFile(t, dir, "hosts.yaml", "hosts: [a]\n")
	h := newWatchHarness(t,
		fakeWatchRun{ready: true, after: func(onChange func()) {
			writeTestFile(t, dir, "hosts.yaml", "hosts: [a, b]\n")
			onChange()
		}, err: errors.New("boom")},
		fakeWatchRun{ready: true, stop: true},
	)
	reloads := 0

	// Act
	h.run([]string{path}, func() { reloads++ })

	// Assert
	if reloads != 1 {
		t.Errorf("reloads = %d, want 1 (delivered once, nothing new at recovery)", reloads)
	}
}

func TestSuperviseWatcher_ReloadsChangeMadeBeforeTheFirstWatcherIsReady(t *testing.T) {
	// Arrange: hosts is edited after mping loaded it but before the first
	// watcher has registered its watches (a `mping __watch` child takes a
	// moment to start).
	dir := t.TempDir()
	path := writeTestFile(t, dir, "hosts.yaml", "hosts: [a]\n")
	h := newWatchHarness(t,
		fakeWatchRun{before: func() {
			writeTestFile(t, dir, "hosts.yaml", "hosts: [a, b]\n")
		}, ready: true, stop: true},
	)
	reloads := 0

	// Act
	lines := h.run([]string{path}, func() { reloads++ })

	// Assert
	if reloads != 1 {
		t.Errorf("reloads = %d, want 1 (the edit predates the watches)", reloads)
	}
	if len(lines) != 0 {
		t.Errorf("logs = %q, want none for a healthy first start", lines)
	}
}

func TestSuperviseWatcher_NoReloadWhenNothingChangedBeforeTheFirstWatcherIsReady(t *testing.T) {
	// Arrange
	path := writeTestFile(t, t.TempDir(), "hosts.yaml", "hosts: [a]\n")
	h := newWatchHarness(t, fakeWatchRun{ready: true, stop: true})
	reloads := 0

	// Act
	h.run([]string{path}, func() { reloads++ })

	// Assert
	if reloads != 0 {
		t.Errorf("reloads = %d, want 0", reloads)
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
