package remote

import (
	"bytes"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/nagayon-935/mping/internal/stats"
)

func validStart() *Start {
	return &Start{IntervalMS: 1000, TimeoutMS: 1000, Size: 56, Network: "ip"}
}

func encode(t *testing.T, m Message) []byte {
	t.Helper()
	b, err := Encode(m)
	if err != nil {
		t.Fatalf("Encode(%T): %v", m, err)
	}
	return b
}

func TestMessagesSurviveTheWire(t *testing.T) {
	commands := []Message{
		&Targets{Targets: []Target{{ID: 1, Host: "example.com"}, {ID: 2, Host: "fe80::1%en0"}}},
		&Start{IntervalMS: 100, TimeoutMS: 30000, Size: 9872, Network: "ip6", Route: RouteMTR, ASN: true, PTR: true, Epoch: 7,
			Interface: "ens19", Source: "fe80::1%ens19"},
		&Heartbeat{},
	}
	reports := []Message{
		&Hello{Protocol: ProtocolVersion, Version: "v1.2.3", Features: []string{"ping", "route"}, At: 5},
		&Ready{},
		&Error{Code: CodeRawSocket, Message: "operation not permitted"},
		&TargetMeta{ID: 1, At: 9, IP: "192.0.2.1", SourceIP: "198.51.100.2", MTU: 1500, ASN: "AS64500", Country: "JP", Org: "Example", PTR: "a.example."},
		&Ping{Events: []Event{
			{ID: 1, Epoch: 7, Kind: KindSent, At: 10},
			{ID: 1, Epoch: 7, Kind: KindReply, At: 20, RTT: time.Millisecond, TTL: 64},
			{ID: 1, Epoch: 7, Kind: KindLost, At: 30, Reason: "Timeout"},
		}},
		&Route{
			ID: 1, Epoch: 7, At: 40,
			Hops: []Hop{
				{IP: "192.0.2.1", ASN: "AS64500", Country: "JP", Org: "Example", PTR: "gw.example.",
					Sent: 5, Recv: 4, Last: 3 * time.Millisecond, Avg: 2 * time.Millisecond,
					Min: time.Millisecond, Max: 4 * time.Millisecond, Jitter: 500 * time.Microsecond},
				{Sent: 5, Recv: 0},
			},
			Flaps: 1, FlapAt: 35, FlapDesc: "hop 1: 192.0.2.9 → 192.0.2.1", Error: "partial",
		},
	}
	for _, dir := range []struct {
		name     string
		messages []Message
		reader   func(io.Reader) *Reader
	}{{"commands", commands, NewCommandReader}, {"reports", reports, NewReportReader}} {
		t.Run(dir.name, func(t *testing.T) {
			// Arrange
			var wire bytes.Buffer
			for _, m := range dir.messages {
				wire.Write(encode(t, m))
			}
			r := dir.reader(&wire)

			// Act + Assert
			for _, want := range dir.messages {
				got, err := r.Next()
				if err != nil {
					t.Fatalf("Next: %v", err)
				}
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("got %+v, want %+v", got, want)
				}
			}
			if _, err := r.Next(); err != io.EOF {
				t.Fatalf("Next at the end = %v, want io.EOF", err)
			}
		})
	}
}

