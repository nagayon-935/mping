package remote

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"
)

// Process is the ssh process a Conn talks to.
type Process struct {
	Stdin  io.WriteCloser
	Stdout io.Reader
	Stderr func() string // what it has written to stderr, or the end of it
	// Wait reaps the process and returns its exit code, -1 when it was
	// killed. It is called once, after Stdout has been read to its end.
	Wait func() int
	Kill func()
}

// Failure is why a connection ended without being asked to.
type Failure struct {
	Code    string // of the Error behind it, "" when ssh or the shell failed
	Exit    int    // the process's exit code, -1 when mping killed it
	Message string
}

func (f *Failure) Error() string { return f.Message }

type connLimits struct {
	hello     time.Duration // from the start of ssh, which connects first
	ready     time.Duration
	heartbeat time.Duration
	grace     time.Duration // between closing stdin and killing
}

var defaultConnLimits = connLimits{hello: 15 * time.Second, ready: 10 * time.Second, heartbeat: heartbeatInterval, grace: stopGrace}

// Conn is one connection to a probe: from starting ssh to its end.
type Conn struct {
	Start    func() (*Process, error)
	Targets  []Target
	Settings Start
	Ingest   *Ingest
	OnReady  func() // optional; called once the probe is measuring

	limits connLimits // zero: the defaults; set by tests
}

// Run starts the probe and applies its results until ctx is cancelled, which
// is a clean end and returns nil, or the connection fails, which returns a
// *Failure. The process is gone and Ingest disconnected when it returns.
func (c *Conn) Run(ctx context.Context) error {
	defer c.Ingest.Disconnect()
	c.limits = cmp.Or(c.limits, defaultConnLimits)
	lines, err := c.startLines()
	if err != nil {
		return &Failure{Code: CodeInput, Exit: -1, Message: err.Error()}
	}
	p, err := c.Start()
	if err != nil {
		return &Failure{Exit: -1, Message: err.Error()}
	}

	// The reader owns Stdout: it passes messages on until the first error,
	// then drains the rest, so that the process is never stuck writing, and
	// reaps it.
	messages := make(chan Message)
	abandoned := make(chan struct{}) // messages is no longer received from
	var readErr error                // valid once messages is closed
	var exit int                     // valid once exited is closed
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		readErr = readMessages(p.Stdout, messages, abandoned)
		close(messages)
		_, _ = io.Copy(io.Discard, p.Stdout)
		exit = p.Wait()
	}()

	// The writer has Stdin to itself, so a stalled connection cannot hold
	// up reading. Closing Stdin ends it.
	greeted := make(chan struct{})
	var writer sync.WaitGroup
	stopWriting := make(chan struct{})
	writer.Go(func() { c.write(p.Stdin, lines, greeted, stopWriting) })

	runErr := c.receive(ctx, messages, greeted)
	if runErr != nil {
		close(abandoned)
	}

	close(stopWriting)
	_ = p.Stdin.Close()
	kill := time.AfterFunc(c.limits.grace, p.Kill)
	if runErr == nil {
		// Asked to stop: the probe still reports what it had in flight.
		for m := range messages {
			if c.Ingest.Apply(m) != nil {
				close(abandoned)
				break
			}
		}
	}
	<-exited
	kill.Stop()
	writer.Wait()

	switch {
	case runErr == nil:
		return nil
	case errors.Is(runErr, errEnded):
		return explainEnd(readErr, exit, p.Stderr(), answered(greeted))
	default:
		return explainFailure(runErr, exit)
	}
}

// startLines encodes what the probe is told once it has said hello.
func (c *Conn) startLines() ([][]byte, error) {
	var lines [][]byte
	for _, m := range SplitTargets(c.Targets) {
		b, err := Encode(m)
		if err != nil {
			return nil, err
		}
		lines = append(lines, b)
	}
	b, err := Encode(&c.Settings)
	if err != nil {
		return nil, err
	}
	return append(lines, b), nil
}

func readMessages(stdout io.Reader, messages chan<- Message, abandoned <-chan struct{}) error {
	r := NewReportReader(stdout)
	for {
		m, err := r.Next()
		if err != nil {
			return err
		}
		select {
		case messages <- m:
		case <-abandoned:
			return nil
		}
	}
}

// write sends the plan after the probe's hello, and heartbeats from then on.
// A write error needs no report: the reader sees the process end.
func (c *Conn) write(stdin io.Writer, lines [][]byte, greeted, stop <-chan struct{}) {
	select {
	case <-greeted:
	case <-stop:
		return
	}
	for _, line := range lines {
		if _, err := stdin.Write(line); err != nil {
			return
		}
	}
	beat, err := Encode(&Heartbeat{})
	if err != nil {
		return
	}
	ticker := time.NewTicker(c.limits.heartbeat)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			if _, err := stdin.Write(beat); err != nil {
				return
			}
		case <-stop:
			return
		}
	}
}

var errEnded = errors.New("the process ended")

