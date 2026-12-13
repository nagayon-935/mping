package stats

import (
	"math"
	"testing"
	"time"
)

// durs is a small helper to build a []time.Duration from plain ints
// (milliseconds), keeping the table below readable.
func durs(ms ...int) []time.Duration {
	out := make([]time.Duration, len(ms))
	for i, m := range ms {
		out[i] = time.Duration(m) * time.Millisecond
	}
	return out
}

func TestHistorySnapshotWindow(t *testing.T) {
	tests := []struct {
		name     string
		capacity int
		samples  []time.Duration
		n        int
		want     []time.Duration
	}{
		// Ring buffer not yet wrapped.
		{"not wrapped: n smaller than length", 10, durs(1, 2, 3, 4, 5), 3, durs(3, 4, 5)},
		{"not wrapped: n equal to length", 10, durs(1, 2, 3, 4, 5), 5, durs(1, 2, 3, 4, 5)},
		{"not wrapped: n larger than length", 10, durs(1, 2, 3, 4, 5), 100, durs(1, 2, 3, 4, 5)},
		{"not wrapped: n is zero", 10, durs(1, 2, 3, 4, 5), 0, nil},
		// Ring buffer wrapped (8 samples into capacity 5).
		{"wrapped: window within one segment (no wrap in window)", 5, durs(1, 2, 3, 4, 5, 6, 7, 8), 2, durs(7, 8)},
		{"wrapped: window straddling the wrap point", 5, durs(1, 2, 3, 4, 5, 6, 7, 8), 4, durs(5, 6, 7, 8)},
		{"wrapped: window equal to full ring", 5, durs(1, 2, 3, 4, 5, 6, 7, 8), 5, durs(4, 5, 6, 7, 8)},
		{"wrapped: window larger than ring", 5, durs(1, 2, 3, 4, 5, 6, 7, 8), 20, durs(4, 5, 6, 7, 8)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var a rttAccumulator
			for _, d := range tt.samples {
				a.appendHistory(d, tt.capacity)
			}

			got := a.historySnapshotWindow(tt.n)

			assertDurationsEqual(t, got, tt.want)
		})
	}
}

func TestHistorySnapshotWindow_Empty(t *testing.T) {
	var a rttAccumulator
	if got := a.historySnapshotWindow(10); got != nil {
		t.Errorf("expected nil for empty history, got %v", got)
	}
	a.history = make([]time.Duration, 5)
	if got := a.historySnapshotWindow(10); got != nil {
		t.Errorf("expected nil for zero length, got %v", got)
	}
}

func TestRttAccumulator_HistorySnapshotWindow_MatchesFullSnapshotTail(t *testing.T) {
	var a rttAccumulator
	for i := 1; i <= HistoryCapacity+50; i++ {
		a.appendHistory(time.Duration(i)*time.Millisecond, HistoryCapacity)
	}

	full := a.historySnapshotWindow(HistoryCapacity)
	window := a.historySnapshotWindow(30)

	if len(window) != 30 {
		t.Fatalf("window length: got %d, want 30", len(window))
	}
	wantTail := full[len(full)-30:]
	assertDurationsEqual(t, window, wantTail)
}

func TestRttAccumulator_HistorySnapshotWindow_FewerSamplesThanWindow(t *testing.T) {
	var a rttAccumulator
	a.appendHistory(1*time.Millisecond, HistoryCapacity)
	a.appendHistory(2*time.Millisecond, HistoryCapacity)

	got := a.historySnapshotWindow(30)
	assertDurationsEqual(t, got, durs(1, 2))
}