func TestReaderRejectsInvalidInput(t *testing.T) {
	long := strings.Repeat("a", 300)
	commands := map[string]string{
		"not JSON":               `hello`,
		"trailing data":          `{"type":"heartbeat"} {}`,
		"no type":                `{}`,
		"unknown type":           `{"type":"exec"}`,
		"report sent as command": `{"type":"ready"}`,
		"unknown field":          `{"type":"start","interval_ms":1000,"timeout_ms":1000,"size":56,"network":"ip","report_path":"/etc/passwd"}`,
		"interval too short":     `{"type":"start","interval_ms":99,"timeout_ms":1000,"size":56,"network":"ip"}`,
		"interval too long":      `{"type":"start","interval_ms":60001,"timeout_ms":1000,"size":56,"network":"ip"}`,
		"timeout too short":      `{"type":"start","interval_ms":1000,"timeout_ms":9,"size":56,"network":"ip"}`,
		"timeout too long":       `{"type":"start","interval_ms":1000,"timeout_ms":30001,"size":56,"network":"ip"}`,
		"size zero":              `{"type":"start","interval_ms":1000,"timeout_ms":1000,"size":0,"network":"ip"}`,
		"size too large":         `{"type":"start","interval_ms":1000,"timeout_ms":1000,"size":9873,"network":"ip"}`,
		"interface with a space": `{"type":"start","interval_ms":1000,"timeout_ms":1000,"size":56,"network":"ip","interface":"en 0"}`,
		"interface too long":     `{"type":"start","interval_ms":1000,"timeout_ms":1000,"size":56,"network":"ip","interface":"` + strings.Repeat("e", 65) + `"}`,
		"source not an address":  `{"type":"start","interval_ms":1000,"timeout_ms":1000,"size":56,"network":"ip","source":"ens19"}`,
		"unknown network":        `{"type":"start","interval_ms":1000,"timeout_ms":1000,"size":56,"network":"tcp"}`,
		"unknown route":          `{"type":"start","interval_ms":1000,"timeout_ms":1000,"size":56,"network":"ip","route":"bgp"}`,
		"no targets":             `{"type":"targets","targets":[]}`,
		"empty host":             `{"type":"targets","targets":[{"id":1,"host":""}]}`,
		"host with a space":      `{"type":"targets","targets":[{"id":1,"host":"a b"}]}`,
		"host with an escape":    `{"type":"targets","targets":[{"id":1,"host":"a\u001b[2J"}]}`,
		"host too long":          `{"type":"targets","targets":[{"id":1,"host":"` + long + `"}]}`,
		"negative ID":            `{"type":"targets","targets":[{"id":-1,"host":"a"}]}`,
		"too many in one line":   `{"type":"targets","targets":[` + strings.Repeat(`{"id":1,"host":"a"},`, MaxPerLine) + `{"id":1,"host":"a"}]}`,
	}
	ping := func(event string) string { return `{"type":"ping","events":[` + event + `]}` }
	reports := map[string]string{
		"command sent as report": `{"type":"heartbeat"}`,
		"no events":              `{"type":"ping","events":[]}`,
		"unknown kind":           ping(`{"id":1,"kind":"teleported","at":1}`),
		"negative time":          ping(`{"id":1,"kind":"sent","at":-1}`),
		"time out of range":      ping(`{"id":1,"kind":"sent","at":9223372036854775808}`),
		"reply without RTT":      ping(`{"id":1,"kind":"reply","at":1,"ttl":64}`),
		"negative RTT":           ping(`{"id":1,"kind":"reply","at":1,"rtt":-5,"ttl":64}`),
		"absurd RTT":             ping(`{"id":1,"kind":"reply","at":1,"rtt":9223372036854775807,"ttl":64}`),
		"TTL out of range":       ping(`{"id":1,"kind":"reply","at":1,"rtt":5,"ttl":256}`),
		"loss without a reason":  ping(`{"id":1,"kind":"lost","at":1}`),
		"reason of only escapes": ping(`{"id":1,"kind":"lost","at":1,"reason":"\u001b\u0007"}`),
		"reason too long":        ping(`{"id":1,"kind":"lost","at":1,"reason":"` + long + `"}`),
		"sent with an RTT":       ping(`{"id":1,"kind":"sent","at":1,"rtt":5}`),
		"IP is not an address":   `{"type":"target_meta","id":1,"at":1,"ip":"\u001b[31m1.1.1.1"}`,
		"IP zone with an escape": `{"type":"target_meta","id":1,"at":1,"ip":"fe80::1%\u001b[31m"}`,
		"bad source IP":          `{"type":"target_meta","id":1,"at":1,"ip":"192.0.2.1","source_ip":"=cmd()"}`,
		"MTU out of range":       `{"type":"target_meta","id":1,"at":1,"ip":"192.0.2.1","mtu":-1}`,
		"error code not a word":  `{"type":"error","code":"[red]","message":"x"}`,
		"route negative time":    `{"type":"route","id":1,"at":-1}`,
		"route too many hops":    `{"type":"route","id":1,"at":1,"hops":[` + strings.Repeat(`{},`, 64) + `{}]}`,
		"route bad hop IP":       `{"type":"route","id":1,"at":1,"hops":[{"ip":"not-an-ip"}]}`,
		"route bad hop zone":     `{"type":"route","id":1,"at":1,"hops":[{"ip":"fe80::1%\u001b[31m"}]}`,
		"route negative sent":    `{"type":"route","id":1,"at":1,"hops":[{"sent":-1}]}`,
		"route sent overflow":    `{"type":"route","id":1,"at":1,"hops":[{"sent":2147483648}]}`,
		"route negative recv":    `{"type":"route","id":1,"at":1,"hops":[{"sent":1,"recv":-1}]}`,
		"route recv over sent":   `{"type":"route","id":1,"at":1,"hops":[{"sent":1,"recv":2}]}`,
		"route negative last":    `{"type":"route","id":1,"at":1,"hops":[{"last":-1}]}`,
		"route huge last":        `{"type":"route","id":1,"at":1,"hops":[{"last":9223372036854775807}]}`,
		"route negative avg":     `{"type":"route","id":1,"at":1,"hops":[{"avg":-1}]}`,
		"route huge avg":         `{"type":"route","id":1,"at":1,"hops":[{"avg":9223372036854775807}]}`,
		"route negative min":     `{"type":"route","id":1,"at":1,"hops":[{"min":-1}]}`,
		"route huge min":         `{"type":"route","id":1,"at":1,"hops":[{"min":9223372036854775807}]}`,
		"route negative max":     `{"type":"route","id":1,"at":1,"hops":[{"max":-1}]}`,
		"route huge max":         `{"type":"route","id":1,"at":1,"hops":[{"max":9223372036854775807}]}`,
		"route negative jitter":  `{"type":"route","id":1,"at":1,"hops":[{"jitter":-1}]}`,
		"route huge jitter":      `{"type":"route","id":1,"at":1,"hops":[{"jitter":9223372036854775807}]}`,
		"route negative flaps":   `{"type":"route","id":1,"at":1,"flaps":-1}`,
		"route flaps overflow":   `{"type":"route","id":1,"at":1,"flaps":2147483648}`,
		"route flap_at no flaps": `{"type":"route","id":1,"at":1,"flap_at":10}`,
		"route desc no flaps":    `{"type":"route","id":1,"at":1,"flap_desc":"hop 1 changed"}`,
		"route esc desc no flap": `{"type":"route","id":1,"at":1,"flap_desc":"\u001b"}`,
		"route neg flap_at":      `{"type":"route","id":1,"at":1,"flaps":1,"flap_at":-1}`,
		"route error too long":   `{"type":"route","id":1,"at":1,"error":"` + long + `"}`,
		"route desc too long":    `{"type":"route","id":1,"at":1,"flaps":1,"flap_desc":"` + long + `"}`,
		"route hop asn too long": `{"type":"route","id":1,"at":1,"hops":[{"asn":"` + long + `"}]}`,
		"route hop org too long": `{"type":"route","id":1,"at":1,"hops":[{"org":"` + long + `"}]}`,
		"route hop ptr too long": `{"type":"route","id":1,"at":1,"hops":[{"ptr":"` + long + `"}]}`,
	}
	for _, dir := range []struct {
		name   string
		lines  map[string]string
		reader func(io.Reader) *Reader
	}{{"command", commands, NewCommandReader}, {"report", reports, NewReportReader}} {
		for name, line := range dir.lines {
			t.Run(dir.name+"/"+name, func(t *testing.T) {
				m, err := dir.reader(strings.NewReader(line + "\n")).Next()
				if err == nil {
					t.Fatalf("accepted %+v", m)
				}
				if err == io.EOF {
					t.Fatal("reported as a clean end of input")
				}
			})
		}
	}
}

