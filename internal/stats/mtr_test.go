package stats

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestMTRStats_RecordReplyAndLoss(t *testing.T) {
	m := NewMTRStats()
	m.EnsureLen(3)

	m.RecordReply(1, "10.0.0.1", HopAnnotation{}, 10*time.Millisecond)
	m.RecordReply(1, "10.0.0.1", HopAnnotation{}, 20*time.Millisecond)
	m.RecordLoss(1)

	hops := m.View()
	if len(hops) != 3 {
		t.Fatalf("expected 3 hops, got %d", len(hops))
	}

	h := hops[0] // TTL=1
	if h.TTL != 1 {
		t.Errorf("TTL: want 1, got %d", h.TTL)
	}
	if h.IP != "10.0.0.1" {
		t.Errorf("IP: want 10.0.0.1, got %q", h.IP)
	}
	if h.Sent != 3 {
		t.Errorf("Sent: want 3, got %d", h.Sent)
	}
	if h.Recv != 2 {
		t.Errorf("Recv: want 2, got %d", h.Recv)
	}
	wantLoss := 100.0 / 3.0
	if diff := h.LossPct - wantLoss; diff > 0.01 || diff < -0.01 {
		t.Errorf("LossPct: want ~%.2f, got %.2f", wantLoss, h.LossPct)
	}
	if h.MinRTT != 10*time.Millisecond {
		t.Errorf("MinRTT: want 10ms, got %v", h.MinRTT)
	}
	if h.MaxRTT != 20*time.Millisecond {
		t.Errorf("MaxRTT: want 20ms, got %v", h.MaxRTT)
	}
	wantAvg := 15 * time.Millisecond
	if h.AvgRTT != wantAvg {
		t.Errorf("AvgRTT: want %v, got %v", wantAvg, h.AvgRTT)
	}
	if h.LastRTT != 20*time.Millisecond {
		t.Errorf("LastRTT: want 20ms, got %v", h.LastRTT)
	}
}

func TestMTRStats_StarHop(t *testing.T) {
	m := NewMTRStats()
	m.EnsureLen(2)

	// hop at TTL=2 never responds
	m.RecordLoss(2)
	m.RecordLoss(2)

	hops := m.View()
	h := hops[1] // TTL=2
	if h.IP != "" {
		t.Errorf("IP: want empty for * hop, got %q", h.IP)
	}
	if h.LossPct != 100.0 {
		t.Errorf("LossPct: want 100, got %v", h.LossPct)
	}
	if h.Sent != 2 {
		t.Errorf("Sent: want 2, got %d", h.Sent)
	}
	if h.Recv != 0 {
		t.Errorf("Recv: want 0, got %d", h.Recv)
	}
}

// fillHops sizes m to n hops and records a reply for each, so a test can
// check which hops survive a resize.
func fillHops(m *MTRStats, n int) {
	m.EnsureLen(n)
	for ttl := 1; ttl <= n; ttl++ {
		m.RecordReply(ttl, fmt.Sprintf("10.0.0.%d", ttl), HopAnnotation{ASN: "AS1234"}, time.Duration(ttl)*time.Millisecond)
	}
}

// assertHopsKept checks that the first n hops still hold what fillHops recorded.
func assertHopsKept(t *testing.T, hops []HopView, n int) {
	t.Helper()
	for i := range n {
		if want := fmt.Sprintf("10.0.0.%d", i+1); hops[i].IP != want || hops[i].ASN != "AS1234" {
			t.Errorf("hop %d lost its data: IP=%q ASN=%q, want IP=%q ASN=AS1234", i, hops[i].IP, hops[i].ASN, want)
		}
	}
}

func TestMTRStats_EnsureLen(t *testing.T) {
	tests := []struct {
		name    string
		start   int
		n       int
		wantLen int
	}{
		{"grows and preserves existing hops", 2, 4, 4},
		// A smaller n is a no-op: don't discard data.
		{"smaller n is a no-op", 5, 3, 5},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := NewMTRStats()
			fillHops(m, tt.start)

			m.EnsureLen(tt.n)

			hops := m.View()
			if len(hops) != tt.wantLen {
				t.Fatalf("len = %d, want %d", len(hops), tt.wantLen)
			}
			assertHopsKept(t, hops, tt.start)
		})
	}
}

