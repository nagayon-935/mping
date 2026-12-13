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
	"sync"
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

// Timeouts of the watch process's life; variables so tests can shorten them.
var (
	// watchProcessStopTimeout bounds how long the watch process may take to
	// exit once its stdin is closed, before it is killed.
	watchProcessStopTimeout = 2 * time.Second
	// watchProcessReadyTimeout bounds how long it may take to register its
	// first watches and say "ready".
	watchProcessReadyTimeout = 10 * time.Second
)

// maxWatchOutputLine bounds one line from the watch process (an error
// message is the longest thing it says).
const maxWatchOutputLine = 64 << 10

// watchChild is a started watch process as watchPathsViaProcess sees it.
type watchChild struct {
	stdin  io.WriteCloser
	stdout io.Reader
	stderr *limitedBuffer
	// wait reaps the process; call it only once stdout has been read to EOF.
	wait func() error
	kill func()
}

// startWatchChild starts `mping __watch`; a seam for tests.
var startWatchChild = func() (*watchChild, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(exe, watchProcessCommand)
	cmd.Env = webProcessEnv(os.Environ())
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderr := &limitedBuffer{max: 4 << 10}
	cmd.Stderr = stderr
	// The child runs as the real user from the fork on (see childSysProcAttr).
	if err := startUnprivileged(cmd, identity{uid: os.Getuid(), gid: os.Getgid(), keepGroups: true}); err != nil {
		return nil, fmt.Errorf("start: %w", err)
	}
	return &watchChild{
		stdin: stdin, stdout: stdout, stderr: stderr,
		wait: cmd.Wait,
		kill: func() { _ = cmd.Process.Kill() },
	}, nil
}

// childStderr is what the child wrote to its stderr, if anything.
func childStderr(c *watchChild) string {
	if c.stderr == nil {
		return ""
	}
	return strings.TrimSpace(c.stderr.String())
}

// childExit is what the reader goroutine learned when the child's stdout
// ended.
type childExit struct {
	scanErr error
	waitErr error
}

// watchPathsViaProcess has watcher.WatchPaths's contract, with the watching
// done by `mping __watch`. onChange and onReady run on the calling
// goroutine; the path set paths returns after each onChange is handed to
// the process before it looks for further changes.
//
// Writes to the child run on their own goroutine and the child is stopped
// by its own supervisor when ctx ends, so a child that stops reading its
// stdin cannot keep this function from returning. The child's stdout is
// read to EOF before it is reaped, so its last line (typically "error ...")
// is never lost.
func watchPathsViaProcess(ctx context.Context, paths func() []string, onChange, onReady func()) error {
	child, err := startWatchChild()
	if err != nil {
		return fmt.Errorf("watch process: %w", err)
	}
	quit := make(chan struct{})
	finished := make(chan struct{}) // the reader goroutine has reaped the child

	// terminate closes the child's stdin, its signal to exit, and kills it
	// if it does not.
	var once sync.Once
	terminate := func() {
		once.Do(func() {
			_ = child.stdin.Close()
			t := time.AfterFunc(watchProcessStopTimeout, child.kill)
			go func() {
				<-finished
				t.Stop()
			}()
		})
	}
	go func() { // supervisor
		select {
		case <-ctx.Done():
			terminate()
		case <-quit:
		}
	}()
	defer func() {
		close(quit)
		terminate()
		<-finished
	}()

	var exit childExit
	lines := make(chan string)
	go func() {
		defer close(finished)
		defer close(lines)
		sc := bufio.NewScanner(child.stdout)
		sc.Buffer(make([]byte, 0, 4096), maxWatchOutputLine)
	scan:
		for sc.Scan() {
			select {
			case lines <- sc.Text():
			case <-quit:
				break scan
			}
		}
		exit.scanErr = sc.Err()
		if exit.scanErr != nil {
			child.kill() // it is not speaking our protocol
		}
		_, _ = io.Copy(io.Discard, child.stdout) // never leave the child blocked on a full pipe
		exit.waitErr = child.wait()
	}()

	sendCh := make(chan []byte, 1)
	writeErr := make(chan error, 1)
	go func() {
		for {
			select {
			case b := <-sendCh:
				if _, err := child.stdin.Write(b); err != nil {
					writeErr <- err
					return
				}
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
		if len(b)+1 > maxWatchInputLine {
			return fmt.Errorf("watch process: the watched path set is too large (%d bytes, at most %d)", len(b)+1, maxWatchInputLine)
		}
		select {
		case sendCh <- append(b, '\n'):
			return nil
		default:
			// The child alternates with us, so the last set is long gone.
			return errors.New("watch process: it is not reading its input")
		}
	}
	if err := send(); err != nil {
		return err
	}

	readyTimer := time.NewTimer(watchProcessReadyTimeout)
	defer readyTimer.Stop()
	readyTimeout := readyTimer.C
	ready := false
	var sendFailure error
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-readyTimeout:
			return fmt.Errorf("watch process: not ready within %s", watchProcessReadyTimeout)
		case err := <-writeErr:
			// The child most likely died; what it said before is the better
			// report, so read on (killing it if it is merely stuck).
			sendFailure = fmt.Errorf("send paths: %w", err)
			writeErr = nil
			child.kill()
		case line, ok := <-lines:
			if !ok {
				err := errors.New("watch process exited unexpectedly")
				if detail := childStderr(child); detail != "" {
					err = fmt.Errorf("%w (%s)", err, detail)
				}
				return errors.Join(err, exit.scanErr, sendFailure)
			}
			switch line {
			case "ready":
				if ready {
					return errors.New("watch process: protocol error: ready twice")
				}
				ready = true
				readyTimeout = nil
				if onReady != nil {
					onReady()
				}
			case "change":
				if !ready {
					return errors.New("watch process: protocol error: change before ready")
				}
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
	// A parent that no longer reads our output is gone or stuck: stop
	// watching rather than carry on unheard.
	var outErr error
	say := func(line string) bool {
		if _, err := fmt.Fprintln(out, line); err != nil {
			outErr = fmt.Errorf("watch process: write: %w", err)
			cancel()
			return false
		}
		return true
	}
	onReady := func() { say("ready") }
	onChange := func() {
		if !say("change") {
			return
		}
		select {
		case current = <-sets:
		case <-ctx.Done():
		}
	}
	if err := watcher.WatchPaths(ctx, paths, onChange, onReady); err != nil {
		return fail(err)
	}
	if outErr != nil {
		return 1 // the parent cannot hear a report
	}
	if err := inputErr(); err != nil {
		return fail(err)
	}
	return 0
}
