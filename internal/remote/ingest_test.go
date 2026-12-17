package remote

import (
	"errors"
	"io"
	"slices"
	"testing"
	"time"

	"github.com/nagayon-935/mping/internal/stats"
)

// fixture is an Ingest with one target (ID 1) on a clock the test moves.
type fixture struct {
	*Ingest
	target *stats.TargetStats
	now    time.Time
}

// newFixture is past the handshake: hello (sent at 0) arrived at f.now.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{target: stats.NewTargetStats("example.com"), now: time.Now().Add(-time.Hour)}
	f.Ingest = NewIngest(map[uint32]*stats.TargetStats{1: f.target}, 0)
	f.clock = func() time.Time { return f.now }
	f.apply(t, &Hello{Protocol: ProtocolVersion, Version: "v1"})
	f.apply(t, &Ready{})
	return f
}

func (f *fixture) apply(t *testing.T, m Message) {
	t.Helper()
	if err := f.Apply(m); err != nil {
		t.Fatalf("Apply(%T): %v", m, err)
	}
}

func sent(at time.Duration) Event { return Event{ID: 1, Kind: KindSent, At: at} }

func replied(at time.Duration) Event {
	return Event{ID: 1, Kind: KindReply, At: at, RTT: 5 * time.Millisecond, TTL: 64}
}

func TestIngestRequiresTheHandshakeInOrder(t *testing.T) {
	hello := &Hello{Protocol: ProtocolVersion, Version: "v1"}
	ping := &Ping{Events: []Event{sent(1)}}
	tests := map[string][]Message{
		"ready before hello":     {&Ready{}},
		"results before ready":   {hello, ping},
		"hello twice":            {hello, hello},
		"ready twice":            {hello, &Ready{}, &Ready{}},
		"incompatible protocol":  {&Hello{Protocol: ProtocolVersion + 1, Version: "v9"}},
		"unknown target":         {hello, &Ready{}, &Ping{Events: []Event{{ID: 2, Kind: KindSent, At: 1}}}},
		"metadata, unknown":      {hello, &Ready{}, &TargetMeta{ID: 2, IP: "192.0.2.1"}},
		"reply without a send":   {hello, &Ready{}, &Ping{Events: []Event{replied(1)}}},
		"epoch not yet reached":  {hello, &Ready{}, &Ping{Events: []Event{{ID: 1, Epoch: 1, Kind: KindSent, At: 1}}}},
		"older than the hello":   {&Hello{Protocol: ProtocolVersion, Version: "v1", At: 10}, &Ready{}, &Ping{Events: []Event{sent(9)}}},
		"command from the probe": {hello, &Ready{}, &Heartbeat{}},
		"route before ready":     {hello, &Route{ID: 1, At: 1}},
		"route unknown target":   {hello, &Ready{}, &Route{ID: 2, At: 1}},
		"route epoch ahead":      {hello, &Ready{}, &Route{ID: 1, Epoch: 1, At: 1}},
		"route older than hello": {&Hello{Protocol: ProtocolVersion, Version: "v1", At: 10}, &Ready{}, &Route{ID: 1, At: 9}},
		"flap older than hello":  {&Hello{Protocol: ProtocolVersion, Version: "v1", At: 10}, &Ready{}, &Route{ID: 1, At: 11, Flaps: 1, FlapAt: 9}},
	}
	for name, messages := range tests {
		t.Run(name, func(t *testing.T) {
			in := NewIngest(map[uint32]*stats.TargetStats{1: stats.NewTargetStats("a")}, 0)
			for i, m := range messages {
				err := in.Apply(m)
				if last := i == len(messages)-1; last != (err != nil) {
					t.Fatalf("message %d (%T): err = %v", i, m, err)
				}
			}
		})
	}
}

func TestIngestReturnsTheProbesOwnError(t *testing.T) {
	in := NewIngest(nil, 0)
	var remote *Error
	if err := in.Apply(&Error{Code: CodeRawSocket, Message: "not permitted"}); !errors.As(err, &remote) || remote.Code != CodeRawSocket {
		t.Fatalf("err = %v, want the raw_socket error", err)
	}
}

