package stats

import (
	"math"
	"reflect"
	"slices"
	"testing"
	"time"
)

func TestLastErrorDuringFailureStreak(t *testing.T) {
	const unreachable = "Destination Host Unreachable"
	for _, tt := range []struct {
		name     string
		outcomes []string // empty means a successful reply
		want     string
	}{
		{"unreachable then timeouts", []string{unreachable, PingTimeoutReason, PingTimeoutReason}, unreachable},
		{"timeout then unreachable", []string{PingTimeoutReason, unreachable}, unreachable},
		{"success starts a new streak", []string{unreachable, "", PingTimeoutReason}, PingTimeoutReason},
		{"DNS error then timeout", []string{"DNS Error", PingTimeoutReason}, "DNS Error"},
		{"a newer specific error replaces the old one", []string{"DNS Error", PingTimeoutReason, unreachable}, unreachable},
	} {
		t.Run(tt.name, func(t *testing.T) {
			target := NewTargetStats("example.com")
			var wantEvents []string
			for _, reason := range tt.outcomes {
				target.IncSent()
				if reason == "" {
					target.OnSuccess(time.Millisecond, 64)
				} else {
					target.OnFailure(reason)
					wantEvents = append(wantEvents, reason)
				}
			}
			view := target.GetView()
			if view.LastError != tt.want {
				t.Errorf("LastError = %q, want %q", view.LastError, tt.want)
			}
			if summary := TargetSummaryFromView(view); summary.LastError != tt.want {
				t.Errorf("summary last_error = %q, want %q", summary.LastError, tt.want)
			}
			if want := tt.outcomes[len(tt.outcomes)-1]; view.LastFailureReason != want {
				t.Errorf("LastFailureReason = %q, want %q", view.LastFailureReason, want)
			}
			var gotEvents []string
			events, _ := target.Events()
			for _, e := range events {
				if e.Kind == "ping" {
					gotEvents = append(gotEvents, e.Message)
				}
			}
			if !slices.Equal(gotEvents, wantEvents) {
				t.Errorf("ping events = %q, want %q", gotEvents, wantEvents)
			}
		})
	}
}

// TestTargetStats_GetViewWindow_MatchesGetViewExceptHistory checks that
// GetViewWindow produces the exact same TargetView as GetView for every
// field except History, which is truncated to the trailing n
// entries instead of the full ring.
func TestTargetStats_GetViewWindow_MatchesGetViewExceptHistory(t *testing.T) {
	tgt := NewTargetStats("example.com")
	tgt.SetIP("1.1.1.1")
	tgt.SetASNInfo("AS15169", "US", "Google LLC")
	tgt.SetPTR("one.one.one.one")
	port := NewPortCheckResult(443, "tcp")
	tgt.SetPortResults([]*PortCheckResult{port})
	for i := 1; i <= 50; i++ {
		port.SetResult("Open", time.Duration(i*2)*time.Millisecond)
		tgt.IncSent()
		tgt.OnSuccess(time.Duration(i)*time.Millisecond, 64)
	}

	full := tgt.GetView()
	windowed := tgt.GetViewWindow(10)

	if len(windowed.History) != 10 {
		t.Fatalf("windowed History length: got %d, want 10", len(windowed.History))
	}
	wantTail := full.History[len(full.History)-10:]
	for i := range wantTail {
		if windowed.History[i] != wantTail[i] {
			t.Fatalf("windowed History[%d]: got %v, want %v", i, windowed.History[i], wantTail[i])
		}
	}

	assertDurationsEqual(t, windowed.PortResults[0].History, full.PortResults[0].History[40:])
	summary := tgt.GetViewWindow(0)
	if len(summary.History) != 0 || len(summary.PortResults[0].History) != 0 {
		t.Fatal("summary copied RTT samples")
	}
	// Compare the remaining statistics independently of their sample windows.
	windowed.PortResults[0].History = full.PortResults[0].History
	windowed.History = full.History
	if !reflect.DeepEqual(windowed, full) {
		t.Fatalf("GetViewWindow diverged from GetView on a field other than History:\n got:  %+v\n want: %+v", windowed, full)
	}
}

