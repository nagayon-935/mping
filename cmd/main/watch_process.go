package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/nagayon-935/mping/internal/privilege"
	"github.com/nagayon-935/mping/internal/watcher"
)

// The hosts-file watcher registers user-named directories with fsnotify,
// whose backends open them (kqueue on macOS opens the directory and its
// entries) long after the Add call, so no AsRealUser section can cover it.
// A setuid mping therefore watches from a separate process that has dropped
// to the invoking user for good: the kernel then checks every open the
// backend makes against that user.
//
// The two talk in lines. mping writes the watched path set as a JSON array,
// first at start and again after each change it has applied; the process
// writes "ready" once its watches are registered, "change" for each
// debounced burst (then waits for the next path set), or "error <message>"
// before it exits on a watch failure. It exits when its stdin reaches EOF.

// watchProcessCommand is the hidden subcommand the watcher runs as.
const watchProcessCommand = "__watch"

// setuidRun records, before any AsRealUser section can change the effective
// IDs, whether mping runs setuid/setgid.
var setuidRun = watchNeedsProcess(os.Getuid(), os.Geteuid(), os.Getgid(), os.Getegid())

// watchNeedsProcess reports whether the watcher must run in its own process:
// only when the effective IDs differ from the real ones. Under sudo or with
// file capabilities the user-named files are opened with mping's own IDs
// anyway (see privilege.AsRealUser), so the watcher stays in-process.
func watchNeedsProcess(uid, euid, gid, egid int) bool {
	return uid != euid || gid != egid
}

// hostsWatchPaths is watcher.WatchPaths, run in a dropped process when
// mping is setuid.
func hostsWatchPaths(ctx context.Context, paths func() []string, onChange, onReady func()) error {
	if setuidRun {
		return watchPathsViaProcess(ctx, paths, onChange, onReady)
	}
	return watcher.WatchPaths(ctx, paths, onChange, onReady)
}

// watchProcessStopTimeout bounds how long the watch process may take to
// exit once its stdin is closed.
const watchProcessStopTimeout = 2 * time.Second

// watchPathsViaProcess has watcher.WatchPaths's contract, with the watching
// done by `mping __watch`. onChange and onReady run on the calling
// goroutine; the path set paths returns after each onChange is handed to
// the process before it looks for further changes.
func watchPathsViaProcess(ctx context.Context, paths func() []string, onChange, onReady func()) (err error) {
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("watch process: %w", err)
	}
	cmd := exec.Command(exe, watchProcessCommand)
	cmd.Env = webProcessEnv(os.Environ())
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("watch process: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("watch process: %w", err)
	}
	stderr := &limitedBuffer{max: 4 << 10}
	cmd.Stderr = stderr
	if err := startUnprivileged(cmd, identity{uid: os.Getuid(), gid: os.Getgid()}); err != nil {
		return fmt.Errorf("watch process: start: %w", err)
	}
	exited := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(exited)
	}()
	quit := make(chan struct{})
	defer func() {
		close(quit)
		_ = stdin.Close()
		select {
		case <-exited:
		case <-time.After(watchProcessStopTimeout):
			_ = cmd.Process.Kill()
			<-exited
		}
	}()

	lines := make(chan string)
	go func() {
		defer close(lines)
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			select {
			case lines <- sc.Text():
			case <-quit:
				return
			}
		}
	}()
	send := func() error {
		b, err := json.Marshal(paths())
		if err != nil {
			return fmt.Errorf("watch process: %w", err)
		}
		if _, err := stdin.Write(append(b, '\n')); err != nil {
			return fmt.Errorf("watch process: send paths: %w", err)
		}
		return nil
	}
	if err := send(); err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case line, ok := <-lines:
			if !ok {
				err := errors.New("watch process exited unexpectedly")
				if detail := strings.TrimSpace(stderr.String()); detail != "" {
					err = fmt.Errorf("%w (%s)", err, detail)
				}
				return err
			}
			switch line {
			case "ready":
				if onReady != nil {
					onReady()
				}
			case "change":
				onChange()
				if err := send(); err != nil {
					return err
				}
			default:
				if msg, ok := strings.CutPrefix(line, "error "); ok {
					return errors.New(msg)
				}
				return fmt.Errorf("watch process: unexpected output %q", line)
			}
		}
	}
}

// dropWatchProcess is privilege.DropToRealUser, which keeps the invoking
// user's supplementary groups so the watches see what mping itself reads; a
// seam for tests.
var dropWatchProcess = privilege.DropToRealUser

// maxWatchInputLine bounds one path-set line from mping.
const maxWatchInputLine = 1 << 20

// runWatchProcess is `mping __watch`: drop to the real user for good, then
// watch the path sets read from in and report on out (see the protocol
// above). It returns the process exit code.
func runWatchProcess(in io.Reader, out io.Writer) int {
	fail := func(err error) int {
		fmt.Fprintf(out, "error %v\n", err)
		return 1
	}
	// Anyone who can run the setuid binary can run `mping __watch`, so the
	// drop is unconditional and comes before any input is read.
	if err := dropWatchProcess(); err != nil {
		return fail(fmt.Errorf("watch process: %w", err))
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sets := make(chan []string)
	readErr := make(chan error, 1)
	go func() {
		defer cancel() // EOF or bad input: stop watching
		sc := bufio.NewScanner(in)
		sc.Buffer(make([]byte, 0, 4096), maxWatchInputLine)
		for sc.Scan() {
			var set []string
			if err := json.Unmarshal(sc.Bytes(), &set); err != nil {
				readErr <- fmt.Errorf("watch process: bad path set: %w", err)
				return
			}
			select {
			case sets <- set:
			case <-ctx.Done():
				return
			}
		}
		if err := sc.Err(); err != nil {
			readErr <- fmt.Errorf("watch process: read: %w", err)
		}
	}()
	inputErr := func() error {
		select {
		case err := <-readErr:
			return err
		default:
			return nil
		}
	}

	var current []string
	select {
	case current = <-sets:
	case <-ctx.Done():
		if err := inputErr(); err != nil {
			return fail(err)
		}
		return 0
	}
	// paths, onChange and onReady all run on WatchPaths's goroutine, so
	// current needs no lock.
	paths := func() []string { return current }
	onReady := func() { fmt.Fprintln(out, "ready") }
	onChange := func() {
		fmt.Fprintln(out, "change")
		select {
		case current = <-sets:
		case <-ctx.Done():
		}
	}
	if err := watcher.WatchPaths(ctx, paths, onChange, onReady); err != nil {
		return fail(err)
	}
	if err := inputErr(); err != nil {
		return fail(err)
	}
	return 0
}