func TestReaderBoundsTheLineLength(t *testing.T) {
	_, err := NewReportReader(strings.NewReader(strings.Repeat("x", MaxLine+1) + "\n")).Next()
	if !errors.Is(err, errLineTooLong) {
		t.Fatalf("err = %v, want errLineTooLong", err)
	}
}

func TestReaderReportsACutOffLine(t *testing.T) {
	_, err := NewReportReader(strings.NewReader(`{"type":"ready"}`)).Next()
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("err = %v, want io.ErrUnexpectedEOF: the connection ended mid-line", err)
	}
}

// A later protocol may add to hello; it must still be readable, so that the
// version mismatch can be reported rather than a syntax error.
func TestHelloToleratesUnknownFields(t *testing.T) {
	m, err := NewReportReader(strings.NewReader(`{"type":"hello","protocol":99,"version":"v9","at":1,"shiny":true}` + "\n")).Next()
	if err != nil {
		t.Fatalf("Next: %v", err)
	}
	if h, ok := m.(*Hello); !ok || h.Protocol != 99 {
		t.Fatalf("got %+v, want hello with protocol 99", m)
	}
}

func TestReceivedTextLosesControlCharacters(t *testing.T) {
	line := `{"type":"target_meta","id":1,"at":1,"ip":"192.0.2.1","org":"Ev\u001bil\n\u202eOrg","ptr":"a.example."}` + "\n"
	m, err := NewReportReader(strings.NewReader(line)).Next()
	if err != nil {
		t.Fatalf("Next: %v", err)
	}
	if got := m.(*TargetMeta).Org; got != "EvilOrg" {
		t.Fatalf("Org = %q, want EvilOrg", got)
	}
	routeLine := `{"type":"route","id":1,"at":1,"hops":[{"ip":"192.0.2.1","org":"Bad\u001bOrg","ptr":"r\n1"}],"flaps":1,"flap_at":1,"flap_desc":"hop\u001b 1","error":"err\u0007"}` + "\n"
	rm, err := NewReportReader(strings.NewReader(routeLine)).Next()
	if err != nil {
		t.Fatalf("Next(route): %v", err)
	}
	rt := rm.(*Route)
	if rt.Hops[0].Org != "BadOrg" || rt.Hops[0].PTR != "r1" || rt.FlapDesc != "hop 1" || rt.Error != "err" {
		t.Fatalf("route texts = %+v", rt)
	}
}

