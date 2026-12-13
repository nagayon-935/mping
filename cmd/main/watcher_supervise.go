package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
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
// before the first watcher was registered, one made while no watcher was
// running, or one still held in the debounce window when the watcher failed
// (queue overflow typically follows exactly such a burst).
// So the watched files' size/mtime are recorded when supervision starts and
// just before each delivered change is applied; once a watcher is registered,
// any difference from that record triggers a reload.
func superviseWatcher(ctx context.Context, paths func() []string, onFileChange func(), logCh chan<- string) {
	delay := watchRetryInitial
	// Taken before the first watcher starts, which is after the caller's
	// initial load: an edit made before that watcher registers its watches
	// is then caught at its first ready, like one made during an outage.
	applied := fingerprintPaths(paths()) // files as of the last state handed to a reload
	recovering := false
	// Stat before reloading: the reload then reads this state or a newer
	// one, so a later comparison can only over-report a change, never miss it.
	reload := func() {
		applied = fingerprintPaths(paths())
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
			if !applied.equal(fingerprintPaths(paths())) {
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