func TestMTRStats_TruncateLen(t *testing.T) {
	tests := []struct {
		name    string
		start   int
		n       int
		wantLen int
	}{
		{"shrinks and keeps the leading hops", 5, 2, 2},
		{"longer n is a no-op", 3, 5, 3},
		{"equal n is a no-op", 3, 3, 3},
		{"zero empties the list", 3, 0, 0},
		{"negative n is treated as zero", 3, -1, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := NewMTRStats()
			fillHops(m, tt.start)

			m.TruncateLen(tt.n)

			hops := m.View()
			if len(hops) != tt.wantLen {
				t.Fatalf("len = %d, want %d", len(hops), tt.wantLen)
			}
			assertHopsKept(t, hops, tt.wantLen)
		})
	}
}

// TestMTRStats_HopIdentityStored verifies that both RecordReply and SetIP
// store a hop's IP, ASN, country, and org.
func TestMTRStats_HopIdentityStored(t *testing.T) {
	m := NewMTRStats()
	m.EnsureLen(2)

	m.RecordReply(1, "8.8.8.8", HopAnnotation{ASN: "AS15169", Country: "US", Org: "Google LLC"}, 10*time.Millisecond)
	m.SetIP(2, "1.1.1.1", HopAnnotation{ASN: "AS13335", Country: "AU", Org: "Cloudflare"})

	hops := m.View()

	if hops[0].IP != "8.8.8.8" || hops[0].ASN != "AS15169" {
		t.Errorf("hop1 IP/ASN: want 8.8.8.8/AS15169, got %q/%q", hops[0].IP, hops[0].ASN)
	}
	if hops[1].IP != "1.1.1.1" || hops[1].ASN != "AS13335" {
		t.Errorf("hop2 IP/ASN: want 1.1.1.1/AS13335, got %q/%q", hops[1].IP, hops[1].ASN)
	}
	if hops[0].Country != "US" {
		t.Errorf("hop1 Country: want US, got %q", hops[0].Country)
	}
	if hops[0].Org != "Google LLC" {
		t.Errorf("hop1 Org: want Google LLC, got %q", hops[0].Org)
	}
	if hops[1].Country != "AU" {
		t.Errorf("hop2 Country: want AU, got %q", hops[1].Country)
	}
	if hops[1].Org != "Cloudflare" {
		t.Errorf("hop2 Org: want Cloudflare, got %q", hops[1].Org)
	}
}

func TestMTRStats_Reset(t *testing.T) {
	m := NewMTRStats()
	m.EnsureLen(2)
	m.RecordReply(1, "10.0.0.1", HopAnnotation{}, 5*time.Millisecond)
	m.Reset()

	hops := m.View()
	if len(hops) != 0 {
		t.Errorf("after Reset, want 0 hops, got %d", len(hops))
	}
}

func TestMTRStats_ConcurrentAccess(t *testing.T) {
	m := NewMTRStats()
	m.EnsureLen(5)

	var wg sync.WaitGroup
	for i := range 50 {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			ttl := (n % 5) + 1
			if n%3 == 0 {
				m.RecordLoss(ttl)
			} else {
				m.RecordReply(ttl, "10.0.0.1", HopAnnotation{}, time.Duration(n)*time.Millisecond)
			}
		}(i)
	}
	// Concurrent reads
	for range 10 {
		wg.Go(func() {
			_ = m.View()
		})
	}
	wg.Wait()

	// 50 probes, of which n = 0, 3, ..., 48 (17 of them) were losses.
	sent, recv := 0, 0
	for _, h := range m.View() {
		sent += h.Sent
		recv += h.Recv
	}
	if sent != 50 || recv != 33 {
		t.Errorf("total sent/recv = %d/%d, want 50/33 (concurrent updates were lost)", sent, recv)
	}
}

func TestTargetStats_MTRIntegration(t *testing.T) {
	ts := NewTargetStats("example.com")
	m := ts.MTR()
	if m == nil {
		t.Fatal("MTR() returned nil")
	}

	// same instance on second call
	if ts.MTR() != m {
		t.Error("MTR() must return the same instance")
	}

	m.EnsureLen(2)
	m.RecordReply(1, "10.0.0.1", HopAnnotation{}, 10*time.Millisecond)

	// GetView should include MTR snapshot
	v := ts.GetView()
	if len(v.MTRHops) != 2 {
		t.Fatalf("GetView MTRHops: want 2, got %d", len(v.MTRHops))
	}
	if v.MTRHops[0].IP != "10.0.0.1" {
		t.Errorf("GetView MTRHops[0].IP: want 10.0.0.1, got %q", v.MTRHops[0].IP)
	}
}