func TestFullLinesFitTheLimit(t *testing.T) {
	// Arrange: the longest texts, of characters JSON writes as six bytes.
	targets := make([]Target, MaxPerLine)
	events := make([]Event, MaxPerLine)
	started := time.Now()
	for i := range MaxPerLine {
		targets[i] = Target{ID: ^uint32(0), Host: strings.Repeat("<", maxHostLen)}
		events[i] = NewEvent(^uint32(0), 1<<62, started, stats.ProbeEvent{
			Kind: stats.ProbeLost, At: started.Add(1 << 62), Reason: strings.Repeat("<", 10*maxTextLen)})
	}

	// Act + Assert: Encode fails on a line over MaxLine.
	encode(t, &Targets{Targets: targets})
	encode(t, &Ping{Events: events})

	// 64 hops with max-length JSON-escaped texts still fit in MaxLine.
	escaped := strings.Repeat("<", 10*maxTextLen)
	hops := make([]stats.HopView, maxRouteHops)
	for i := range hops {
		hops[i] = stats.HopView{
			TTL: i + 1, IP: "ffff:ffff:ffff:ffff:ffff:ffff:255.255.255.255%eth0",
			ASN: escaped, Country: escaped, Org: escaped, PTR: escaped,
			Sent: 1<<31 - 1, Recv: 1<<31 - 1,
			LastRTT: maxRTT, AvgRTT: maxRTT, MinRTT: maxRTT, MaxRTT: maxRTT, Jitter: maxRTT,
		}
	}
	encode(t, NewRoute(^uint32(0), 1<<62, started, started.Add(1<<62), stats.RouteView{
		Hops: hops, FlapCount: 1<<31 - 1, LastFlapAt: started.Add(1 << 62),
		LastFlapDesc: escaped, Error: escaped,
	}))
}

