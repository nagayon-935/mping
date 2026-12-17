package stats

import (
	"sync/atomic"
	"time"
)

const maxTargetEvents = 128

var eventSequence atomic.Uint64

// Event belongs to one immutable target identity, independent of UI rendering.
type Event struct {
	Sequence uint64    `json:"-"` // breaks timestamp ties across targets
	Count    int       `json:"count,omitempty"`
	LastAt   time.Time `json:"last_at,omitzero"`
	At       time.Time `json:"at"`
	TargetID uint64    `json:"target_id"`
	Kind     string    `json:"kind"`
	Message  string    `json:"message"`
}

func (t *TargetStats) recordEventLocked(now time.Time, kind, message string) {
	e := Event{At: now, TargetID: t.id, Kind: kind, Message: message, Count: 1, LastAt: now}
	if t.health.configured && kind == "ping" && len(t.events) > 0 {
		// Health transitions can sit between two identical probe failures.
		for i := len(t.events) - 1; i >= 0; i-- {
			last := &t.events[i]
			if last.Kind == "health" {
				continue
			}
			if last.Kind == kind && last.Message == message {
				last.Count++
				last.LastAt = now
				if t.eventSink != nil {
					t.eventSink(*last)
				}
				return
			}
			break
		}
	}
	e.Sequence = eventSequence.Add(1)
	t.events = append(t.events, e)
	if len(t.events) > maxTargetEvents {
		t.events = append([]Event(nil), t.events[len(t.events)-maxTargetEvents:]...)
		t.eventsDropped++
	}
	if t.eventSink != nil {
		t.eventSink(e)
	}
}

// SetEventSink installs a callback for new and folded target events.
// The sink must return immediately; it is called under the target lock.
func (t *TargetStats) SetEventSink(sink func(Event)) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.eventSink = sink
}

// RecordEvent appends a timestamped target event and notifies the event sink.
func (t *TargetStats) RecordEvent(kind, message string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.recordEventLocked(time.Now(), kind, message)
	bumpGeneration()
}

// Events returns a copy of retained events and the number dropped from the bounded log.
func (t *TargetStats) Events() ([]Event, int) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return append([]Event(nil), t.events...), t.eventsDropped
}

// ReportData captures counters and events under the same lock. Reports omit RTT samples.
func (t *TargetStats) ReportData() (TargetView, []Event, int) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.viewLocked(0), append([]Event(nil), t.events...), t.eventsDropped
}