func TestMTRStats_RouteSnapshot(t *testing.T) {
	m := NewMTRStats()
	m.EnsureLen(3)
	m.SetIP(1, "10.0.0.1", HopAnnotation{})
	m.SetIP(2, "10.0.0.2", HopAnnotation{})
	m.SetIP(3, "8.8.8.8", HopAnnotation{})

	snap := m.RouteSnapshot()
	if len(snap) != 3 {
		t.Fatalf("want 3 IPs, got %d", len(snap))
	}
	want := []string{"10.0.0.1", "10.0.0.2", "8.8.8.8"}
	for i, ip := range want {
		if snap[i] != ip {
			t.Errorf("snap[%d]: want %q, got %q", i, ip, snap[i])
		}
	}
}

func TestMTRStats_CheckFlap_NoChange(t *testing.T) {
	m := NewMTRStats()
	m.EnsureLen(2)
	m.SetIP(1, "10.0.0.1", HopAnnotation{})
	m.SetIP(2, "8.8.8.8", HopAnnotation{})

	prev := m.RouteSnapshot()
	changed, _ := m.CheckFlap(prev, time.Now())
	if changed {
		t.Error("identical routes should not trigger a flap")
	}
	count, _, _ := m.FlapInfo()
	if count != 0 {
		t.Errorf("flapCount: want 0, got %d", count)
	}
}

func TestMTRStats_CheckFlap_IPChanged(t *testing.T) {
	m := NewMTRStats()
	m.EnsureLen(3)
	m.SetIP(1, "10.0.0.1", HopAnnotation{})
	m.SetIP(2, "10.0.0.2", HopAnnotation{})
	m.SetIP(3, "8.8.8.8", HopAnnotation{})

	prev := m.RouteSnapshot()
	// Simulate re-discovery: hop 2 changes
	m.SetIP(2, "10.0.0.99", HopAnnotation{})

	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	changed, desc := m.CheckFlap(prev, now)
	if !changed {
		t.Fatal("expected flap to be detected")
	}
	if !strings.Contains(desc, "10.0.0.2") || !strings.Contains(desc, "10.0.0.99") {
		t.Errorf("desc should mention old and new IPs, got %q", desc)
	}

	count, at, storedDesc := m.FlapInfo()
	if count != 1 {
		t.Errorf("flapCount: want 1, got %d", count)
	}
	if !at.Equal(now) {
		t.Errorf("lastFlapAt: want %v, got %v", now, at)
	}
	if storedDesc != desc {
		t.Errorf("storedDesc mismatch: want %q, got %q", desc, storedDesc)
	}
}

func TestMTRStats_CheckFlap_LengthChanged(t *testing.T) {
	m := NewMTRStats()
	m.EnsureLen(2)
	m.SetIP(1, "10.0.0.1", HopAnnotation{})
	m.SetIP(2, "8.8.8.8", HopAnnotation{})

	prev := m.RouteSnapshot()
	// Simulate re-discovery: path grew by one hop
	m.EnsureLen(3)
	m.SetIP(3, "1.2.3.4", HopAnnotation{})

	changed, _ := m.CheckFlap(prev, time.Now())
	if !changed {
		t.Error("path length change should trigger a flap")
	}
}

// TestMTRStats_CheckFlap_SilentHop checks that a hop that was silent in one
// discovery is no route change by itself, but does not hide a real one.
func TestMTRStats_CheckFlap_SilentHop(t *testing.T) {
	tests := []struct {
		name      string
		prev, cur []string
		want      bool
	}{
		{"a silent hop answers", []string{"10.0.0.1", "", "8.8.8.8"}, []string{"10.0.0.1", "10.0.0.2", "8.8.8.8"}, false},
		{"a hop falls silent", []string{"10.0.0.1", "10.0.0.2", "8.8.8.8"}, []string{"10.0.0.1", "", "8.8.8.8"}, false},
		{"another hop changes too", []string{"10.0.0.1", "", "8.8.8.8"}, []string{"10.0.0.9", "10.0.0.2", "8.8.8.8"}, true},
		{"the path grows past a silent hop", []string{"", "8.8.8.8"}, []string{"", "10.0.0.2", "8.8.8.8"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := NewMTRStats()
			m.EnsureLen(len(tt.cur))
			for i, ip := range tt.cur {
				m.SetIP(i+1, ip, HopAnnotation{})
			}

			changed, desc := m.CheckFlap(tt.prev, time.Now())

			count, _, _ := m.FlapInfo()
			if changed != tt.want || (count == 1) != tt.want || (desc != "") != tt.want {
				t.Fatalf("CheckFlap = (%v, %q), count %d; want flap=%v", changed, desc, count, tt.want)
			}
		})
	}
}