// Results held back by a stalled connection arrive all at once; they must
// keep the spacing they were observed with.
func TestIngestKeepsObservationTimesAfterAStall(t *testing.T) {
	// Arrange
	f := newFixture(t)
	connected := f.now
	var events []Event
	for i := range 10 {
		at := time.Duration(i+1) * time.Second
		events = append(events, sent(at), replied(at))
	}

	// Act
	f.now = connected.Add(30 * time.Second)
	f.apply(t, &Ping{Events: events})

	// Assert
	samples := f.target.HistorySamples(10)
	if len(samples) != 10 {
		t.Fatalf("samples = %d, want 10", len(samples))
	}
	for i, s := range samples {
		if want := connected.Add(time.Duration(i+1) * time.Second); !s.At.Equal(want) {
			t.Errorf("sample %d at %v, want %v", i, s.At, want)
		}
	}
}

func TestIngestNeverRecordsTheFuture(t *testing.T) {
	f := newFixture(t)
	f.apply(t, &Ping{Events: []Event{sent(1 << 62), replied(1<<63 - 1)}})
	if got := f.target.GetView().Health.LastReplyAt; !got.Equal(f.now) {
		t.Fatalf("LastReplyAt = %v, want now (%v)", got, f.now)
	}
}

func TestDisconnectCancelsExactlyTheProbesInFlight(t *testing.T) {
	// Arrange: A is in flight; B could not be sent; C was lost and then
	// answered late; D was answered twice; E was cancelled by a stop.
	f := newFixture(t)
	f.apply(t, &Ping{Events: []Event{
		sent(1),
		{ID: 1, Kind: KindUnsent, At: 2, Reason: "DNS Error"},
		sent(3), {ID: 1, Kind: KindLost, At: 4, Reason: "Timeout"}, {ID: 1, Kind: KindLate, At: 5},
		sent(6), replied(7), {ID: 1, Kind: KindDuplicate, At: 8},
		sent(9), {ID: 1, Kind: KindCancelled, At: 10},
	}})

	// Act
	f.Disconnect()
	f.Disconnect() // idempotent

	// Assert
	v := f.target.GetView()
	if v.Sent != 4 || v.Recv != 1 || v.Loss != 2 || v.LateReplies != 1 || v.Duplicates != 1 {
		t.Errorf("sent=%d recv=%d loss=%d late=%d dup=%d, want 4 1 2 1 1", v.Sent, v.Recv, v.Loss, v.LateReplies, v.Duplicates)
	}
	if v.Cancelled != 2 || v.Interrupted != 1 {
		t.Errorf("cancelled=%d interrupted=%d, want 2 and 1", v.Cancelled, v.Interrupted)
	}
	if err := f.Apply(&Ping{Events: []Event{sent(11)}}); err == nil {
		t.Error("accepted a result after the disconnect")
	}
	if got := f.target.GetView().Sent; got != 4 {
		t.Errorf("sent = %d after a late batch, want 4", got)
	}
}

func TestResetDropsResultsOfTheOldWindow(t *testing.T) {
	// Arrange: one probe in flight when the statistics are reset.
	f := newFixture(t)
	f.apply(t, &Ping{Events: []Event{sent(1)}})

	// Act: its reply is already on the way; the probe then learns of the
	// reset and reports in the new window.
	epoch := f.Reset()
	f.apply(t, &Ping{Events: []Event{replied(2), {ID: 1, Epoch: epoch, Kind: KindSent, At: 3}}})

	// Assert
	v := f.target.GetView()
	if epoch != 1 || v.Sent != 1 || v.Recv != 0 {
		t.Fatalf("epoch=%d sent=%d recv=%d, want 1, 1 and 0", epoch, v.Sent, v.Recv)
	}
	f.Disconnect()
	if v := f.target.GetView(); v.Interrupted != 1 {
		t.Fatalf("interrupted = %d, want only the new window's probe", v.Interrupted)
	}
}

