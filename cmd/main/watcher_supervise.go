package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"sync"
	"time"
)

// Watcher restart policy. Variables so tests can script the watcher and skip
// the real waits.
var (
	watchPaths        = hostsWatchPaths
	watchSleep        = sleepCtx
	watchRetryInitial = time.Second
	watchRetryMax     = 30 * time.Second
	// watchHealthyAfter is how long a watcher must have run before its
	// failure resets the backoff to watchRetryInitial.
	watchHealthyAfter = time.Minute
)

// superviseWatcher runs the hosts-file watcher until ctx is cancelled,
// restarting it with exponential backoff whenever it fails (fsnotify errors
// such as queue overflow, or a watched directory that is briefly missing).
// Without this, one fsnotify error would leave auto-reload silently disabled
// for the rest of the run.
//
// A change the watcher never delivered would otherwise be lost: one made
// after the hosts file was last read but before a watcher was registered
// (startup, or the restart a full reload needs), or one still held in the
// debounce window when the watcher failed (queue overflow typically follows
// exactly such a burst).
// So baseline holds the watched files' size/mtime as of the last read (the
// initial load records it; each reload records it just before reading); once
// a watcher is registered, any difference from it triggers a reload. A nil
// baseline is recorded here, at the start of supervision.
func superviseWatcher(ctx context.Context, paths func() []string, baseline *watchBaseline, onFileChange func(), logCh chan<- string) {
	delay := watchRetryInitial
	if baseline == nil {
		baseline = &watchBaseline{}
	}
	if !baseline.known() {
		baseline.record(paths())
	}
	recovering := false
	// Stat before reloading: the reload then reads this state or a newer
	// one, so a later comparison can only over-report a change, never miss it.
	reload := func() {
		baseline.record(paths())
		onFileChange()
	}
	for {
		var readyAt time.Time
		onReady := func() {
			readyAt = time.Now()
			if recovering {
				recovering = false
				postLog(logCh, logLine("green", "Watcher restarted — auto-reload re-enabled"))
			}
			if baseline.changed(paths()) {
				reload()
			}
		}
		err := watchPaths(ctx, paths, reload, onReady)
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			err = errors.New("watcher stopped unexpectedly")
		}
		if !readyAt.IsZero() && time.Since(readyAt) >= watchHealthyAfter {
			delay = watchRetryInitial
		}
		recovering = true
		postLog(logCh, logLine("red", fmt.Sprintf("Watcher error: %v — auto-reload paused, retrying in %s", err, delay)))
		if !watchSleep(ctx, delay) {
			return
		}
		delay = min(delay*2, watchRetryMax)
	}
}

// sleepCtx waits for d, returning false early if ctx is cancelled first.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

type fileState struct {
	exists  bool
	size    int64
	modNano int64
}

// watchFingerprint is the size/mtime of each watched file at one instant. A
// nil fingerprint is "unknown" and never equals another.
type watchFingerprint map[string]fileState

func (f watchFingerprint) equal(other watchFingerprint) bool {
	return f != nil && other != nil && maps.Equal(f, other)
}

// fingerprintPaths stats paths as the invoking user (they are user-named
// files and mping may be setuid-root). When the privilege drop itself fails
// it returns nil, which compares unequal, so the caller errs on the side of
// reloading.
func fingerprintPaths(paths []string) watchFingerprint {
	fp := make(watchFingerprint, len(paths))
	err := asRealUser(func() error {
		for _, p := range paths {
			info, err := os.Stat(p)
			if err != nil {
				fp[p] = fileState{}
				continue
			}
			fp[p] = fileState{exists: true, size: info.Size(), modNano: info.ModTime().UnixNano()}
		}
		return nil
	})
	if err != nil {
		return nil
	}
	return fp
}

// watchBaseline is the watched files' state as of the last time the hosts
// file was read for the running configuration. It outlives one watcher: a
// full reload restarts the watcher, and the next one compares against it.
type watchBaseline struct {
	mu  sync.Mutex
	set bool
	fp  watchFingerprint
}

// record stores the current state of paths.
func (b *watchBaseline) record(paths []string) {
	fp := fingerprintPaths(paths)
	b.mu.Lock()
	defer b.mu.Unlock()
	b.set, b.fp = true, fp
}

func (b *watchBaseline) known() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.set
}

// changed reports whether paths differ from the recorded state; an unknown
// state on either side counts as a change.
func (b *watchBaseline) changed(paths []string) bool {
	now := fingerprintPaths(paths)
	b.mu.Lock()
	defer b.mu.Unlock()
	return !b.fp.equal(now)
}
