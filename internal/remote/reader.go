package remote

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"regexp"
	"strings"
	"time"
	"unicode"
)

var errLineTooLong = fmt.Errorf("line longer than %d bytes", MaxLine)

// Reader reads the messages of one direction.
type Reader struct {
	r     *bufio.Reader
	known map[string]func() Message
}

// NewCommandReader reads what mping sends.
func NewCommandReader(r io.Reader) *Reader {
	return newReader(r, func() Message { return &Targets{} }, func() Message { return &Start{} }, func() Message { return &Heartbeat{} })
}

// NewReportReader reads what a probe sends.
func NewReportReader(r io.Reader) *Reader {
	return newReader(r, func() Message { return &Hello{} }, func() Message { return &Ready{} }, func() Message { return &Error{} },
		func() Message { return &TargetMeta{} }, func() Message { return &Ping{} }, func() Message { return &Route{} })
}

func newReader(r io.Reader, messages ...func() Message) *Reader {
	known := make(map[string]func() Message, len(messages))
	for _, m := range messages {
		known[m().kind()] = m
	}
	return &Reader{r: bufio.NewReaderSize(r, MaxLine), known: known}
}

// Next returns the next message, or io.EOF once the input has ended after a
// complete line. After any other error the input cannot be trusted further.
func (r *Reader) Next() (Message, error) {
	line, err := r.r.ReadSlice('\n')
	switch {
	case errors.Is(err, bufio.ErrBufferFull):
		return nil, errLineTooLong
	case errors.Is(err, io.EOF) && len(line) > 0:
		return nil, io.ErrUnexpectedEOF
	case err != nil:
		return nil, err
	}
	var h Header
	if err := json.Unmarshal(line, &h); err != nil {
		return nil, fmt.Errorf("not a message: %w", err)
	}
	create, ok := r.known[h.Type]
	if !ok {
		return nil, fmt.Errorf("unexpected message type %q", Text(h.Type))
	}
	m := create()
	dec := json.NewDecoder(bytes.NewReader(line))
	if _, isHello := m.(*Hello); !isHello {
		// hello must stay readable across versions to report the mismatch.
		dec.DisallowUnknownFields()
	}
	if err := dec.Decode(m); err != nil {
		return nil, fmt.Errorf("%s: %w", h.Type, err)
	}
	if err := m.check(); err != nil {
		return nil, fmt.Errorf("%s: %w", h.Type, err)
	}
	m.header().Type = "" // known from the Go type
	return m, nil
}

func (*Targets) kind() string    { return "targets" }
func (*Start) kind() string      { return "start" }
func (*Heartbeat) kind() string  { return "heartbeat" }
func (*Hello) kind() string      { return "hello" }
func (*Ready) kind() string      { return "ready" }
func (*Error) kind() string      { return "error" }
func (*TargetMeta) kind() string { return "target_meta" }
func (*Ping) kind() string       { return "ping" }
func (*Route) kind() string      { return "route" }

func (*Heartbeat) check() error { return nil }
func (*Ready) check() error     { return nil }

func (m *Targets) check() error {
	if err := inRange("targets", len(m.Targets), 1, MaxPerLine); err != nil {
		return err
	}
	for i, t := range m.Targets {
		if t.Host == "" || len(t.Host) > maxHostLen || strings.ContainsFunc(t.Host, notInHost) {
			return fmt.Errorf("targets[%d]: invalid host %q", i, Text(t.Host))
		}
	}
	return nil
}

func notInHost(r rune) bool { return r == ' ' || r == unicode.ReplacementChar || !unicode.IsPrint(r) }

// The ranges are those of mping's own flags and hosts file.
func (m *Start) check() error {
	if m.Network != "ip" && m.Network != "ip4" && m.Network != "ip6" {
		return fmt.Errorf("invalid network %q", Text(m.Network))
	}
	if m.Route != RouteOff && m.Route != RoutePath && m.Route != RouteMTR {
		return fmt.Errorf("invalid route %q", Text(m.Route))
	}
	if m.Interface != "" {
		if err := CheckInterface(m.Interface); err != nil {
			return err
		}
	}
	if m.Source != "" {
		if err := checkIP("source", m.Source); err != nil {
			return err
		}
	}
	return errors.Join(
		inRange("interval_ms", m.IntervalMS, 100, 60000),
		inRange("timeout_ms", m.TimeoutMS, 10, 30000),
		inRange("size", m.Size, 1, 9872),
	)
}

// CheckInterface rejects what cannot name a network interface. Whether it
// exists is for the probe's host to say.
func CheckInterface(name string) error {
	if name == "" || len(name) > maxInterfaceLen || strings.ContainsFunc(name, notInHost) {
		return fmt.Errorf("invalid interface name %q", Text(name))
	}
	return nil
}

func (m *Hello) check() error {
	if err := errors.Join(checkAt(m.At), inRange("features", len(m.Features), 0, MaxPerLine)); err != nil {
		return err
	}
	texts := []*string{&m.Version}
	for i := range m.Features {
		texts = append(texts, &m.Features[i])
	}
	return cleanTexts(texts...)
}