// TestTargetStats_GetViewWindow_FewerSamplesThanWindow verifies the
// pass-through case (n larger than the amount of history recorded so far).
func TestTargetStats_GetViewWindow_FewerSamplesThanWindow(t *testing.T) {
	tgt := NewTargetStats("example.com")
	tgt.IncSent()
	tgt.OnSuccess(5*time.Millisecond, 64)

	view := tgt.GetViewWindow(100)
	if len(view.History) != 1 || view.History[0] != 5*time.Millisecond {
		t.Fatalf("History: got %v, want [5ms]", view.History)
	}
}

func TestTargetStatsSuccessStatsAndView(t *testing.T) {
	tgt := NewTargetStats("example.com")

	// Simulate 3 successful pings.
	rtts := []time.Duration{
		10 * time.Millisecond,
		20 * time.Millisecond,
		30 * time.Millisecond,
	}
	for _, rtt := range rtts {
		tgt.IncSent()
		tgt.OnSuccess(rtt, 64)
	}

	view := tgt.GetView()
	if view.Sent != 3 {
		t.Fatalf("Sent: got %d, want 3", view.Sent)
	}
	if view.Recv != 3 {
		t.Fatalf("Recv: got %d, want 3", view.Recv)
	}
	if view.LastRTT != 30*time.Millisecond {
		t.Fatalf("LastRTT: got %v, want %v", view.LastRTT, 30*time.Millisecond)
	}
	if view.MinRTT != 10*time.Millisecond {
		t.Fatalf("MinRTT: got %v, want %v", view.MinRTT, 10*time.Millisecond)
	}
	if view.MaxRTT != 30*time.Millisecond {
		t.Fatalf("MaxRTT: got %v, want %v", view.MaxRTT, 30*time.Millisecond)
	}
	if view.AvgRTT != 20*time.Millisecond {
		t.Fatalf("AvgRTT: got %v, want %v", view.AvgRTT, 20*time.Millisecond)
	}

	// StdDev: population stddev of {10,20,30}ms. mean=20ms,
	// sum of squared deviations = 100+0+100 = 200 ms^2, /3 = 66.667 ms^2,
	// sqrt ≈ 8.164966 ms.
	expStdDev := time.Duration(math.Sqrt(200.0/3.0) * float64(time.Millisecond))
	if diff := view.StdDev - expStdDev; diff < -time.Microsecond || diff > time.Microsecond {
		t.Fatalf("StdDev: got %v, want %v (diff %v)", view.StdDev, expStdDev, diff)
	}

	// Jitter should be calculated using RFC 1889 (smoothed).
	// Sequence: 10ms, 20ms, 30ms
	// 1. RTT=10ms: Recv=0 (pre-inc), J=0.
	// 2. RTT=20ms: Recv=1. D=|20-10|=10. J = 0 + (10-0)/16 = 0.625ms.
	// 3. RTT=30ms: Recv=2. D=|30-20|=10. J = 0.625 + (10-0.625)/16 = 1.2109375ms.
	expJitter := 1210937 * time.Nanosecond // approx 1.210937ms
	if diff := view.Jitter - expJitter; diff < 0 {
		diff = -diff
		if diff > 100*time.Nanosecond {
			t.Fatalf("Jitter: got %v, want %v (diff %v)", view.Jitter, expJitter, diff)
		}
	} else if diff > 100*time.Nanosecond {
		t.Fatalf("Jitter: got %v, want %v (diff %v)", view.Jitter, expJitter, diff)
	}
}