func TestMTRStats_CheckFlap_Cumulative(t *testing.T) {
	m := NewMTRStats()
	m.EnsureLen(1)
	m.SetIP(1, "10.0.0.1", HopAnnotation{})

	for i := 2; i <= 4; i++ {
		prev := m.RouteSnapshot()
		m.SetIP(1, fmt.Sprintf("10.0.0.%d", i), HopAnnotation{})
		changed, _ := m.CheckFlap(prev, time.Now())
		if !changed {
			t.Errorf("iteration %d: expected flap", i)
		}
	}
	count, _, _ := m.FlapInfo()
	if count != 3 {
		t.Errorf("flapCount: want 3, got %d", count)
	}
}

func TestTargetStats_GetView_FlapFields(t *testing.T) {
	ts := NewTargetStats("example.com")
	m := ts.MTR()
	m.EnsureLen(2)
	m.SetIP(1, "10.0.0.1", HopAnnotation{})
	m.SetIP(2, "8.8.8.8", HopAnnotation{})

	prev := m.RouteSnapshot()
	m.SetIP(1, "10.0.0.99", HopAnnotation{})
	now := time.Now()
	m.CheckFlap(prev, now)

	v := ts.GetView()
	if v.MTRFlapCount != 1 {
		t.Errorf("MTRFlapCount: want 1, got %d", v.MTRFlapCount)
	}
	if v.MTRLastFlapAt.IsZero() {
		t.Error("MTRLastFlapAt should not be zero after a flap")
	}
}

func TestTargetStats_ResetClearsMTR(t *testing.T) {
	ts := NewTargetStats("example.com")
	m := ts.MTR()
	m.EnsureLen(3)
	m.RecordReply(1, "10.0.0.1", HopAnnotation{}, 5*time.Millisecond)

	ts.Reset()
	hops := m.View()
	if len(hops) != 0 {
		t.Errorf("Reset should clear MTR hops, got %d", len(hops))
	}
}

func TestMTRStats_OutOfRangeHopsAreIgnored(t *testing.T) {
	m := NewMTRStats()
	m.EnsureLen(2)

	for _, ttl := range []int{0, 3} {
		m.RecordReply(ttl, "192.0.2.9", HopAnnotation{}, time.Millisecond)
		m.RecordLoss(ttl)
		m.SetIP(ttl, "192.0.2.9", HopAnnotation{})
	}

	for _, hop := range m.View() {
		if hop.Sent != 0 || hop.IP != "" {
			t.Fatalf("hop %d changed by an out-of-range ttl: %+v", hop.TTL, hop)
		}
	}
}

func TestBuildFlapDescListsEveryChangedHopWithStarsForSilence(t *testing.T) {
	got := buildFlapDesc([]string{"192.0.2.1", "", "192.0.2.3"}, []string{"192.0.2.1", "198.51.100.2", ""})

	want := "hop 2: * → 198.51.100.2; hop 3: 192.0.2.3 → *"
	if got != want {
		t.Fatalf("buildFlapDesc = %q, want %q", got, want)
	}
}

func TestMTRStats_PTRFollowsTheResponder(t *testing.T) {
	m := NewMTRStats()
	m.EnsureLen(1)
	m.SetIP(1, "10.0.0.1", HopAnnotation{})
	m.AnnotateIP("10.0.0.2", "", "", "", "other.example") // not this hop's responder
	if got := m.View()[0].PTR; got != "" {
		t.Fatalf("PTR for another IP was recorded: %q", got)
	}
	m.AnnotateIP("10.0.0.1", "", "", "", "gw.example")
	if got := m.View()[0].PTR; got != "gw.example" {
		t.Fatalf("PTR = %q, want gw.example", got)
	}
	m.RecordReply(1, "10.0.0.1", HopAnnotation{}, time.Millisecond)
	if got := m.View()[0].PTR; got != "gw.example" {
		t.Fatalf("a reply from the same responder dropped the PTR: %q", got)
	}
	m.RecordReply(1, "10.0.0.9", HopAnnotation{}, time.Millisecond)
	if got := m.View()[0].PTR; got != "" {
		t.Fatalf("PTR of the previous responder kept: %q", got)
	}
}