func TestIngestAppliesTargetMetadata(t *testing.T) {
	// Arrange
	f := newFixture(t)
	meta := &TargetMeta{ID: 1, At: time.Second, IP: "192.0.2.1", SourceIP: "198.51.100.2", MTU: 1400,
		ASN: "AS64500", Country: "JP", Org: "Example", PTR: "a.example."}

	// Act
	resolved := f.now.Add(time.Second)
	f.now = f.now.Add(time.Minute)
	f.apply(t, meta)

	// Assert
	v := f.target.GetView()
	if v.IP != meta.IP || v.IfaceMTU != 1400 || v.ASN != "AS64500" || v.Org != "Example" || v.PTR != "a.example." {
		t.Errorf("view = %+v, want the metadata applied", v)
	}
	if len(v.IPHistory) != 1 || !v.IPHistory[0].At.Equal(resolved) {
		t.Errorf("IPHistory = %+v, want one entry at %v", v.IPHistory, resolved)
	}
	if got := f.target.GetView().SourceIP; got != "198.51.100.2" {
		t.Errorf("SourceIP = %q, want the probe's own", got)
	}
	// A route change can leave the destination and the MTU unchanged.
	before := stats.Generation()
	meta.SourceIP = "198.51.100.3"
	f.apply(t, meta)
	if stats.Generation() == before {
		t.Error("a source address change did not trigger a redraw")
	}
	before = stats.Generation()
	f.apply(t, meta)
	if stats.Generation() != before {
		t.Error("unchanged metadata triggered a redraw")
	}
}

// The whole path: statistics observed on the probe, sent as lines over a
// stream, must yield the same numbers at the coordinator.
func TestStreamReproducesTheProbesStatistics(t *testing.T) {
	// Arrange: the probe side, with its own epoch base.
	const epoch = 3
	started := time.Now().Add(-time.Minute)
	source := stats.NewTargetStats("example.com")
	var events []Event
	source.SetProbeObserver(func(e stats.ProbeEvent) { events = append(events, NewEvent(1, epoch, started, e)) })
	for i := range 1200 {
		at := started.Add(time.Duration(i) * 25 * time.Millisecond)
		p := source.NewProbe()
		switch {
		case i%50 == 7:
			p.At(at).OnUnsent("No IPv4 Conn")
		case i%10 == 3:
			p.At(at).IncSent()
			p.At(at.Add(time.Second)).OnFailure(stats.PingTimeoutReason)
		default:
			p.At(at).IncSent()
			p.At(at.Add(20*time.Millisecond)).OnSuccess(time.Duration(1+i%40)*time.Millisecond, 64)
		}
	}
	target := stats.NewTargetStats("example.com")
	in := NewIngest(map[uint32]*stats.TargetStats{1: target}, epoch)
	in.clock = func() time.Time { return started }

	// Act
	pr, pw := io.Pipe()
	go func() {
		messages := []Message{&Hello{Protocol: ProtocolVersion, Version: "v1"}, &Ready{}}
		for batch := range slices.Chunk(events, MaxPerLine) {
			messages = append(messages, &Ping{Events: batch})
		}
		for _, m := range messages {
			b, err := Encode(m)
			if err == nil {
				_, err = pw.Write(b)
			}
			if err != nil {
				_ = pw.CloseWithError(err)
				return
			}
		}
		_ = pw.Close()
	}()
	r := NewReportReader(pr)
	for {
		m, err := r.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		if err := in.Apply(m); err != nil {
			t.Fatalf("Apply: %v", err)
		}
		in.clock = time.Now // everything after hello was observed in the past
	}
	in.Disconnect()

	// Assert
	want, got := source.GetView(), target.GetView()
	if got.Sent != want.Sent || got.Recv != want.Recv || got.Loss != want.Loss || got.Interrupted != 0 {
		t.Errorf("sent/recv/loss/interrupted = %d/%d/%d/%d, want %d/%d/%d/0", got.Sent, got.Recv, got.Loss, got.Interrupted, want.Sent, want.Recv, want.Loss)
	}
	if got.AvgRTT != want.AvgRTT || got.StdDev != want.StdDev || got.Jitter != want.Jitter || got.LastError != want.LastError {
		t.Errorf("avg/stddev/jitter/error = %v/%v/%v/%q, want %v/%v/%v/%q", got.AvgRTT, got.StdDev, got.Jitter, got.LastError, want.AvgRTT, want.StdDev, want.Jitter, want.LastError)
	}
	if got.Health.RecentCompleted != want.Health.RecentCompleted || got.Health.Status != want.Health.Status || !got.LastLossTime.Equal(want.LastLossTime) {
		t.Errorf("health = %+v, want %+v", got.Health, want.Health)
	}
	gs, ws := target.HistorySamples(1200), source.HistorySamples(1200)
	if len(gs) != len(ws) {
		t.Fatalf("samples = %d, want %d", len(gs), len(ws))
	}
	for i := range gs {
		if !gs[i].At.Equal(ws[i].At) {
			t.Fatalf("sample %d at %v, want %v", i, gs[i].At, ws[i].At)
		}
	}
}

