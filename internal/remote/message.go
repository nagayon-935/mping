// Package remote is the protocol between mping and the `mping __probe` it
// runs on another host over ssh: one JSON message per line. mping sends
// commands on the probe's stdin; the probe sends reports on its stdout.
//
// Neither side trusts the other. Anyone who may run a privileged mping can
// start `mping __probe` by hand, and whatever a host's login shell prints
// ends up in mping's input, so every message is checked as it is read.
package remote

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/nagayon-935/mping/internal/stats"
)

// ProtocolVersion is raised with every incompatible change. Both sides must
// speak the same one; the mping version in hello is only for display.
const ProtocolVersion = 1

// Limits both sides keep to and enforce on each other.
const (
	MaxLine    = 1 << 20 // bytes in one line, its newline included
	MaxPerLine = 500     // targets or events in one message
	MaxTargets = 4096

	maxHostLen      = 253
	maxInterfaceLen = 64
	maxTextLen      = 256
	maxRTT          = time.Hour
	maxMTU          = 1 << 17 // Linux's loopback has 65536
	maxRouteHops    = 64
	maxCount        = 1<<31 - 1
)

// Feature names announced in Hello.Features.
const (
	FeaturePing  = "ping"
	FeatureRoute = "route"
	FeatureBind  = "bind" // Start.Interface and Start.Source
)

// Route monitoring modes for Start.Route.
const (
	RouteOff  = ""
	RoutePath = "path"
	RouteMTR  = "mtr"
)

// Message is one line of the protocol.
type Message interface {
	// kind is the line's "type".
	kind() string
	// check validates the message and strips what must not be displayed.
	check() error
	header() *Header
}

// Header holds the field every message starts with. It is only set on the
// wire: in a Message the Go type already says it.
type Header struct {
	Type string `json:"type,omitempty"`
}

func (h *Header) header() *Header { return h }

// Commands, sent by mping.
type (
	// Target is one host to measure. ID is mping's and never reused.
	Target struct {
		ID   uint32 `json:"id"`
		Host string `json:"host"`
	}

	// Targets adds to the target list, which Start completes. A list longer
	// than MaxPerLine takes several messages (see SplitTargets).
	Targets struct {
		Header
		Targets []Target `json:"targets"`
	}

	// Start begins the measurement.
	Start struct {
		Header
		IntervalMS int    `json:"interval_ms"`
		TimeoutMS  int    `json:"timeout_ms"`
		Size       int    `json:"size"`
		Network    string `json:"network"` // "ip", "ip4" or "ip6"
		Route      string `json:"route,omitempty"`
		ASN        bool   `json:"asn,omitempty"`
		PTR        bool   `json:"ptr,omitempty"`
		Epoch      uint64 `json:"epoch"` // the statistics window results begin in

		// What the probe's host measures through, "" to follow its routes.
		Interface string `json:"interface,omitempty"`
		Source    string `json:"source,omitempty"`
	}

	// Heartbeat tells the probe that mping is still there.
	Heartbeat struct{ Header }
)

// Reports, sent by the probe. At is always the time since the probe process
// started: the hosts' clocks need not agree.
type (
	// Hello is the first line, sent before anything is read.
	Hello struct {
		Header
		Protocol int           `json:"protocol"`
		Version  string        `json:"version"`
		Features []string      `json:"features,omitempty"`
		At       time.Duration `json:"at"`
	}

	// Ready says that the measurement has started.
	Ready struct{ Header }

	// Error is the probe's reason for ending. It is also an error.
	Error struct {
		Header
		Code    string `json:"code"`
		Message string `json:"message"`
	}

	// TargetMeta describes a target as the probe's host sees it. It is sent
	// whole whenever any of it changes.
	TargetMeta struct {
		Header
		ID       uint32        `json:"id"`
		At       time.Duration `json:"at"`
		IP       string        `json:"ip"`
		SourceIP string        `json:"source_ip,omitempty"`
		MTU      int           `json:"mtu,omitempty"`
		ASN      string        `json:"asn,omitempty"`
		Country  string        `json:"country,omitempty"`
		Org      string        `json:"org,omitempty"`
		PTR      string        `json:"ptr,omitempty"`
	}

	// Ping is a batch of ping outcomes, in the order they were observed for
	// each target.
	Ping struct {
		Header
		Events []Event `json:"events"`
	}

	// Route is one target's route snapshot.
	Route struct {
		Header
		ID       uint32        `json:"id"`
		Epoch    uint64        `json:"epoch"`
		At       time.Duration `json:"at"`
		Hops     []Hop         `json:"hops,omitempty"`
		Flaps    int           `json:"flaps,omitempty"`
		FlapAt   time.Duration `json:"flap_at,omitempty"`
		FlapDesc string        `json:"flap_desc,omitempty"`
		Error    string        `json:"error,omitempty"`
	}
)

