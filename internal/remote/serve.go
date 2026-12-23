package remote

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/nagayon-935/mping/internal/stats"
)

// Exit codes of `mping __probe`. ssh passes them on, so mping can tell why a
// probe ended even when its Error never arrived. 126 and 127 are the remote
// shell's, 255 is ssh's own.
const (
	ExitOK        = 0
	ExitFailure   = 1
	ExitInput     = 11
	ExitRawSocket = 12
	ExitOverflow  = 13
	ExitHeartbeat = 14

	exitNotExecutable = 126
	exitNotFound      = 127
	exitSSH           = 255
)

var exitCodes = map[string]int{
	CodeInput:     ExitInput,
	CodeRawSocket: ExitRawSocket,
	CodeOverflow:  ExitOverflow,
	CodeHeartbeat: ExitHeartbeat,
	CodeInternal:  ExitFailure,
}

const (
	heartbeatInterval = 5 * time.Second
	// heartbeatTimeout is longer than ssh on mping's side takes to notice a
	// dead connection (see ServerAliveInterval), so mping gives up first.
	heartbeatTimeout = 20 * time.Second
	stopGrace        = 2 * time.Second
)

// Probe is the remote side: it measures what it is told on its input and
// reports on its output.
type Probe struct {
	Version string
	// Measure starts measuring the plan, reporting through r, and returns
	// the function that stops and joins the measurement. An *Error it returns
	// is reported as it is, any other error as CodeRawSocket.
	Measure func(plan *Plan, r *Reporter) (stop func(), err error)

	heartbeatTimeout, stopGrace time.Duration // 0: the defaults; set by tests
}

// Reporter sends what a measurement observes. Its methods never block.
type Reporter struct {
	sender  *sender
	started time.Time
	epoch   uint64
}

// Observe reports every ping outcome recorded on t, as those of target id.
func (r *Reporter) Observe(id uint32, t *stats.TargetStats) {
	t.SetProbeObserver(func(e stats.ProbeEvent) { r.sender.add(NewEvent(id, r.epoch, r.started, e)) })
}

// Meta reports a target's metadata, learned at the given time.
func (r *Reporter) Meta(m TargetMeta, at time.Time) {
	m.At = max(0, at.Sub(r.started))
	m.ASN, m.Country, m.Org, m.PTR = Text(m.ASN), Text(m.Country), Text(m.Org), Text(m.PTR)
	r.sender.send(&m)
}

// Route reports a target's route snapshot, taken at the given time.
func (r *Reporter) Route(id uint32, view stats.RouteView, at time.Time) {
	r.sender.addRoute(NewRoute(id, r.epoch, r.started, at, view))
}

// Serve runs the probe until its input ends, ctx is cancelled, or something
// fails, and returns the process exit code. It returns even when in or out
// is stuck, leaving goroutines behind: the process is expected to exit.
func (p *Probe) Serve(ctx context.Context, in io.Reader, out io.Writer) int {
	started := time.Now()
	s := newSender(out)
	go s.run()
	s.send(&Hello{Protocol: ProtocolVersion, Version: Text(p.Version), Features: []string{FeaturePing, FeatureRoute, FeatureBind}})

	stop, failure := p.serve(ctx, in, s, started)

	grace := cmp.Or(p.stopGrace, stopGrace)
	stopped := make(chan struct{})
	go func() { stop(); close(stopped) }()
	waitFor(stopped, grace)
	s.finish(failure)
	waitFor(s.done, grace)
	if failure == nil {
		return ExitOK
	}
	return exitCodes[failure.Code]
}

func waitFor(ch <-chan struct{}, limit time.Duration) {
	t := time.NewTimer(limit)
	defer t.Stop()
	select {
	case <-ch:
	case <-t.C:
	}
}

// serve returns what stops the measurement, if any was started, and why the
// probe must end; nil when mping closed the input.
func (p *Probe) serve(ctx context.Context, in io.Reader, s *sender, started time.Time) (stop func(), failure *Error) {
	type command struct {
		m   Message
		err error
	}
	commands := make(chan command)
	quit := make(chan struct{})
	defer close(quit)
	go func() {
		r := NewCommandReader(in)
		for {
			m, err := r.Next()
			select {
			case commands <- command{m, err}:
			case <-quit:
				return
			}
			if err != nil {
				return
			}
		}
	}()

	timeout := cmp.Or(p.heartbeatTimeout, heartbeatTimeout)
	silence := time.NewTimer(timeout)
	defer silence.Stop()
	stop = func() {}
	fail := func(code string, err error) (func(), *Error) {
		return stop, &Error{Code: code, Message: Text(err.Error())}
	}
	var builder PlanBuilder
	for {
		select {
		case <-ctx.Done():
			return fail(CodeInternal, errors.New("terminated by a signal"))
		case <-silence.C:
			return fail(CodeHeartbeat, fmt.Errorf("heard nothing from mping for %s", timeout))
		case err := <-s.failed:
			if errors.Is(err, errQueueOverflow) {
				return fail(CodeOverflow, err)
			}
			return fail(CodeInternal, err)
		case c := <-commands:
			if c.err == io.EOF {
				return stop, nil
			}
			if c.err != nil {
				return fail(CodeInput, c.err)
			}
			silence.Reset(timeout)
			plan, err := builder.Add(c.m)
			if err != nil {
				return fail(CodeInput, err)
			}
			if plan == nil {
				continue
			}
			stopMeasuring, err := p.Measure(plan, &Reporter{sender: s, started: started, epoch: plan.Start.Epoch})
			if err != nil {
				var reported *Error
				if errors.As(err, &reported) {
					return fail(reported.Code, errors.New(reported.Message))
				}
				return fail(CodeRawSocket, err)
			}
			stop = stopMeasuring
			s.send(&Ready{})
		}
	}
}
