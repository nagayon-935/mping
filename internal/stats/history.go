package stats

import "time"

// IPChange records when a target resolved to an IP address.
type IPChange struct {
	At time.Time `json:"at"`
	IP string    `json:"ip"`
}

// Measurement states of a target measured by a remote probe, besides
// "running", "stopped" and "finished".
const (
	StateConnecting   = "connecting"
	StateDisconnected = "disconnected" // its statistics no longer advance
)

// SetMeasurementState records the measurement lifecycle state for this target.
func (t *TargetStats) SetMeasurementState(state string) {
	t.mu.Lock()
	changed := t.measurementState != state
	t.measurementState = state
	t.mu.Unlock()
	if changed {
		bumpGeneration()
	}
}

// MeasurementState returns the measurement lifecycle state last recorded for the target.
func (t *TargetStats) MeasurementState() string {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.measurementState
}

// HistorySample preserves wall time. A nil RTT marks a lost probe.
type HistorySample struct {
	At    time.Time `json:"at"`
	RTTMS *float64  `json:"rtt_ms"`
}

func (t *TargetStats) appendHistoryLocked(rtt time.Duration, at time.Time) {
	idx := t.rtt.appendHistory(rtt, HistoryCapacity)
	if t.historyTimes == nil {
		t.historyTimes = make([]int64, HistoryCapacity)
	}
	t.historyTimes[idx] = at.UnixNano()
}

// HistorySamples returns up to n trailing ping samples in chronological order.
// Non-positive n returns an empty slice; samples without a recorded wall time are omitted.
func (t *TargetStats) HistorySamples(n int) []HistorySample {
	t.mu.RLock()
	defer t.mu.RUnlock()
	start, count := t.rtt.historyBounds(n)
	out := make([]HistorySample, 0, count)
	for i := range count {
		idx := (start + i) % HistoryCapacity
		if t.historyTimes == nil || t.historyTimes[idx] == 0 {
			continue
		}
		sample := HistorySample{At: time.Unix(0, t.historyTimes[idx]).UTC()}
		if d := t.rtt.history[idx]; d > 0 {
			ms := float64(d) / float64(time.Millisecond)
			sample.RTTMS = &ms
		}
		out = append(out, sample)
	}
	return out
}