// Hop is one position along a Route. Its TTL is its 1-based index in Hops.
type Hop struct {
	IP      string        `json:"ip,omitempty"`
	ASN     string        `json:"asn,omitempty"`
	Country string        `json:"country,omitempty"`
	Org     string        `json:"org,omitempty"`
	PTR     string        `json:"ptr,omitempty"`
	Sent    int           `json:"sent,omitempty"`
	Recv    int           `json:"recv,omitempty"`
	Last    time.Duration `json:"last,omitempty"`
	Avg     time.Duration `json:"avg,omitempty"`
	Min     time.Duration `json:"min,omitempty"`
	Max     time.Duration `json:"max,omitempty"`
	Jitter  time.Duration `json:"jitter,omitempty"`
}

// The codes of Error.
const (
	CodeProtocol  = "protocol"
	CodeInput     = "invalid_input"
	CodeRawSocket = "raw_socket"
	CodeOverflow  = "queue_overflow"
	CodeHeartbeat = "heartbeat_lost"
	CodeInternal  = "internal"
)

func (e *Error) Error() string { return fmt.Sprintf("%s (%s)", e.Message, e.Code) }

// Event is one ping outcome. RTT and TTL belong to KindReply, Reason to
// KindLost and KindUnsent.
type Event struct {
	ID     uint32        `json:"id"`
	Epoch  uint64        `json:"epoch"`
	Kind   string        `json:"kind"`
	At     time.Duration `json:"at"`
	RTT    time.Duration `json:"rtt,omitempty"`
	TTL    int           `json:"ttl,omitempty"`
	Reason string        `json:"reason,omitempty"`
}

// The kinds of Event. A sent probe is in flight until it is replied to, lost
// or cancelled; the other kinds leave the number in flight alone.
const (
	KindSent      = "sent"
	KindReply     = "reply"
	KindLost      = "lost"
	KindUnsent    = "unsent" // could not be sent, so KindSent never came
	KindCancelled = "cancelled"
	KindDuplicate = "dup"  // another answer to a replied probe
	KindLate      = "late" // an answer to a lost probe
)

var eventKinds = map[stats.ProbeEventKind]string{
	stats.ProbeSent:      KindSent,
	stats.ProbeReply:     KindReply,
	stats.ProbeLost:      KindLost,
	stats.ProbeUnsent:    KindUnsent,
	stats.ProbeCancelled: KindCancelled,
	stats.ProbeDuplicate: KindDuplicate,
	stats.ProbeLate:      KindLate,
}

// NewEvent is the wire form of an outcome observed on the target id by a
// probe that started at started with epoch (from Start). The result is
// always valid: values out of range are brought into it.
func NewEvent(id uint32, epoch uint64, started time.Time, e stats.ProbeEvent) Event {
	out := Event{ID: id, Epoch: epoch + e.Window, Kind: eventKinds[e.Kind], At: max(0, e.At.Sub(started))}
	switch e.Kind {
	case stats.ProbeReply:
		out.RTT = min(max(e.RTT, 1), maxRTT)
		out.TTL = min(max(e.TTL, 0), 255)
	case stats.ProbeLost, stats.ProbeUnsent:
		if out.Reason = Text(e.Reason); out.Reason == "" {
			out.Reason = "Unknown error"
		}
	}
	return out
}