var errorCode = regexp.MustCompile(`^[a-z_]{1,32}$`)

func (m *Error) check() error {
	if !errorCode.MatchString(m.Code) {
		return fmt.Errorf("invalid code %q", Text(m.Code))
	}
	return cleanTexts(&m.Message)
}

func (m *TargetMeta) check() error {
	if err := checkIP("ip", m.IP); err != nil {
		return err
	}
	if m.SourceIP != "" {
		if err := checkIP("source_ip", m.SourceIP); err != nil {
			return err
		}
	}
	return errors.Join(checkAt(m.At), inRange("mtu", m.MTU, 0, maxMTU),
		cleanTexts(&m.ASN, &m.Country, &m.Org, &m.PTR))
}

func (m *Ping) check() error {
	if err := inRange("events", len(m.Events), 1, MaxPerLine); err != nil {
		return err
	}
	for i := range m.Events {
		if err := m.Events[i].check(); err != nil {
			return fmt.Errorf("events[%d]: %w", i, err)
		}
	}
	return nil
}

func (e *Event) check() error {
	if err := errors.Join(checkAt(e.At), cleanTexts(&e.Reason)); err != nil {
		return err
	}
	wantReply, wantReason := false, false
	switch e.Kind {
	case KindReply:
		wantReply = true
	case KindLost, KindUnsent:
		wantReason = true
	case KindSent, KindCancelled, KindDuplicate, KindLate:
	default:
		return fmt.Errorf("unknown kind %q", Text(e.Kind))
	}
	if wantReason != (e.Reason != "") {
		return fmt.Errorf("%s: unexpected reason %q", e.Kind, e.Reason)
	}
	if !wantReply {
		if e.RTT != 0 || e.TTL != 0 {
			return fmt.Errorf("%s: unexpected RTT or TTL", e.Kind)
		}
		return nil
	}
	if e.RTT <= 0 || e.RTT > maxRTT {
		return fmt.Errorf("RTT %d out of range", e.RTT)
	}
	return inRange("ttl", e.TTL, 0, 255)
}

func (m *Route) check() error {
	if err := errors.Join(
		checkAt(m.At),
		inRange("hops", len(m.Hops), 0, maxRouteHops),
		inRange("flaps", m.Flaps, 0, maxCount),
	); err != nil {
		return err
	}
	if m.Flaps == 0 {
		if m.FlapAt != 0 || m.FlapDesc != "" {
			return errors.New("flap_at or flap_desc without flaps")
		}
	} else if err := checkAt(m.FlapAt); err != nil {
		return err
	}
	if err := cleanTexts(&m.FlapDesc, &m.Error); err != nil {
		return err
	}
	for i := range m.Hops {
		if err := m.Hops[i].check(); err != nil {
			return fmt.Errorf("hops[%d]: %w", i, err)
		}
	}
	return nil
}

func (h *Hop) check() error {
	if h.IP != "" {
		if err := checkIP("ip", h.IP); err != nil {
			return err
		}
	}
	if err := inRange("sent", h.Sent, 0, maxCount); err != nil {
		return err
	}
	return errors.Join(
		inRange("recv", h.Recv, 0, h.Sent),
		checkHopDuration("last", h.Last),
		checkHopDuration("avg", h.Avg),
		checkHopDuration("min", h.Min),
		checkHopDuration("max", h.Max),
		checkHopDuration("jitter", h.Jitter),
		cleanTexts(&h.ASN, &h.Country, &h.Org, &h.PTR),
	)
}

func checkHopDuration(name string, d time.Duration) error {
	if d < 0 || d > maxRTT {
		return fmt.Errorf("%s: duration %d out of range", name, d)
	}
	return nil
}

func inRange(name string, v, low, high int) error {
	if v < low || v > high {
		return fmt.Errorf("%s: must be %d–%d, got %d", name, low, high, v)
	}
	return nil
}

func checkAt(at time.Duration) error {
	if at < 0 {
		return fmt.Errorf("negative time %d", at)
	}
	return nil
}

// checkIP accepts an address with or without a zone. netip takes any text as
// the zone, so that part is checked here.
func checkIP(name, s string) error {
	ip, err := netip.ParseAddr(s)
	if err != nil || len(ip.Zone()) > 32 || strings.ContainsFunc(ip.Zone(), notInZone) {
		return fmt.Errorf("%s: invalid address %q", name, Text(s))
	}
	return nil
}

func notInZone(r rune) bool {
	return (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && !strings.ContainsRune("._-", r)
}

// cleanTexts strips each text of what must not reach a terminal.
func cleanTexts(texts ...*string) error {
	for _, s := range texts {
		if len(*s) > maxTextLen {
			return fmt.Errorf("text longer than %d bytes", maxTextLen)
		}
		*s = printable(*s)
	}
	return nil
}
