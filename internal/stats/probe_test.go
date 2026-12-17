package stats

import (
	"reflect"
	"testing"
	"time"
)

func TestProbeResetInvalidatesAllPreviousUpdates(t *testing.T) {
	target := NewTargetStats("example.com")
	old := target.NewProbe()
	old.IncSent()
	old.OnSuccess(time.Millisecond, 64)
	target.Reset()
	updates := []bool{old.IncSent(), old.OnSuccess(time.Second, 1), old.OnFailure("timeout"), old.OnDuplicate(), old.OnLateReply()}
	for _, accepted := range updates {
		if accepted {
			t.Fatal("accepted an old statistics window")
		}
	}
	fresh := target.NewProbe()
	if !fresh.IncSent() || !fresh.OnSuccess(2*time.Millisecond, 63) {
		t.Fatal("new window did not accept probe")
	}
	v := target.GetView()
	if v.Sent != 1 || v.Recv != 1 || v.Loss != 0 || v.Duplicates != 0 || v.LateReplies != 0 || len(v.History) != 1 {
		t.Fatalf("wrong reset window: %+v", v)
	}
}

func TestProbeAtRecordsTheObservationTimeEverywhere(t *testing.T) {
	// Arrange: results observed a while ago, as when a stalled connection to
	// a remote probe delivers them late.
	target := NewTargetStats("example.com")
	target.ConfigureHealth(HealthPolicy{Failures: 1, Recoveries: 1, Window: time.Minute, Thresholds: DefaultThresholds()})
	base := time.Now().Add(-10 * time.Minute).Truncate(time.Second)
	probe := target.NewProbe()

	// Act
	target.SetMetadataAt(TargetMetadata{IP: "192.0.2.1"}, base)
	probe.At(base.Add(1*time.Second)).OnSuccess(5*time.Millisecond, 64)
	probe.At(base.Add(2 * time.Second)).OnFailure(PingTimeoutReason)
	probe.At(base.Add(3*time.Second)).OnSuccess(5*time.Millisecond, 64)

	// Assert
	samples := target.HistorySamples(10)
	if len(samples) != 3 {
		t.Fatalf("samples = %d, want 3", len(samples))
	}
	for i, s := range samples {
		if want := base.Add(time.Duration(i+1) * time.Second); !s.At.Equal(want) {
			t.Errorf("sample %d at %v, want %v", i, s.At, want)
		}
	}
	v := target.GetView()
	if want := base.Add(2 * time.Second); !v.LastLossTime.Equal(want) {
		t.Errorf("LastLossTime = %v, want %v", v.LastLossTime, want)
	}
	if len(v.IPHistory) != 1 || !v.IPHistory[0].At.Equal(base) {
		t.Errorf("IPHistory = %+v, want one entry at %v", v.IPHistory, base)
	}
	if want := base.Add(3 * time.Second); !v.Health.LastReplyAt.Equal(want) || !v.Health.EvaluatedAt.Equal(want) {
		t.Errorf("health reply/evaluated = %v/%v, want %v", v.Health.LastReplyAt, v.Health.EvaluatedAt, want)
	}
	if v.Health.RecentCompleted != 3 || v.Health.RecentLoss != 1 {
		t.Errorf("recent window = %d completed, %d lost, want 3 and 1", v.Health.RecentCompleted, v.Health.RecentLoss)
	}
	events, _ := target.Events()
	for _, e := range events {
		if e.At.Before(base) || e.LastAt.After(base.Add(3*time.Second)) {
			t.Errorf("event %s %q at %v–%v is not at its observation time", e.Kind, e.Message, e.At, e.LastAt)
		}
	}
}

func TestProbeObserverReportsEveryOutcome(t *testing.T) {
	// Arrange
	target := NewTargetStats("example.com")
	var got []ProbeEvent
	target.SetProbeObserver(func(e ProbeEvent) { got = append(got, e) })
	at := time.Now().Add(-time.Minute)
	old := target.NewProbe().At(at)

	// Act
	old.IncSent()
	old.OnSuccess(5*time.Millisecond, 64)
	old.OnDuplicate()
	old.OnFailure(PingTimeoutReason)
	old.OnLateReply()
	old.OnUnsent("DNS Error")
	old.OnCancelled()
	target.Reset()
	old.OnLateReply() // belongs to the discarded window
	target.NewProbe().At(at).IncSent()

	// Assert
	want := []ProbeEvent{
		{Kind: ProbeSent, At: at},
		{Kind: ProbeReply, At: at, RTT: 5 * time.Millisecond, TTL: 64},
		{Kind: ProbeDuplicate, At: at},
		{Kind: ProbeLost, At: at, Reason: PingTimeoutReason},
		{Kind: ProbeLate, At: at},
		{Kind: ProbeUnsent, At: at, Reason: "DNS Error"},
		{Kind: ProbeCancelled, At: at},
		{Kind: ProbeSent, At: at, Window: 1},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("events =\n%+v\nwant\n%+v", got, want)
	}
}

func TestUnsentProbeCountsAsFailureWithoutBeingSent(t *testing.T) {
	target := NewTargetStats("example.com")
	target.NewProbe().OnUnsent("DNS Error")
	if v := target.GetView(); v.Sent != 0 || v.Loss != 1 || v.LastError != "DNS Error" {
		t.Fatalf("sent=%d loss=%d error=%q, want 0, 1 and DNS Error", v.Sent, v.Loss, v.LastError)
	}
}

func TestInterruptedProbesAreCancelledAndCountedApart(t *testing.T) {
	// Arrange
	target := NewTargetStats("example.com")
	probe := target.NewProbe()
	probe.IncSent()
	probe.IncSent()

	// Act: one stopped by the user, one lost with the connection.
	probe.OnCancelled()
	probe.OnInterrupted()

	// Assert
	if v := target.GetView(); v.Cancelled != 2 || v.Interrupted != 1 || v.Loss != 0 {
		t.Fatalf("cancelled=%d interrupted=%d loss=%d, want 2, 1 and 0", v.Cancelled, v.Interrupted, v.Loss)
	}
	target.Reset()
	if v := target.GetView(); v.Interrupted != 0 {
		t.Fatalf("interrupted = %d after Reset, want 0", v.Interrupted)
	}
}
