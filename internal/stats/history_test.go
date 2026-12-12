package stats

import (
	"testing"
	"time"
)

func TestHistorySamplesStayAlignedAcrossWraps(t *testing.T) {
	start := time.Unix(1_700_000_000, 0)
	// Each case pushes `writes` samples whose RTT is i ms (i from 1) and
	// whose wall time is start+i s, then checks every window size.
	for _, writes := range []int{1, 7, HistoryCapacity - 1, HistoryCapacity, HistoryCapacity + 1, HistoryCapacity + 137, 2*HistoryCapacity + 5} {
		target := NewTargetStats("router")
		target.mu.Lock()
		for i := 1; i <= writes; i++ {
			target.appendHistoryLocked(time.Duration(i)*time.Millisecond, start.Add(time.Duration(i)*time.Second))
		}
		target.mu.Unlock()

		retained := min(writes, HistoryCapacity)
		for _, n := range []int{-1, 0, 1, 5, retained - 1, retained, retained + 10} {
			samples := target.HistorySamples(n)
			want := max(0, min(n, retained))
			if len(samples) != want {
				t.Fatalf("writes=%d n=%d: got %d samples, want %d", writes, n, len(samples), want)
			}
			for j, s := range samples {
				i := writes - want + 1 + j // 1-based write number
				if !s.At.Equal(start.Add(time.Duration(i) * time.Second).UTC()) {
					t.Fatalf("writes=%d n=%d [%d]: At=%v, want write #%d", writes, n, j, s.At, i)
				}
				if s.RTTMS == nil || *s.RTTMS != float64(i) {
					t.Fatalf("writes=%d n=%d [%d]: RTT misaligned with timestamp (want %d ms)", writes, n, j, i)
				}
			}
			view := target.GetViewWindow(n)
			if want > 0 && len(view.History) != want {
				t.Fatalf("writes=%d n=%d: view history %d, want %d", writes, n, len(view.History), want)
			}
			for j, d := range view.History {
				if i := writes - want + 1 + j; d != time.Duration(i)*time.Millisecond {
					t.Fatalf("writes=%d n=%d view[%d]=%v, want %d ms", writes, n, j, d, i)
				}
			}
		}
	}
}

func TestHistoryBounds(t *testing.T) {
	const capacity = 5
	tests := []struct {
		name      string
		writes    int
		n         int
		wantStart int
		wantCount int
		wantLast  int // expected return of the last appendHistory
	}{
		{"empty", 0, 3, 0, 0, -1},
		{"non-positive n", 3, 0, 0, 0, 2},
		{"negative n", 3, -4, 0, 0, 2},
		{"partial full window", 3, 3, 0, 3, 2},
		{"partial clamped", 3, 10, 0, 3, 2},
		{"partial tail", 3, 2, 1, 2, 2},
		{"exactly full", 5, 5, 0, 5, 4},
		{"just wrapped, full", 6, 5, 1, 5, 0},
		{"wrapped tail spans seam", 8, 4, 4, 4, 2},
		{"wrapped clamped", 8, 99, 3, 5, 2},
		{"two laps", 12, 3, 4, 3, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var a rttAccumulator
			last := -1
			for i := range tt.writes {
				last = a.appendHistory(time.Duration(i+1), capacity)
			}
			if last != tt.wantLast {
				t.Fatalf("appendHistory index: got %d, want %d", last, tt.wantLast)
			}
			start, count := a.historyBounds(tt.n)
			if start != tt.wantStart || count != tt.wantCount {
				t.Fatalf("historyBounds(%d) = (%d, %d), want (%d, %d)", tt.n, start, count, tt.wantStart, tt.wantCount)
			}
		})
	}
}

func TestHistoryZeroWindowIsNilSnapshotAndEmptyNonNilSamples(t *testing.T) {
	// Arrange
	target := NewTargetStats("router")
	now := time.Unix(1_700_000_000, 0)
	target.mu.Lock()
	for i := 1; i <= 3; i++ {
		target.appendHistoryLocked(time.Duration(i)*time.Millisecond, now.Add(time.Duration(i)*time.Second))
	}
	got := target.rtt.historySnapshotWindow(0)
	target.mu.Unlock()

	// Assert
	if got != nil {
		t.Errorf("historySnapshotWindow(0) = %#v, want nil", got)
	}
	samples := target.HistorySamples(0)
	if samples == nil || len(samples) != 0 {
		t.Errorf("HistorySamples(0) = %#v, want non-nil empty", samples)
	}
}