// NewRoute is the wire form of a route snapshot taken at at for target id by a
// probe that started at started with epoch. The result is always valid: values
// out of range are clamped and texts sanitised.
func NewRoute(id uint32, epoch uint64, started, at time.Time, view stats.RouteView) *Route {
	out := &Route{
		ID:    id,
		Epoch: epoch,
		At:    max(0, at.Sub(started)),
		Flaps: min(max(view.FlapCount, 0), maxCount),
		Error: Text(view.Error),
	}
	if out.Flaps > 0 {
		if !view.LastFlapAt.IsZero() {
			out.FlapAt = max(0, view.LastFlapAt.Sub(started))
		}
		out.FlapDesc = Text(view.LastFlapDesc)
	}
	n := min(len(view.Hops), maxRouteHops)
	if n > 0 {
		out.Hops = make([]Hop, n)
		for i := range n {
			h := view.Hops[i]
			ip := h.IP
			if ip != "" && checkIP("ip", ip) != nil {
				ip = ""
			}
			sent := min(max(h.Sent, 0), maxCount)
			recv := min(max(h.Recv, 0), sent)
			out.Hops[i] = Hop{
				IP:      ip,
				ASN:     Text(h.ASN),
				Country: Text(h.Country),
				Org:     Text(h.Org),
				PTR:     Text(h.PTR),
				Sent:    sent,
				Recv:    recv,
				Last:    clampDuration(h.LastRTT),
				Avg:     clampDuration(h.AvgRTT),
				Min:     clampDuration(h.MinRTT),
				Max:     clampDuration(h.MaxRTT),
				Jitter:  clampDuration(h.Jitter),
			}
		}
	}
	return out
}

func clampDuration(d time.Duration) time.Duration {
	return min(max(d, 0), maxRTT)
}

// View converts m into a stats.RouteView, using flapAt for the last flap's
// local timestamp (ignored when Flaps is 0).
func (m *Route) View(flapAt time.Time) stats.RouteView {
	hops := make([]stats.HopView, len(m.Hops))
	for i, h := range m.Hops {
		var lossPct float64
		if h.Sent > 0 {
			lossPct = float64(h.Sent-h.Recv) / float64(h.Sent) * 100
		}
		hops[i] = stats.HopView{
			TTL:     i + 1,
			IP:      h.IP,
			ASN:     h.ASN,
			Country: h.Country,
			Org:     h.Org,
			PTR:     h.PTR,
			Sent:    h.Sent,
			Recv:    h.Recv,
			LossPct: lossPct,
			LastRTT: h.Last,
			AvgRTT:  h.Avg,
			MinRTT:  h.Min,
			MaxRTT:  h.Max,
			Jitter:  h.Jitter,
		}
	}
	v := stats.RouteView{
		Hops:      hops,
		FlapCount: m.Flaps,
		Error:     m.Error,
	}
	if m.Flaps > 0 {
		v.LastFlapAt = flapAt
		v.LastFlapDesc = m.FlapDesc
	}
	return v
}

// SplitTargets packs targets into as few messages as the limits allow.
func SplitTargets(targets []Target) []*Targets {
	var out []*Targets
	for len(targets) > 0 {
		n := min(len(targets), MaxPerLine)
		out = append(out, &Targets{Targets: targets[:n:n]})
		targets = targets[n:]
	}
	return out
}

// SplitEvents packs events into as few messages as the limits allow.
func SplitEvents(events []Event) []*Ping {
	var out []*Ping
	for len(events) > 0 {
		n := min(len(events), MaxPerLine)
		out = append(out, &Ping{Events: events[:n:n]})
		events = events[n:]
	}
	return out
}

// Text makes s fit a text field: printable, and no longer than the limit.
func Text(s string) string {
	s = printable(s)
	if len(s) <= maxTextLen {
		return s
	}
	end := maxTextLen
	for !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end]
}

// printable drops control and formatting characters (terminal escapes, line
// breaks, bidirectional overrides).
func printable(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return -1
	}, strings.ToValidUTF8(s, "�"))
}

// Encode returns m as one line. It fails on a message the reader would
// reject. Commands are left unchanged, so one can go to several probes.
func Encode(m Message) ([]byte, error) {
	if err := m.check(); err != nil {
		return nil, fmt.Errorf("encode %s: %w", m.kind(), err)
	}
	b, err := json.Marshal(m)
	if err != nil {
		return nil, fmt.Errorf("encode %s: %w", m.kind(), err)
	}
	line := append(make([]byte, 0, len(b)+32), `{"type":"`+m.kind()+`"`...)
	if len(b) > len("{}") {
		line = append(line, ',')
	}
	line = append(append(line, b[1:]...), '\n')
	if len(line) > MaxLine {
		return nil, fmt.Errorf("encode %s: %w", m.kind(), errLineTooLong)
	}
	return line, nil
}