func TestTargetStatsHistoryRing(t *testing.T) {
	tgt := NewTargetStats("example.com")
	for i := 1; i <= HistoryCapacity+1; i++ {
		tgt.IncSent()
		tgt.OnSuccess(time.Duration(i)*time.Millisecond, 64)
	}

	view := tgt.GetView()
	if len(view.History) != HistoryCapacity {
		t.Fatalf("History size: got %d, want %d", len(view.History), HistoryCapacity)
	}
	if view.History[0] != 2*time.Millisecond {
		t.Fatalf("History[0]: got %v, want %v", view.History[0], 2*time.Millisecond)
	}
	if view.History[len(view.History)-1] != time.Duration(HistoryCapacity+1)*time.Millisecond {
		t.Fatalf("History[last]: got %v, want %v", view.History[len(view.History)-1], time.Duration(HistoryCapacity+1)*time.Millisecond)
	}
}

func TestPortCheckResult_SetAndGetResult(t *testing.T) {
	r := &PortCheckResult{port: 443, protocol: "tcp", status: "Checking..."}

	r.SetResult("Open", 10*time.Millisecond)
	v := r.GetView()
	if v.Status != "Open" {
		t.Errorf("Status: got %q, want %q", v.Status, "Open")
	}
	if v.RTT != 10*time.Millisecond {
		t.Errorf("RTT: got %v, want %v", v.RTT, 10*time.Millisecond)
	}
	if v.OpenCount != 1 {
		t.Errorf("OpenCount: got %d, want 1", v.OpenCount)
	}
	if v.ClosedCount != 0 {
		t.Errorf("ClosedCount: got %d, want 0", v.ClosedCount)
	}

	r.SetResult("Closed", 5*time.Millisecond)
	v = r.GetView()
	if v.Status != "Closed" {
		t.Errorf("Status: got %q, want %q", v.Status, "Closed")
	}
	if v.RTT != 5*time.Millisecond {
		t.Errorf("RTT (last): got %v, want 5ms", v.RTT)
	}
	if v.OpenCount != 1 {
		t.Errorf("OpenCount: got %d, want 1", v.OpenCount)
	}
	if v.ClosedCount != 1 {
		t.Errorf("ClosedCount: got %d, want 1", v.ClosedCount)
	}
	if v.Port != 443 || v.Protocol != "tcp" {
		t.Errorf("Port/Protocol: got %d/%q, want 443/tcp", v.Port, v.Protocol)
	}
}

func TestPortCheckResult_SetResult_LastChange(t *testing.T) {
	r := &PortCheckResult{port: 80, protocol: "tcp", status: "Open"}

	// Same status: LastChange should not be updated
	before := r.lastChange
	r.SetResult("Open", 5*time.Millisecond)
	lastChange := r.GetView().LastChange
	if lastChange != before {
		t.Error("LastChange should not update when status is unchanged")
	}

	// Different status: LastChange should be updated
	r.SetResult("Closed", 5*time.Millisecond)
	lastChange = r.GetView().LastChange
	if lastChange.IsZero() {
		t.Error("LastChange should be set when status changes")
	}
}

func TestPortCheckResult_SetResult_AllStatuses(t *testing.T) {
	tests := []struct {
		status          string
		wantOpenCount   int
		wantClosedCount int
	}{
		{"Open", 1, 0},
		{"Closed", 0, 1},
		{"Filtered", 0, 1},
		{"Open|Filtered", 0, 1},
		{"Error", 0, 0},
	}
	for _, tt := range tests {
		t.Run(tt.status, func(t *testing.T) {
			r := &PortCheckResult{status: "Checking..."}
			r.SetResult(tt.status, 0)
			v := r.GetView()
			if v.OpenCount != tt.wantOpenCount || v.ClosedCount != tt.wantClosedCount {
				t.Errorf("OpenCount/ClosedCount = %d/%d, want %d/%d", v.OpenCount, v.ClosedCount, tt.wantOpenCount, tt.wantClosedCount)
			}
		})
	}
}

