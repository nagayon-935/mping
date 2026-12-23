package stats

import "time"

// Probe owns updates for one operation in a particular statistics window.
// Reset invalidates existing Probes atomically with clearing the counters;
// a delayed send, reply, timeout or duplicate cannot enter the new window.
// The zero value is invalid and ignores all updates.
type Probe struct {
	target *TargetStats
	epoch  uint64
	at     time.Time // zero: updates are recorded as of now
}

// ProbeEventKind is what happened to a ping probe.
type ProbeEventKind uint8

// The kinds of ProbeEvent, one per Probe update method.
const (
	ProbeSent      ProbeEventKind = iota + 1 // IncSent
	ProbeReply                               // OnSuccess
	ProbeLost                                // OnFailure
	ProbeUnsent                              // OnUnsent
	ProbeCancelled                           // OnCancelled and OnInterrupted
	ProbeDuplicate                           // OnDuplicate
	ProbeLate                                // OnLateReply
)

// ProbeEvent is one accepted Probe update, for replaying a target's ping
// statistics elsewhere.
type ProbeEvent struct {
	Kind   ProbeEventKind
	Window uint64 // how many times the target had been reset
	At     time.Time
	RTT    time.Duration // ProbeReply
	TTL    int           // ProbeReply
	Reason string        // ProbeLost, ProbeUnsent
}

// SetProbeObserver installs a callback for every Probe update the target
// accepts, in the order they are applied. Unlike the event sink it sees each
// outcome, successes included, and never folds repeats. The observer must
// return immediately; it is called under the target lock.
func (t *TargetStats) SetProbeObserver(observer func(ProbeEvent)) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.probeObserver = observer
}

// NewProbe captures the statistics window before starting an operation.
func (t *TargetStats) NewProbe() Probe {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return Probe{target: t, epoch: t.probeEpoch}
}

// At returns the probe with its updates recorded as observed at the given
// time, for results that arrive later than they were observed.
func (p Probe) At(at time.Time) Probe {
	p.at = at
	return p
}

// update applies f at the observation time and reports e to the observer,
// unless the probe belongs to an earlier window.
func (p Probe) update(e ProbeEvent, f func(*TargetStats, time.Time)) bool {
	t := p.target
	if t == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if p.epoch != t.probeEpoch {
		return false
	}
	now := p.at
	if now.IsZero() {
		now = time.Now()
	}
	f(t, now)
	if t.probeObserver != nil {
		e.Window, e.At = p.epoch, now
		t.probeObserver(e)
	}
	bumpGeneration()
	return true
}

// IncSent records a successful send in this probe's window.
func (p Probe) IncSent() bool {
	return p.update(ProbeEvent{Kind: ProbeSent}, func(t *TargetStats, _ time.Time) { t.sent++ })
}

// OnSuccess records the reply.
func (p Probe) OnSuccess(rtt time.Duration, ttl int) bool {
	return p.update(ProbeEvent{Kind: ProbeReply, RTT: rtt, TTL: ttl},
		func(t *TargetStats, now time.Time) { t.onSuccessLocked(now, rtt, ttl) })
}

// OnFailure records the loss of a sent probe: an ICMP error or a timeout.
func (p Probe) OnFailure(reason string) bool {
	return p.update(ProbeEvent{Kind: ProbeLost, Reason: reason},
		func(t *TargetStats, now time.Time) { t.onFailureLocked(now, reason) })
}

// OnUnsent records a probe that could not be sent: a DNS or send error. It
// counts as a failure like OnFailure, but no send precedes it.
func (p Probe) OnUnsent(reason string) bool {
	return p.update(ProbeEvent{Kind: ProbeUnsent, Reason: reason},
		func(t *TargetStats, now time.Time) { t.onFailureLocked(now, reason) })
}

// OnDuplicate records a duplicate belonging to this probe's window.
func (p Probe) OnDuplicate() bool {
	return p.update(ProbeEvent{Kind: ProbeDuplicate}, func(t *TargetStats, _ time.Time) { t.duplicates++ })
}

// OnLateReply records a late reply belonging to this probe's window.
func (p Probe) OnLateReply() bool {
	return p.update(ProbeEvent{Kind: ProbeLate}, func(t *TargetStats, _ time.Time) { t.lateReplies++ })
}

// OnCancelled accounts for an outstanding probe discarded by a user operation.
// It does not alter loss, RTT, or last-error state.
func (p Probe) OnCancelled() bool {
	return p.update(ProbeEvent{Kind: ProbeCancelled}, func(t *TargetStats, _ time.Time) { t.cancelled++ })
}

// OnInterrupted is OnCancelled for a probe whose result was lost with the
// connection to the remote probe that sent it. These are also counted apart,
// since nothing is known about their outcome.
func (p Probe) OnInterrupted() bool {
	return p.update(ProbeEvent{Kind: ProbeCancelled}, func(t *TargetStats, _ time.Time) {
		t.cancelled++
		t.interrupted++
	})
}