// TestUpdateJitter pins the RFC 1889 §A.8 step J += (|D| - J) / 16,
// including the |D| of an RTT that went down. TargetStats and MTRStats only
// reach that branch when a sample is faster than the previous one.
func TestUpdateJitter(t *testing.T) {
	tests := []struct {
		name         string
		jitter       int64 // ns
		rtt, lastRTT time.Duration
		wantJitterNs int64
	}{
		{"slower sample pulls jitter up", 0, 30 * time.Millisecond, 10 * time.Millisecond, 20_000_000 / 16},
		{"faster sample counts the same distance", 0, 10 * time.Millisecond, 30 * time.Millisecond, 20_000_000 / 16},
		{"steady RTT decays jitter", 16_000, 5 * time.Millisecond, 5 * time.Millisecond, 15_000},
		{"jitter already at |D| is unchanged", 4_000_000, 14 * time.Millisecond, 10 * time.Millisecond, 4_000_000},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := updateJitter(tt.jitter, tt.rtt, tt.lastRTT); got != tt.wantJitterNs {
				t.Errorf("updateJitter(%d, %v, %v) = %d, want %d", tt.jitter, tt.rtt, tt.lastRTT, got, tt.wantJitterNs)
			}
		})
	}
}

// ---- stddev (Welford's online algorithm) ----

func TestRttAccumulator_StdDev_KnownDataset(t *testing.T) {
	// Classic textbook dataset: population stddev of {2,4,4,4,5,5,7,9} is
	// exactly 2 (mean=5, sum of squared deviations=32, 32/8=4, sqrt(4)=2).
	var a rttAccumulator
	for _, ms := range []int{2, 4, 4, 4, 5, 5, 7, 9} {
		a.record(time.Duration(ms) * time.Millisecond)
	}

	got := a.stddev()
	want := 2 * time.Millisecond
	if got != want {
		t.Errorf("stddev() = %v, want %v", got, want)
	}
}

func TestRttAccumulator_StdDev_NeedsTwoSamples(t *testing.T) {
	tests := []struct {
		name string
		rtts []time.Duration
	}{
		{"zero samples", nil},
		{"one sample", durs(50)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var a rttAccumulator
			for _, rtt := range tt.rtts {
				a.record(rtt)
			}

			if got := a.stddev(); got != 0 {
				t.Errorf("stddev() = %v, want 0", got)
			}
		})
	}
}

func TestRttAccumulator_StdDev_IgnoresNonPositiveRTT(t *testing.T) {
	// rtt<=0 probes (failed pings) must not perturb the Welford state,
	// mirroring the guard on min/max/sum in record().
	var withNoise, clean rttAccumulator
	values := []time.Duration{10 * time.Millisecond, 20 * time.Millisecond, 30 * time.Millisecond}

	for _, v := range values {
		clean.record(v)
	}

	withNoise.record(0)
	withNoise.record(-5 * time.Millisecond)
	for _, v := range values {
		withNoise.record(v)
	}
	withNoise.record(0)

	if got, want := withNoise.samples, clean.samples; got != want {
		t.Fatalf("samples = %d, want %d (non-positive RTTs were counted)", got, want)
	}
	if got, want := withNoise.stddev(), clean.stddev(); got != want {
		t.Errorf("stddev() = %v, want %v (non-positive RTTs perturbed Welford state)", got, want)
	}
}