// TestTargetStats_ScalarSetters verifies that each simple setter shows up
// in the next GetView.
func TestTargetStats_ScalarSetters(t *testing.T) {
	tests := []struct {
		name string
		set  func(*TargetStats)
		got  func(TargetView) any
		want any
	}{
		{"SetIP", func(s *TargetStats) { s.SetIP("1.2.3.4") }, func(v TargetView) any { return v.IP }, "1.2.3.4"},
		{"SetIfaceMTU", func(s *TargetStats) { s.SetIfaceMTU(1500) }, func(v TargetView) any { return v.IfaceMTU }, 1500},
		{"SetPathMTU payload", func(s *TargetStats) { s.SetPathMTU(PathMTUInfo{Payload: 1400}) }, func(v TargetView) any { return v.PMTU }, 1400},
		{"SetPathMTU bottleneck", func(s *TargetStats) { s.SetPathMTU(PathMTUInfo{BottleneckIP: "10.0.0.1"}) }, func(v TargetView) any { return v.PMTUBottleneckIP }, "10.0.0.1"},
		{
			"SetPathMTU bottleneck cleared by an empty string",
			func(s *TargetStats) {
				s.SetPathMTU(PathMTUInfo{BottleneckIP: "10.0.0.1"})
				s.SetPathMTU(PathMTUInfo{BottleneckIP: ""})
			},
			func(v TargetView) any { return v.PMTUBottleneckIP }, "",
		},
		{"SetASNInfo", func(s *TargetStats) { s.SetASNInfo("AS12345", "", "") }, func(v TargetView) any { return v.ASN }, "AS12345"},
		{"SetPTR", func(s *TargetStats) { s.SetPTR("dns.google") }, func(v TargetView) any { return v.PTR }, "dns.google"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tgt := NewTargetStats("example.com")

			tt.set(tgt)

			if got := tt.got(tgt.GetView()); got != tt.want {
				t.Errorf("view value = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestTargetStatsFailureAndReset(t *testing.T) {
	tgt := NewTargetStats("example.com")
	tgt.IncSent()
	tgt.OnFailure("Timeout")

	view := tgt.GetView()
	if view.Loss != 1 {
		t.Fatalf("Loss: got %d, want 1", view.Loss)
	}
	if view.LastLossTime.IsZero() {
		t.Fatalf("LastLossTime should be set")
	}
	if view.LastError != "Timeout" {
		t.Fatalf("LastError: got %q, want %q", view.LastError, "Timeout")
	}

	tgt.NewProbe().OnSuccess(time.Millisecond, 64)
	tgt.OnDuplicate()
	tgt.OnLateReply()
	tgt.Reset()
	view = tgt.GetView()
	if view.Sent != 0 || view.Recv != 0 || view.Loss != 0 {
		t.Fatalf("Reset did not clear counts: sent=%d recv=%d loss=%d", view.Sent, view.Recv, view.Loss)
	}
	if view.Duplicates != 0 || view.LateReplies != 0 {
		t.Fatalf("Reset did not clear Duplicates/LateReplies: duplicates=%d lateReplies=%d", view.Duplicates, view.LateReplies)
	}
	if view.LastRTT != 0 || view.MinRTT != 0 || view.MaxRTT != 0 || view.AvgRTT != 0 || view.Jitter != 0 {
		t.Fatalf("Reset did not clear RTT stats: last=%v min=%v max=%v avg=%v jitter=%v",
			view.LastRTT, view.MinRTT, view.MaxRTT, view.AvgRTT, view.Jitter)
	}
	if len(view.History) != 0 {
		t.Fatalf("Reset did not clear history: len=%d", len(view.History))
	}
	if !view.LastLossTime.IsZero() || view.LastError != "" {
		t.Fatalf("Reset did not clear error state: lastLoss=%v lastError=%q", view.LastLossTime, view.LastError)
	}
}

func TestPortCheckResult_RTTStats(t *testing.T) {
	tests := []struct {
		name   string
		inputs []struct {
			status string
			rtt    time.Duration
		}
		wantMin     time.Duration
		wantAvg     time.Duration
		wantMax     time.Duration
		wantSamples int
	}{
		{
			name: "open only accumulates stats",
			inputs: []struct {
				status string
				rtt    time.Duration
			}{
				{"Open", 10 * time.Millisecond},
				{"Open", 20 * time.Millisecond},
				{"Open", 30 * time.Millisecond},
			},
			wantMin: 10 * time.Millisecond, wantAvg: 20 * time.Millisecond, wantMax: 30 * time.Millisecond, wantSamples: 3,
		},
		{
			name: "closed and filtered do not affect stats",
			inputs: []struct {
				status string
				rtt    time.Duration
			}{
				{"Open", 50 * time.Millisecond},
				{"Closed", 5 * time.Millisecond},
				{"Filtered", 5 * time.Millisecond},
				{"Open|Filtered", 999 * time.Millisecond},
			},
			wantMin: 50 * time.Millisecond, wantAvg: 50 * time.Millisecond, wantMax: 50 * time.Millisecond, wantSamples: 1,
		},
		{
			name: "zero rtt is ignored",
			inputs: []struct {
				status string
				rtt    time.Duration
			}{
				{"Open", 0},
				{"Open", 100 * time.Millisecond},
			},
			wantMin: 100 * time.Millisecond, wantAvg: 100 * time.Millisecond, wantMax: 100 * time.Millisecond, wantSamples: 1,
		},
		{
			name: "no open results: all zeros",
			inputs: []struct {
				status string
				rtt    time.Duration
			}{
				{"Closed", 5 * time.Millisecond},
				{"Filtered", 5 * time.Millisecond},
			},
			wantMin: 0, wantAvg: 0, wantMax: 0, wantSamples: 0,
		},
		{
			name: "single open result: min == avg == max",
			inputs: []struct {
				status string
				rtt    time.Duration
			}{
				{"Open", 42 * time.Millisecond},
			},
			wantMin: 42 * time.Millisecond, wantAvg: 42 * time.Millisecond, wantMax: 42 * time.Millisecond, wantSamples: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &PortCheckResult{port: 443, protocol: "tcp", status: "Checking..."}
			for _, inp := range tt.inputs {
				r.SetResult(inp.status, inp.rtt)
			}
			view := r.GetView()
			if view.MinRTT != tt.wantMin {
				t.Errorf("MinRTT: got %v, want %v", view.MinRTT, tt.wantMin)
			}
			if view.AvgRTT != tt.wantAvg {
				t.Errorf("AvgRTT: got %v, want %v", view.AvgRTT, tt.wantAvg)
			}
			if view.MaxRTT != tt.wantMax {
				t.Errorf("MaxRTT: got %v, want %v", view.MaxRTT, tt.wantMax)
			}
			if len(view.History) != tt.wantSamples {
				t.Errorf("History samples: got %d, want %d", len(view.History), tt.wantSamples)
			}
		})
	}
}

func TestPortCheckResult_GetView_History(t *testing.T) {
	t.Run("history under capacity", func(t *testing.T) {
		r := &PortCheckResult{port: 80, protocol: "tcp", status: "Checking..."}
		rtts := []time.Duration{10 * time.Millisecond, 20 * time.Millisecond, 30 * time.Millisecond}
		for _, rtt := range rtts {
			r.SetResult("Open", rtt)
		}
		view := r.GetView()
		if len(view.History) != 3 {
			t.Fatalf("History len: got %d, want 3", len(view.History))
		}
		for i, want := range rtts {
			if view.History[i] != want {
				t.Errorf("History[%d]: got %v, want %v", i, view.History[i], want)
			}
		}
	})

	t.Run("history wraps at HistoryCapacity", func(t *testing.T) {
		r := &PortCheckResult{port: 80, protocol: "tcp", status: "Checking..."}
		for i := 1; i <= HistoryCapacity+1; i++ {
			r.SetResult("Open", time.Duration(i)*time.Millisecond)
		}
		view := r.GetView()
		if len(view.History) != HistoryCapacity {
			t.Fatalf("History len: got %d, want %d", len(view.History), HistoryCapacity)
		}
		if view.History[0] != 2*time.Millisecond {
			t.Errorf("History[0] after wrap: got %v, want 2ms", view.History[0])
		}
		if view.History[HistoryCapacity-1] != time.Duration(HistoryCapacity+1)*time.Millisecond {
			t.Errorf("History[last] after wrap: got %v, want %v", view.History[HistoryCapacity-1], time.Duration(HistoryCapacity+1)*time.Millisecond)
		}
	})

	t.Run("non-open results not added to history", func(t *testing.T) {
		r := &PortCheckResult{port: 443, protocol: "tcp", status: "Checking..."}
		r.SetResult("Closed", 5*time.Millisecond)
		r.SetResult("Filtered", 5*time.Millisecond)
		view := r.GetView()
		if len(view.History) != 0 {
			t.Errorf("History should be empty for non-open, got len %d", len(view.History))
		}
	})
}

func TestPortCheckResult_ConcurrentAccess(t *testing.T) {
	r := &PortCheckResult{port: 80, protocol: "tcp", status: "Checking..."}
	done := make(chan struct{})
	go func() {
		for i := range 1000 {
			r.SetResult("Open", time.Duration(i)*time.Millisecond)
		}
		close(done)
	}()
	for range 1000 {
		_ = r.GetView()
	}
	<-done

	if got := r.GetView().OpenCount; got != 1000 {
		t.Errorf("OpenCount = %d, want 1000 (concurrent updates were lost)", got)
	}
}

func TestTargetStats_SetPortResults(t *testing.T) {
	tgt := NewTargetStats("example.com")
	results := []*PortCheckResult{
		{port: 80, protocol: "tcp", status: "Open"},
		{port: 443, protocol: "tcp", status: "Closed"},
	}
	tgt.SetPortResults(results)
	view := tgt.GetView()
	if len(view.PortResults) != 2 {
		t.Fatalf("PortResults len: got %d, want 2", len(view.PortResults))
	}
	if view.PortResults[0].Port != 80 || view.PortResults[0].Status != "Open" {
		t.Errorf("PortResults[0]: got %v, want Port 80 Open", view.PortResults[0])
	}
	if got := tgt.PortCount(); got != 2 {
		t.Errorf("PortCount = %d, want 2", got)
	}
}

func TestLightweightReadAccessors(t *testing.T) {
	tgt := NewTargetStats("Web(example.com)")
	tgt.SetDisplayName("Web(example.com)")
	tgt.SetResolveAddress("example.com")
	if got := tgt.DisplayName(); got != "Web(example.com)" {
		t.Fatalf("DisplayName() = %q, want %q", got, "Web(example.com)")
	}
	if got := tgt.CurrentIP(); got != "" {
		t.Fatalf("CurrentIP() before SetIP = %q, want empty", got)
	}
	if got := tgt.EffectiveAddress(); got != "example.com" {
		t.Fatalf("EffectiveAddress() before SetIP = %q, want %q", got, "example.com")
	}

	tgt.SetIP("93.184.216.34")
	if got := tgt.CurrentIP(); got != "93.184.216.34" {
		t.Fatalf("CurrentIP() after SetIP = %q, want %q", got, "93.184.216.34")
	}
	host, ip := tgt.DisplayName(), tgt.CurrentIP()
	if host != "Web(example.com)" || ip != "93.184.216.34" {
		t.Fatalf("DisplayName(), CurrentIP() = (%q, %q), want (\"Web(example.com)\", \"93.184.216.34\")", host, ip)
	}
	if got := tgt.EffectiveAddress(); got != "93.184.216.34" {
		t.Fatalf("EffectiveAddress() after SetIP = %q, want %q", got, "93.184.216.34")
	}

	r := &PortCheckResult{port: 443, protocol: "tcp", status: "Checking..."}
	if got := r.CurrentStatus(); got != "Checking..." {
		t.Fatalf("CurrentStatus() = %q, want %q", got, "Checking...")
	}
	r.SetResult("Open", 3*time.Millisecond)
	if got := r.CurrentStatus(); got != "Open" {
		t.Fatalf("CurrentStatus() after SetResult = %q, want %q", got, "Open")
	}
}

func TestTargetStatsIdentity(t *testing.T) {
	a, b := NewTargetStats("192.0.2.1"), NewTargetStats("192.0.2.1")
	if a.ID() == 0 || a.ID() == b.ID() {
		t.Fatalf("IDs = %d, %d; want distinct non-zero IDs", a.ID(), b.ID())
	}

	a.SetDisplayName("edge")
	if a.Host() != "192.0.2.1" || a.DisplayName() != "edge" {
		t.Fatalf("Host() = %q, DisplayName() = %q; want the configured host kept apart from the label", a.Host(), a.DisplayName())
	}
	if v := a.GetView(); v.ID != a.ID() {
		t.Fatalf("view ID = %d, want %d", v.ID, a.ID())
	}
}

func TestGetPingViewWindowSkipsMonitorDetails(t *testing.T) {
	target := NewTargetStats("example.com")
	target.SetIP("192.0.2.1")
	target.MTR().SetIP(1, "192.0.2.254", HopAnnotation{})
	target.SetPortResults([]*PortCheckResult{NewPortCheckResult(443, "tcp")})
	target.IncSent()
	target.OnSuccess(42*time.Millisecond, 64)

	want := target.GetViewWindow(1)
	want.IPHistory = nil
	want.MTRHops = nil
	want.PortResults = nil
	if got := target.GetPingViewWindow(1); !reflect.DeepEqual(got, want) {
		t.Fatalf("GetPingViewWindow(1) = %+v, want %+v", got, want)
	}
}

func TestPingWindowMaxAcrossHistoryWrap(t *testing.T) {
	target := NewTargetStats("example.com")
	for i := range HistoryCapacity - 2 {
		target.IncSent()
		target.OnSuccess(time.Duration(i+1)*time.Millisecond, 64)
	}
	target.IncSent()
	target.OnSuccess(50*time.Second, 64)
	for range 4 {
		target.IncSent()
		target.OnSuccess(time.Millisecond, 64)
	}

	for _, tc := range []struct {
		points int
		want   time.Duration
	}{
		{0, 0},
		{2, time.Millisecond},
		{4, time.Millisecond},
		{5, 50 * time.Second},
		{HistoryCapacity + 1, 50 * time.Second},
	} {
		if got := target.PingWindowMax(tc.points); got != tc.want {
			t.Errorf("PingWindowMax(%d) = %v, want %v", tc.points, got, tc.want)
		}
	}
}

func TestTargetStats_SetIPChangeClearsStaleMetadataAndSkipsNoOpBumps(t *testing.T) {
	tgt := NewTargetStats("example.com")
	tgt.SetIP("1.1.1.1")
	tgt.SetASNInfo("AS13335", "US", "Cloudflare")
	tgt.SetPTR("one.one.one.one")
	tgt.SetPathMTU(PathMTUInfo{IP: "1.1.1.1", MTU: 1500, Payload: 1472})

	before := Generation()
	tgt.SetIP("1.1.1.1")
	tgt.SetASNInfo("AS13335", "US", "Cloudflare")
	tgt.SetPTR("one.one.one.one")
	tgt.SetPathMTU(PathMTUInfo{IP: "1.1.1.1", MTU: 1500, Payload: 1472})
	if after := Generation(); after != before {
		t.Fatalf("unchanged metadata bumped Generation() from %d to %d", before, after)
	}

	tgt.SetIP("8.8.8.8")
	v := tgt.GetView()
	if v.IP != "8.8.8.8" {
		t.Fatalf("IP = %q, want 8.8.8.8", v.IP)
	}
	if v.ASN != "" || v.Country != "" || v.Org != "" || v.PTR != "" || v.PMTU != 0 {
		t.Fatalf("stale metadata retained after IP change: ASN=%q Country=%q Org=%q PTR=%q PMTU=%d",
			v.ASN, v.Country, v.Org, v.PTR, v.PMTU)
	}
}

func (r *PortCheckResult) GetView() PortCheckView {
	return r.getViewWindow(HistoryCapacity)
}
