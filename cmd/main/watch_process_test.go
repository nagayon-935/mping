package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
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

// writeUntilChange rewrites path until the watcher reports a change. The
// first write can precede the child's registration of path's directory, so
// a later one is what gets reported; the caller must know no other change
// can be pending, or this would return on that one.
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
	// Arrange: the hosts file's directory is watched from the start; the
	// include lives in a second directory the child knows nothing about.
	root := t.TempDir()
	hostsDir, includeDir := filepath.Join(root, "hosts"), filepath.Join(root, "inc")
	for _, d := range []string{hostsDir, includeDir} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	hosts := filepath.Join(hostsDir, "hosts.yaml")
	include := filepath.Join(includeDir, "more.yaml")
	if err := os.WriteFile(hosts, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	set := []string{hosts}
	calls := 0
	sent := make(chan struct{}, 8) // one per path set handed to the child
	paths := func() []string {
		mu.Lock()
		defer mu.Unlock()
		calls++
		sent <- struct{}{}
		return append([]string(nil), set...)
	}
	c := startWatchCall(t, paths)
	waitSignal(t, sent, "the initial path set")
	waitSignal(t, c.ready, "the watch process to register its watches")

	// Act: one edit to the hosts file, which now names the include (as an
	// `include:` edit would).
	mu.Lock()
	set = []string{hosts, include}
	mu.Unlock()
	if err := os.WriteFile(hosts, []byte("include: [../inc/more.yaml]\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Assert: that edit is reported once, and the parent then hands the
	// child the path set it reads after it.
	waitSignal(t, c.change, "the change to the hosts file")
	waitSignal(t, sent, "the path set sent after the change")
	// Wait past the child's debounce window (200ms): a duplicate report
	// would arrive within it, and would otherwise satisfy the include check
	// below by itself.
	select {
	case <-c.change:
		t.Fatal("a second change was reported for a single edit")
	case <-time.After(600 * time.Millisecond):
	}

	// Only the include can be reported now: nothing else is touched.
	writeUntilChange(t, include, c.change)
}

func TestWatchPathsViaProcessCancelReturnsNil(t *testing.T) {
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

func TestWatchProcessExitsByItselfWhenItsStdinCloses(t *testing.T) {
	// Arrange: run the real child directly, so nothing but its own logic
	// (no kill) can end it.
	dir := t.TempDir()
	hosts := filepath.Join(dir, "hosts.yaml")
	cmd := exec.Command(os.Args[0], watchProcessCommand)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := startUnprivileged(cmd, identity{uid: os.Getuid(), gid: os.Getgid(), keepGroups: true}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() }) // only if the test failed before Wait
	if _, err := io.WriteString(stdin, `["`+hosts+`"]`+"\n"); err != nil {
		t.Fatal(err)
	}
	r := bufio.NewReader(stdout)
	if line, err := r.ReadString('\n'); err != nil || line != "ready\n" {
		t.Fatalf("first line = %q, %v; want ready", line, err)
	}

	// Act
	_ = stdin.Close()

	// Assert: it ends on its own, successfully.
	waited := make(chan error, 1)
	go func() {
		_, _ = io.Copy(io.Discard, r)
		waited <- cmd.Wait()
	}()
	select {
	case err := <-waited:
		if err != nil {
			t.Fatalf("watch process exit = %v, want status 0", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the watch process did not exit after its stdin closed")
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
	dropWatchProcess = func() error { return errors.New("drop refused") }
	in := &countingReader{r: strings.NewReader(`["/tmp/hosts.yaml"]` + "\n")}
	var out bytes.Buffer

	// Act
	code := runWatchProcess(in, &out)

	// Assert
	if code == 0 || !strings.HasPrefix(out.String(), "error ") || !strings.Contains(out.String(), "drop refused") {
		t.Fatalf("runWatchProcess = %d %q, want an error report", code, out.String())
	}
	if in.n != 0 {
		t.Fatalf("read %d bytes of input before the privilege drop", in.n)
	}
}

func TestWatchProcessRejectsMalformedInput(t *testing.T) {
	// Arrange
	orig := dropWatchProcess
	t.Cleanup(func() { dropWatchProcess = orig })
	dropWatchProcess = func() error { return nil }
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
	dropWatchProcess = func() error { return nil }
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
