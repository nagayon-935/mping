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
		&Start{IntervalMS: 100, TimeoutMS: 30000, Size: 9872, Network: "ip6", ASN: true, PTR: true, Epoch: 7},
		&Heartbeat{},
	}
	reports := []Message{
		&Hello{Protocol: ProtocolVersion, Version: "v1.2.3", Features: []string{"ping"}, At: 5},
		&Ready{},
		&Error{Code: CodeRawSocket, Message: "operation not permitted"},
		&TargetMeta{ID: 1, At: 9, IP: "192.0.2.1", SourceIP: "198.51.100.2", MTU: 1500, ASN: "AS64500", Country: "JP", Org: "Example", PTR: "a.example."},
		&Ping{Events: []Event{
			{ID: 1, Epoch: 7, Kind: KindSent, At: 10},
			{ID: 1, Epoch: 7, Kind: KindReply, At: 20, RTT: time.Millisecond, TTL: 64},
			{ID: 1, Epoch: 7, Kind: KindLost, At: 30, Reason: "Timeout"},
		}},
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
		"unknown network":        `{"type":"start","interval_ms":1000,"timeout_ms":1000,"size":56,"network":"tcp"}`,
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