// receive applies reports until ctx is cancelled (nil), the output ends or
// turns out not to be the protocol (errEnded), or the probe misbehaves.
func (c *Conn) receive(ctx context.Context, messages <-chan Message, greeted chan<- struct{}) error {
	limit := time.NewTimer(c.limits.hello)
	defer limit.Stop()
	late := fmt.Errorf("no answer from the remote probe within %s", c.limits.hello)
	// An unresolved target can spend a full interval waiting to retry, then
	// up to five seconds resolving before reporting. Leave room for that
	// and report delivery even at the longest supported interval.
	reportLimit := time.Duration(c.Settings.IntervalMS)*time.Millisecond + 30*time.Second
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-limit.C:
			if ctx.Err() != nil {
				return nil
			}
			return late
		case m, ok := <-messages:
			if !ok {
				return errEnded
			}
			if err := c.Ingest.Apply(m); err != nil {
				return err
			}
			switch m := m.(type) {
			case *Hello:
				if err := c.checkFeatures(m); err != nil {
					return err
				}
				close(greeted)
				limit.Reset(c.limits.ready)
				late = fmt.Errorf("the remote probe did not start measuring within %s", c.limits.ready)
			case *Ready:
				limit.Reset(reportLimit)
				late = fmt.Errorf("no reports from the remote probe for %s", reportLimit)
				if c.OnReady != nil {
					c.OnReady()
				}
			case *Ping, *TargetMeta, *Route:
				limit.Reset(reportLimit)
			}
		}
	}
}

// checkFeatures refuses a probe that does not know a setting it would need:
// it could only reject it, or worse, measure something else.
func (c *Conn) checkFeatures(hello *Hello) error {
	s := &c.Settings
	for _, need := range []struct {
		used          bool
		feature, what string
	}{
		{s.Route != RouteOff, FeatureRoute, "-M/-T"},
		{s.Interface != "" || s.Source != "", FeatureBind, "interface/source in probes:"},
	} {
		if need.used && !slices.Contains(hello.Features, need.feature) {
			version := ""
			if hello.Version != "" {
				version = " " + hello.Version
			}
			return fmt.Errorf("the remote mping%s is too old for %s: update it", version, need.what)
		}
	}
	return nil
}

func answered(greeted <-chan struct{}) bool {
	select {
	case <-greeted:
		return true
	default:
		return false
	}
}

// explainFailure says why mping gave up on a probe that was still connected.
func explainFailure(err error, exit int) *Failure {
	var reported *Error
	if errors.As(err, &reported) {
		return &Failure{Code: reported.Code, Exit: exit, Message: "the remote probe failed: " + reported.Message}
	}
	return &Failure{Code: CodeProtocol, Exit: exit, Message: err.Error()}
}

// explainEnd says why the output ended before mping asked for it.
// greeted says whether the probe had said hello.
func explainEnd(readErr error, exit int, stderr string, greeted bool) *Failure {
	f := &Failure{Exit: exit}
	detail := lastLine(stderr)
	switch exit {
	case exitSSH:
		f.Message = "ssh failed"
	case exitNotFound:
		f.Message = "mping was not found on the remote host (it must be on the PATH of non-interactive ssh commands)"
	case exitNotExecutable:
		f.Message = "mping cannot be executed on the remote host"
	case ExitRawSocket:
		f.Code, f.Message = CodeRawSocket, "the remote mping cannot open a raw ICMP socket (run install.sh there)"
	case ExitInput:
		f.Code, f.Message = CodeInput, "the remote mping rejected its instructions"
	case ExitOverflow:
		f.Code, f.Message = CodeOverflow, "the connection was too slow for the results"
	case ExitHeartbeat:
		f.Code, f.Message = CodeHeartbeat, "the remote mping lost contact"
	default:
		switch {
		case readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF):
			f.Code = CodeProtocol
			f.Message = fmt.Sprintf("unexpected output from the remote host: its mping may lack remote probe support, or its shell prints something on login (%v)", readErr)
		case exit < 0:
			f.Message = "the ssh process on this host was killed"
		case !greeted:
			f.Message = fmt.Sprintf("the remote host did not start a probe (exit code %d); its mping may be too old", exit)
		default:
			f.Message = fmt.Sprintf("the remote mping ended unexpectedly (exit code %d)", exit)
		}
	}
	if detail != "" {
		f.Message += ": " + detail
	}
	return f
}

// lastLine is the last line of s with any text: ssh's own message comes
// after the banners a server may send.
func lastLine(s string) string {
	lines := strings.FieldsFunc(s, func(r rune) bool { return r == '\n' || r == '\r' })
	for i := len(lines) - 1; i >= 0; i-- {
		if text := strings.TrimSpace(Text(lines[i])); text != "" {
			return text
		}
	}
	return ""
}

// TailBuffer keeps the last bytes written to it, for a process's stderr. It
// accepts everything, so the process never blocks on it.
type TailBuffer struct {
	mu  sync.Mutex
	buf []byte
}

const tailBufferSize = 4 << 10

func (b *TailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf = append(b.buf, p[max(0, len(p)-tailBufferSize):]...)
	if extra := len(b.buf) - tailBufferSize; extra > 0 {
		b.buf = append(b.buf[:0], b.buf[extra:]...)
	}
	return len(p), nil
}

func (b *TailBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf)
}