func TestNewRouteAlwaysProducesAValidRoute(t *testing.T) {
	started := time.Now()
	huge := 100 * time.Hour
	manyHops := make([]stats.HopView, 80)
	for i := range manyHops {
		manyHops[i] = stats.HopView{TTL: i + 1, IP: "192.0.2.1", Sent: 1, Recv: 1}
	}
	tests := map[string]struct {
		at   time.Time
		view stats.RouteView
	}{
		"before start and huge values": {
			at: started.Add(-time.Second),
			view: stats.RouteView{
				Hops: []stats.HopView{{
					IP: "bad-ip", ASN: "\x1b" + strings.Repeat("界", 200),
					Sent: 1 << 40, Recv: 1 << 41,
					LastRTT: huge, AvgRTT: -time.Second, MinRTT: huge, MaxRTT: -1, Jitter: huge,
				}},
				FlapCount: 1 << 40, LastFlapAt: started.Add(-time.Minute),
				LastFlapDesc: "\xff\x1b" + strings.Repeat("x", 400),
				Error:        "\x1b[31m" + strings.Repeat("e", 400),
			},
		},
		"flaps zero drops flap_at and flap_desc": {
			at: started.Add(time.Second),
			view: stats.RouteView{
				FlapCount: 0, LastFlapAt: started.Add(time.Second), LastFlapDesc: "stale",
			},
		},
		"negative flaps clamped to zero": {
			at: started.Add(time.Second),
			view: stats.RouteView{
				FlapCount: -3, LastFlapAt: started.Add(time.Second), LastFlapDesc: "stale",
			},
		},
		"more than 64 hops truncated": {
			at:   started.Add(time.Second),
			view: stats.RouteView{Hops: manyHops},
		},
		"non-monotonic min/avg/max accepted": {
			at: started.Add(time.Second),
			view: stats.RouteView{
				Hops: []stats.HopView{{
					IP: "192.0.2.1", Sent: 2, Recv: 1,
					MinRTT: 20 * time.Millisecond, AvgRTT: 5 * time.Millisecond, MaxRTT: 10 * time.Millisecond,
				}},
			},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := NewRoute(1, 0, started, tc.at, tc.view)
			wire := encode(t, r)
			got, err := NewReportReader(bytes.NewReader(wire)).Next()
			if err != nil {
				t.Fatalf("the reader rejects it: %v", err)
			}
			rt := got.(*Route)
			if len(rt.Hops) > maxRouteHops {
				t.Fatalf("len(Hops) = %d, want <= %d", len(rt.Hops), maxRouteHops)
			}
		})
	}

	// Verify conversion back to stats.RouteView sets TTL and computes LossPct.
	flapAt := started.Add(2 * time.Second)
	rt := NewRoute(1, 0, started, started.Add(3*time.Second), stats.RouteView{
		Hops: []stats.HopView{
			{TTL: 99, IP: "192.0.2.1", Sent: 4, Recv: 3, LastRTT: 2 * time.Millisecond},
			{TTL: 88, Sent: 4, Recv: 0},
		},
		FlapCount: 1, LastFlapAt: flapAt, LastFlapDesc: "hop 1 changed", Error: "err",
	})
	v := rt.View(flapAt)
	if len(v.Hops) != 2 || v.Hops[0].TTL != 1 || v.Hops[0].LossPct != 25 ||
		v.Hops[1].TTL != 2 || v.Hops[1].LossPct != 100 ||
		v.FlapCount != 1 || !v.LastFlapAt.Equal(flapAt) || v.LastFlapDesc != "hop 1 changed" || v.Error != "err" {
		t.Fatalf("Route.View = %+v", v)
	}
}

func TestNewEventAlwaysProducesAValidEvent(t *testing.T) {
	started := time.Now()
	for name, e := range map[string]stats.ProbeEvent{
		"observed before the start": {Kind: stats.ProbeSent, At: started.Add(-time.Second)},
		"RTT over the limit":        {Kind: stats.ProbeReply, At: started, RTT: 100 * time.Hour, TTL: 64},
		"empty reason":              {Kind: stats.ProbeLost, At: started},
		"reason with bad UTF-8":     {Kind: stats.ProbeUnsent, At: started, Reason: "\xff\x1b" + strings.Repeat("界", 200)},
		"duplicate":                 {Kind: stats.ProbeDuplicate, At: started},
		"late":                      {Kind: stats.ProbeLate, At: started},
		"cancelled":                 {Kind: stats.ProbeCancelled, At: started},
	} {
		t.Run(name, func(t *testing.T) {
			wire := encode(t, &Ping{Events: []Event{NewEvent(1, 0, started, e)}})
			if _, err := NewReportReader(bytes.NewReader(wire)).Next(); err != nil {
				t.Fatalf("the reader rejects it: %v", err)
			}
		})
	}
}

