package stats

import (
	"testing"
	"time"
)

func TestResetAdvancesFutureWindowStart(t *testing.T) {
	target := NewTargetStats("localhost")
	previous := time.Now().Add(time.Hour)
	target.windowStartedAt = previous

	target.Reset()

	if got := target.GetView().WindowStartedAt; !got.After(previous) {
		t.Fatalf("window start after Reset = %v, want later than %v", got, previous)
	}
}

func TestResetClearsJitterHistory(t *testing.T) {
	target := NewTargetStats("localhost")
	target.OnSuccess(time.Millisecond, 64)
	target.OnSuccess(time.Second, 64)
	if target.GetView().Jitter == 0 {
		t.Fatal("fixture needs nonzero jitter")
	}
	target.Reset()
	if got := target.GetView().Jitter; got != 0 {
		t.Fatalf("jitter after Reset=%v", got)
	}
	for range 2 {
		target.OnSuccess(5*time.Millisecond, 64)
	}
	if got := target.GetView().Jitter; got != 0 {
		t.Fatalf("old jitter carried into new samples: %v", got)
	}
}