// TestRttAccumulator_StdDev_NaiveFormulaWouldOverflowToNaN reproduces the
// catastrophic-cancellation failure mode of ping.c/ping6.c's
// `vari := tsumsq/n - avg*avg; sqrt(vari)`: when RTTs are large (here, all
// close to 1 second, i.e. ~1e9 ns) and the true variance is tiny relative to
// avg*avg, the naive formula subtracts two nearly-equal float64 values whose
// individual rounding error swamps the true (small) difference, so the
// result can go negative and sqrt() returns NaN. This dataset was found by
// brute-force search over small integer-nanosecond jitter around a 1s base,
// filtered to land the naive variance comfortably below zero (rather than
// only a few ULP past it) on both amd64 and arm64 — an earlier dataset here
// sat within the ~1e18-magnitude subtraction's rounding-noise floor, so it
// went negative on arm64 but landed on exactly 0.0 on amd64, making the
// `naiveVari < 0` assertion below architecture-dependent (see CI: it passed
// on macOS/arm64 and failed on Linux/amd64 for that reason).
//
// The true population variance here is 1.359375 ns^2 (stddev ≈ 1.1659 ns):
// offsets from 1e9 ns are {7,10,8,10,10,8,10,8}, mean offset 8.875, sum of
// squared deviations 10.875, 10.875/8 = 1.359375.
func TestRttAccumulator_StdDev_NaiveFormulaWouldOverflowToNaN(t *testing.T) {
	offsets := []int64{7, 10, 8, 10, 10, 8, 10, 8}
	const base = int64(time.Second) // 1_000_000_000 ns

	// Reproduce ping.c's naive formula directly to confirm it fails here.
	var sum, sumsq float64
	for _, off := range offsets {
		x := float64(base + off)
		sum += x
		sumsq += x * x
	}
	n := float64(len(offsets))
	avg := sum / n
	naiveVari := sumsq/n - avg*avg
	if !(naiveVari < 0) {
		t.Fatalf("test dataset no longer reproduces catastrophic cancellation: naive vari=%v (want <0)", naiveVari)
	}
	if !math.IsNaN(math.Sqrt(naiveVari)) {
		t.Fatalf("expected naive sqrt(vari) to be NaN, got %v", math.Sqrt(naiveVari))
	}

	// The Welford-based implementation must not exhibit this failure.
	var a rttAccumulator
	for _, off := range offsets {
		a.record(time.Duration(base + off))
	}

	got := a.stddev()
	if got <= 0 {
		t.Fatalf("stddev() = %v, want a small positive duration (naive formula would have been NaN)", got)
	}
	// sqrt(1.359375) ≈ 1.1659ns; time.Duration truncates to whole nanoseconds.
	want := 1 * time.Nanosecond
	if got != want {
		t.Errorf("stddev() = %v, want %v", got, want)
	}
}

func TestRttAccumulator_WindowMax(t *testing.T) {
	t.Run("empty", func(t *testing.T) {
		var a rttAccumulator
		if got := a.windowMax(10); got != 0 {
			t.Errorf("empty windowMax = %v, want 0", got)
		}
		a.history = make([]time.Duration, 5)
		if got := a.windowMax(10); got != 0 {
			t.Errorf("zero-length windowMax = %v, want 0", got)
		}
	})

	t.Run("not yet wrapped", func(t *testing.T) {
		var a rttAccumulator
		for _, d := range durs(50, 10, 30, 0, 20) {
			a.appendHistory(d, 10)
		}
		tests := []struct {
			name string
			n    int
			want time.Duration
		}{
			{"n zero", 0, 0},
			{"n negative", -1, 0},
			{"tail smaller than peak position", 3, 30 * time.Millisecond},
			{"tail includes peak", 5, 50 * time.Millisecond},
			{"n larger than length", 100, 50 * time.Millisecond},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				if got := a.windowMax(tt.n); got != tt.want {
					t.Errorf("windowMax(%d) = %v, want %v", tt.n, got, tt.want)
				}
			})
		}
	})

	t.Run("wrapped", func(t *testing.T) {
		var a rttAccumulator
		// Capacity 5; writes 8 items -> buffer holds [6, 7, 8, 40, 5] in slots [0,1,2,3,4],
		// chronological tail: 40, 5, 6, 7, 8.
		for _, d := range durs(100, 2, 3, 40, 5, 6, 7, 8) {
			a.appendHistory(d, 5)
		}
		tests := []struct {
			name string
			n    int
			want time.Duration
		}{
			{"within second segment", 2, 8 * time.Millisecond},
			{"straddling wrap without oldest", 4, 8 * time.Millisecond},
			{"full ring includes wrapped peak", 5, 40 * time.Millisecond},
			{"larger than ring ignores evicted peak", 20, 40 * time.Millisecond},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				if got := a.windowMax(tt.n); got != tt.want {
					t.Errorf("windowMax(%d) = %v, want %v", tt.n, got, tt.want)
				}
			})
		}
	})
}

func assertDurationsEqual(t *testing.T, got, want []time.Duration) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("length: got %d (%v), want %d (%v)", len(got), got, len(want), want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("index %d: got %v, want %v (full got=%v want=%v)", i, got[i], want[i], got, want)
		}
	}
}
