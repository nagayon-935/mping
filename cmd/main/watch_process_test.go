package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// watchCall runs watchPathsViaProcess in the background and reports each
// onReady/onChange, so a test can step through a real `mping __watch` child
// (the test binary, see TestMain).
type watchCall struct {
	ready, change chan struct{}
	done          chan error
	cancel        context.CancelFunc
}

func startWatchCall(t *testing.T, paths func() []string) *watchCall {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	c := &watchCall{
		ready:  make(chan struct{}, 4),
		change: make(chan struct{}, 4),
		done:   make(chan error, 1),
		cancel: cancel,
	}
	go func() {
		c.done <- watchPathsViaProcess(ctx, paths,
			func() { c.change <- struct{}{} },
			func() { c.ready <- struct{}{} })
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-c.done:
		case <-time.After(10 * time.Second):
			t.Error("watchPathsViaProcess did not return after cancel")
		}
	})
	return c
}

func waitSignal(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// writeUntilChange rewrites path until the watcher reports a change: the
// first write can land before the child's directory watch is effective on
// some backends only in theory, but retrying keeps the test free of sleeps.
func writeUntilChange(t *testing.T, path string, ch <-chan struct{}) {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for i := 0; ; i++ {
		if err := os.WriteFile(path, []byte(strings.Repeat("x", i+1)), 0o600); err != nil {
			t.Fatal(err)
		}
		select {
		case <-ch:
			return
		case <-time.After(time.Second):
		case <-deadline:
			t.Fatalf("no change reported for %s", path)
		}
	}
}

func TestWatchProcessReportsChangesAndFollowsNewPaths(t *testing.T) {
	// Arrange: a hosts file whose first change names an include that does
	// not exist yet, as an edit adding `include:` would.
	dir := t.TempDir()
	hosts := filepath.Join(dir, "hosts.yaml")
	include := filepath.Join(dir, "more.yaml")
	if err := os.WriteFile(hosts, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	set := []string{hosts}
	paths := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), set...)
	}
	c := startWatchCall(t, paths)
	waitSignal(t, c.ready, "the watch process to register its watches")

	// Act + Assert: a change to the hosts file reaches the parent.
	mu.Lock()
	set = []string{hosts, include}
	mu.Unlock()
	writeUntilChange(t, hosts, c.change)

	// The parent hands the child the path set it read after the change, so
	// creating the newly named include is reported too.
	writeUntilChange(t, include, c.change)
}

func TestWatchProcessCancelEndsTheChild(t *testing.T) {
	// Arrange
	dir := t.TempDir()
	hosts := filepath.Join(dir, "hosts.yaml")
	c := startWatchCall(t, func() []string { return []string{hosts} })
	waitSignal(t, c.ready, "ready")

	// Act
	c.cancel()

	// Assert: a cancelled watch is a clean stop, not an error.
	select {
	case err := <-c.done:
		if err != nil {
			t.Fatalf("watchPathsViaProcess after cancel = %v, want nil", err)
		}
		c.done <- nil // for the cleanup
	case <-time.After(10 * time.Second):
		t.Fatal("watchPathsViaProcess did not return after cancel")
	}
}

func TestWatchProcessSetupFailureIsReturnedToTheParent(t *testing.T) {
	// Arrange: a file in a directory that does not exist cannot be watched.
	missing := filepath.Join(t.TempDir(), "no-such-dir", "hosts.yaml")

	// Act
	err := watchPathsViaProcess(context.Background(),
		func() []string { return []string{missing} }, func() {}, func() {})

	// Assert: the child's error comes back so superviseWatcher can retry.
	if err == nil || !strings.Contains(err.Error(), "no-such-dir") {
		t.Fatalf("watchPathsViaProcess = %v, want the child's watch error", err)
	}
}

func TestWatchProcessDropsPrivilegesBeforeReadingAnyInput(t *testing.T) {
	// Arrange: the drop fails; the process must not go on to watch.
	orig := dropWatchProcess
	t.Cleanup(func() { dropWatchProcess = orig })
	var gotUID, gotGID int
	dropWatchProcess = func(uid, gid int) error {
		gotUID, gotGID = uid, gid
		return errors.New("drop refused")
	}
	in := &countingReader{r: strings.NewReader(`["/tmp/hosts.yaml"]` + "\n")}
	var out bytes.Buffer

	// Act
	code := runWatchProcess(in, &out)

	// Assert
	if code == 0 || !strings.HasPrefix(out.String(), "error ") || !strings.Contains(out.String(), "drop refused") {
		t.Fatalf("runWatchProcess = %d %q, want an error report", code, out.String())
	}
	if gotUID != os.Getuid() || gotGID != os.Getgid() {
		t.Fatalf("dropped to %d:%d, want the real IDs %d:%d", gotUID, gotGID, os.Getuid(), os.Getgid())
	}
	if in.n != 0 {
		t.Fatalf("read %d bytes of input before the privilege drop", in.n)
	}
}

func TestWatchProcessRejectsMalformedInput(t *testing.T) {
	// Arrange
	orig := dropWatchProcess
	t.Cleanup(func() { dropWatchProcess = orig })
	dropWatchProcess = func(int, int) error { return nil }
	var out bytes.Buffer

	// Act
	code := runWatchProcess(strings.NewReader("not json\n"), &out)

	// Assert
	if code == 0 || !strings.HasPrefix(out.String(), "error ") {
		t.Fatalf("runWatchProcess = %d %q, want an error report", code, out.String())
	}
}

func TestWatchProcessExitsQuietlyWhenTheParentGoesAway(t *testing.T) {
	// Arrange: EOF before any path set, as when mping exits at once.
	orig := dropWatchProcess
	t.Cleanup(func() { dropWatchProcess = orig })
	dropWatchProcess = func(int, int) error { return nil }
	var out bytes.Buffer

	// Act
	code := runWatchProcess(strings.NewReader(""), &out)

	// Assert
	if code != 0 || out.Len() != 0 {
		t.Fatalf("runWatchProcess = %d %q, want a silent exit 0", code, out.String())
	}
}

func TestHostsWatcherUsesASeparateProcessOnlyWhenSetuid(t *testing.T) {
	cases := []struct {
		name                 string
		uid, euid, gid, egid int
		want                 bool
	}{
		{"ordinary run", 501, 501, 20, 20, false},
		{"sudo", 0, 0, 0, 0, false},
		{"setuid root", 501, 0, 20, 20, true},
		{"setgid", 501, 501, 20, 0, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := watchNeedsProcess(tc.uid, tc.euid, tc.gid, tc.egid); got != tc.want {
				t.Fatalf("watchNeedsProcess = %v, want %v", got, tc.want)
			}
		})
	}
}

// countingReader counts the bytes read through it.
type countingReader struct {
	r io.Reader
	n int
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += n
	return n, err
}