func TestMTRStats_ErrorIsClearedByReset(t *testing.T) {
	m := NewMTRStats()
	m.SetError("resolve example.invalid: no such host")
	if got := m.Error(); got != "resolve example.invalid: no such host" {
		t.Fatalf("Error() = %q", got)
	}
	m.Reset()
	if got := m.Error(); got != "" {
		t.Fatalf("Error() after Reset = %q, want empty", got)
	}
}

// TestMTRStats_IPChangeClearsStaleAnnotations verifies a hop that starts
// answering from a different router does not keep the previous router's
// ASN, country, org or PTR until a fresh lookup finishes.
func TestMTRStats_IPChangeClearsStaleAnnotations(t *testing.T) {
	// Arrange
	m := NewMTRStats()
	m.EnsureLen(1)
	m.SetIP(1, "10.0.0.1", HopAnnotation{ASN: "AS1", Country: "JP", Org: "org-1"})
	m.AnnotateIP("10.0.0.1", "", "", "", "gw1.example")

	// Act
	m.RecordReply(1, "10.0.0.9", HopAnnotation{}, time.Millisecond)

	// Assert
	h := m.View()[0]
	if h.IP != "10.0.0.9" || h.ASN != "" || h.Country != "" || h.Org != "" || h.PTR != "" {
		t.Fatalf("hop = %+v, want new IP with no stale annotations", h)
	}
}

// TestMTRStats_AnnotateIPAppliesOnlyToMatchingHops verifies late lookup
// results are not applied to a hop whose responder has since changed.
func TestMTRStats_AnnotateIPAppliesOnlyToMatchingHops(t *testing.T) {
	// Arrange
	m := NewMTRStats()
	m.EnsureLen(3)
	m.SetIP(1, "10.0.0.1", HopAnnotation{})
	m.SetIP(2, "10.0.0.2", HopAnnotation{})
	m.SetIP(3, "10.0.0.1", HopAnnotation{})

	// Act
	m.AnnotateIP("10.0.0.1", "AS1", "JP", "org-1", "gw1.example")

	// Assert
	hops := m.View()
	for _, i := range []int{0, 2} {
		if hops[i].ASN != "AS1" || hops[i].Org != "org-1" || hops[i].PTR != "gw1.example" {
			t.Errorf("hop %d = %+v, want annotated", i+1, hops[i])
		}
	}
	if hops[1].ASN != "" || hops[1].PTR != "" {
		t.Errorf("hop 2 = %+v, want untouched", hops[1])
	}
}