func TestIngestAppliesRoutesEpochsFlapTimesAndCallback(t *testing.T) {
	// Arrange
	f := newFixture(t)
	connected := f.now
	type flapCall struct{ host, desc string }
	var flaps []flapCall
	f.OnFlap = func(host, desc string) { flaps = append(flaps, flapCall{host, desc}) }

	// Act: route arrives after a stall; flap_at and at must convert relative to hello.
	f.now = connected.Add(time.Minute)
	f.apply(t, &Route{
		ID: 1, Epoch: 0, At: 10 * time.Second,
		Hops: []Hop{
			{IP: "192.0.2.1", ASN: "AS64500", Sent: 4, Recv: 3, Last: 5 * time.Millisecond, Avg: 4 * time.Millisecond},
			{Sent: 4, Recv: 0},
		},
		Flaps: 1, FlapAt: 7 * time.Second, FlapDesc: "hop 1: 192.0.2.9 → 192.0.2.1", Error: "hop 3 unreachable",
	})

	// Assert: snapshot applied, lastSeen updated, OnFlap called once.
	v := f.target.GetView()
	if len(v.MTRHops) != 2 || v.MTRHops[0].TTL != 1 || v.MTRHops[0].IP != "192.0.2.1" || v.MTRHops[0].LossPct != 25 ||
		v.MTRHops[1].TTL != 2 || v.MTRHops[1].LossPct != 100 || v.MTRError != "hop 3 unreachable" {
		t.Fatalf("route view = %+v", v)
	}
	if v.MTRFlapCount != 1 || !v.MTRLastFlapAt.Equal(connected.Add(7*time.Second)) || v.MTRLastFlapDesc != "hop 1: 192.0.2.9 → 192.0.2.1" {
		t.Fatalf("flap fields = (%d, %v, %q)", v.MTRFlapCount, v.MTRLastFlapAt, v.MTRLastFlapDesc)
	}
	if !f.LastSeen().Equal(connected.Add(10 * time.Second)) {
		t.Fatalf("LastSeen = %v, want %v", f.LastSeen(), connected.Add(10*time.Second))
	}
	if len(flaps) != 1 || flaps[0] != (flapCall{"example.com", "hop 1: 192.0.2.9 → 192.0.2.1"}) {
		t.Fatalf("OnFlap calls = %+v", flaps)
	}

	// Same flap count does not fire OnFlap again; a higher count does.
	f.apply(t, &Route{ID: 1, Epoch: 0, At: 12 * time.Second, Flaps: 1, FlapAt: 7 * time.Second, FlapDesc: "hop 1: 192.0.2.9 → 192.0.2.1"})
	if len(flaps) != 1 {
		t.Fatalf("OnFlap fired without an increase: %+v", flaps)
	}
	f.apply(t, &Route{ID: 1, Epoch: 0, At: 15 * time.Second, Flaps: 2, FlapAt: 14 * time.Second, FlapDesc: "path length: 2 → 3 hops"})
	if len(flaps) != 2 || flaps[1].desc != "path length: 2 → 3 hops" {
		t.Fatalf("OnFlap did not fire on increase: %+v", flaps)
	}

	// After Reset, older epoch routes are dropped.
	epoch := f.Reset()
	f.apply(t, &Route{ID: 1, Epoch: epoch - 1, At: 20 * time.Second, Hops: []Hop{{IP: "198.51.100.1"}}, Flaps: 3, FlapAt: 19 * time.Second, FlapDesc: "old"})
	if v := f.target.GetView(); len(v.MTRHops) != 0 || v.MTRFlapCount != 0 {
		t.Fatalf("old epoch route was not dropped: %+v", v)
	}
	if len(flaps) != 2 {
		t.Fatalf("old epoch route triggered OnFlap: %+v", flaps)
	}
}