func TestPlanCollectsTargetsUntilStart(t *testing.T) {
	var b PlanBuilder
	for _, m := range SplitTargets(manyTargets(MaxPerLine + 1)) {
		if _, err := b.Add(m); err != nil {
			t.Fatalf("Add: %v", err)
		}
	}
	plan, err := b.Add(validStart())
	if err != nil {
		t.Fatalf("Add(start): %v", err)
	}
	if plan == nil || len(plan.Targets) != MaxPerLine+1 || plan.Start.IntervalMS != 1000 {
		t.Fatalf("plan = %+v, want every target and the settings", plan)
	}
}

func TestPlanRejectsBadSequences(t *testing.T) {
	one := &Targets{Targets: []Target{{ID: 1, Host: "a"}}}
	tests := map[string][]Message{
		"start without targets": {validStart()},
		"repeated ID":           {one, one},
		"targets after start":   {one, validStart(), &Targets{Targets: []Target{{ID: 2, Host: "b"}}}},
		"second start":          {one, validStart(), validStart()},
		"too many targets":      append(asMessages(SplitTargets(manyTargets(MaxTargets+1))), validStart()),
	}
	for name, messages := range tests {
		t.Run(name, func(t *testing.T) {
			var b PlanBuilder
			for _, m := range messages {
				if _, err := b.Add(m); err != nil {
					return
				}
			}
			t.Fatal("accepted")
		})
	}
}

func manyTargets(n int) []Target {
	targets := make([]Target, n)
	for i := range targets {
		targets[i] = Target{ID: uint32(i), Host: "a"}
	}
	return targets
}

func asMessages(in []*Targets) []Message {
	out := make([]Message, len(in))
	for i, m := range in {
		out[i] = m
	}
	return out
}

func FuzzReportReader(f *testing.F) {
	f.Add([]byte(`{"type":"hello","protocol":1,"version":"v1","at":0}` + "\n" + `{"type":"ready"}` + "\n" +
		`{"type":"ping","events":[{"id":1,"kind":"sent","at":1},{"id":1,"kind":"reply","at":2,"rtt":1,"ttl":64}]}` + "\n"))
	f.Add([]byte(`{"type":"hello","protocol":1,"version":"v1","at":0}` + "\n" + `{"type":"ready"}` + "\n" +
		`{"type":"target_meta","id":1,"at":9223372036854775807,"ip":"fe80::1%en0"}` + "\n"))
	f.Add([]byte(`{"type":"hello","protocol":1,"version":"v1","at":0}` + "\n" + `{"type":"ready"}` + "\n" +
		`{"type":"route","id":1,"at":2,"hops":[{"ip":"192.0.2.1","sent":2,"recv":1,"last":1000}],"flaps":1,"flap_at":1,"flap_desc":"hop 1 changed"}` + "\n"))
	f.Fuzz(func(t *testing.T, data []byte) {
		target := stats.NewTargetStats("a")
		in := NewIngest(map[uint32]*stats.TargetStats{1: target}, 0)
		r := NewReportReader(bytes.NewReader(data))
		for {
			m, err := r.Next()
			if err != nil || in.Apply(m) != nil {
				break
			}
		}
		in.Disconnect()
		v := target.GetView()
		if v.Recv+v.Cancelled > v.Sent {
			t.Fatalf("more probes settled than sent: %+v", v)
		}
		if now := time.Now(); v.LastLossTime.After(now) || v.Health.LastReplyAt.After(now) {
			t.Fatalf("recorded a result in the future: %+v", v)
		}
	})
}