func TestMTRStats_SnapshotAndReplace(t *testing.T) {
	// Snapshot returns hops, flap info and error consistently for local data.
	local := NewMTRStats()
	local.EnsureLen(2)
	local.SetIP(1, "10.0.0.1", HopAnnotation{ASN: "AS64500", Country: "JP", Org: "Example", PTR: "gw.example."})
	local.RecordReply(1, "10.0.0.1", HopAnnotation{}, 10*time.Millisecond)
	local.RecordLoss(1)
	local.SetIP(2, "10.0.0.2", HopAnnotation{})
	flapAt := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
	local.CheckFlap([]string{"10.0.0.9", "10.0.0.2"}, flapAt)
	local.SetError("partial failure")

	snap := local.Snapshot()
	if len(snap.Hops) != 2 || snap.Hops[0].IP != "10.0.0.1" || snap.Hops[0].Sent != 2 || snap.Hops[0].Recv != 1 ||
		snap.Hops[0].LossPct != 50 || snap.Hops[0].PTR != "gw.example." ||
		snap.FlapCount != 1 || !snap.LastFlapAt.Equal(flapAt) || snap.LastFlapDesc == "" ||
		snap.Error != "partial failure" {
		t.Fatalf("local Snapshot = %+v", snap)
	}

	// Replace stores a remote snapshot without replaying replies, and copies Hops in and out.
	remote := NewMTRStats()
	in := RouteView{
		Hops: []HopView{
			{TTL: 1, IP: "192.0.2.1", ASN: "AS64500", Country: "JP", Org: "Example", PTR: "r1.example.",
				Sent: 4, Recv: 3, LossPct: 25, LastRTT: 8 * time.Millisecond, AvgRTT: 5 * time.Millisecond,
				MinRTT: 4 * time.Millisecond, MaxRTT: 9 * time.Millisecond, Jitter: time.Millisecond},
			{TTL: 2, Sent: 4, Recv: 0, LossPct: 100},
		},
		FlapCount:    2,
		LastFlapAt:   flapAt,
		LastFlapDesc: "hop 1: 192.0.2.9 → 192.0.2.1",
		Error:        "hop 3 unreachable",
	}

	genBefore := Generation()
	remote.Replace(in)
	genAfter := Generation()
	if genAfter == genBefore {
		t.Fatal("Replace with new state did not bump generation")
	}

	// Mutating the caller's input slice must not affect stored data.
	in.Hops[0].IP = "198.51.100.99"
	in.Hops[0].Sent = 999

	// Identical Replace must not bump generation (even with a different time.Location for the same instant).
	same := remote.Snapshot()
	same.LastFlapAt = flapAt.In(time.FixedZone("JST", 9*3600))
	remote.Replace(same)
	if Generation() != genAfter {
		t.Fatal("Replace with identical snapshot bumped generation")
	}

	// View, FlapInfo, Error and Snapshot all agree.
	gotSnap := remote.Snapshot()
	gotView := remote.View()
	gotFlaps, gotFlapAt, gotFlapDesc := remote.FlapInfo()
	gotErr := remote.Error()
	if len(gotSnap.Hops) != 2 || gotSnap.Hops[0].IP != "192.0.2.1" || gotSnap.Hops[0].Sent != 4 ||
		gotSnap.Hops[0].AvgRTT != 5*time.Millisecond || gotSnap.Hops[0].LossPct != 25 {
		t.Fatalf("Snapshot after Replace = %+v", gotSnap)
	}
	if len(gotView) != 2 || gotView[0] != gotSnap.Hops[0] || gotView[1] != gotSnap.Hops[1] {
		t.Fatalf("View = %+v, want %+v", gotView, gotSnap.Hops)
	}
	if gotFlaps != 2 || !gotFlapAt.Equal(flapAt) || gotFlapDesc != "hop 1: 192.0.2.9 → 192.0.2.1" || gotErr != "hop 3 unreachable" {
		t.Fatalf("FlapInfo/Error = (%d, %v, %q, %q)", gotFlaps, gotFlapAt, gotFlapDesc, gotErr)
	}

	// Mutating returned slices must not affect stored data.
	gotSnap.Hops[0].IP = "mutated"
	gotView[0].ASN = "mutated"
	if check := remote.Snapshot(); check.Hops[0].IP != "192.0.2.1" || check.Hops[0].ASN != "AS64500" {
		t.Fatalf("returned slice aliased internal state: %+v", check.Hops[0])
	}

	// TargetStats.GetView reflects the replaced snapshot.
	ts := NewTargetStats("example.com")
	ts.MTR().Replace(remote.Snapshot())
	tv := ts.GetView()
	if len(tv.MTRHops) != 2 || tv.MTRFlapCount != 2 || !tv.MTRLastFlapAt.Equal(flapAt) ||
		tv.MTRLastFlapDesc != "hop 1: 192.0.2.9 → 192.0.2.1" || tv.MTRError != "hop 3 unreachable" {
		t.Fatalf("TargetStats.GetView = %+v", tv)
	}

	// ResetCounters keeps the route identity and clears counters, flaps and error.
	remote.ResetCounters()
	afterCounters := remote.Snapshot()
	if len(afterCounters.Hops) != 2 {
		t.Fatalf("ResetCounters dropped hops: %+v", afterCounters)
	}
	h0 := afterCounters.Hops[0]
	if h0.TTL != 1 || h0.IP != "192.0.2.1" || h0.ASN != "AS64500" || h0.Country != "JP" || h0.Org != "Example" || h0.PTR != "r1.example." {
		t.Errorf("ResetCounters lost hop identity: %+v", h0)
	}
	if h0.Sent != 0 || h0.Recv != 0 || h0.LossPct != 0 || h0.LastRTT != 0 || h0.AvgRTT != 0 || h0.MinRTT != 0 || h0.MaxRTT != 0 || h0.Jitter != 0 {
		t.Errorf("ResetCounters left counters: %+v", h0)
	}
	if afterCounters.FlapCount != 0 || !afterCounters.LastFlapAt.IsZero() || afterCounters.LastFlapDesc != "" || afterCounters.Error != "" {
		t.Errorf("ResetCounters left flap/error: %+v", afterCounters)
	}

	// Reset clears everything.
	remote.Reset()
	afterReset := remote.Snapshot()
	if len(afterReset.Hops) != 0 || afterReset.FlapCount != 0 || !afterReset.LastFlapAt.IsZero() || afterReset.LastFlapDesc != "" || afterReset.Error != "" {
		t.Fatalf("after Reset = %+v, want empty", afterReset)
	}
}
