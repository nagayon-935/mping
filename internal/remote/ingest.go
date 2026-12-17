package remote

import (
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/nagayon-935/mping/internal/stats"
)

// maxInFlight bounds the probes of one target without an outcome. The
// longest timeout over the shortest interval gives 300.
const maxInFlight = 1 << 10

type ingestState int

const (
	awaitingHello ingestState = iota
	awaitingReady
	measuring
	disconnected
)

// Ingest applies the reports of one connection to the statistics of the
// targets it measures. A new connection needs a new Ingest, which is what
// keeps results of the old one out. It is safe for concurrent use.
type Ingest struct {
	// OnFlap, if set, hears of every new route change of a target. The
	// description is the remote host's text. It must be set before the first
	// Apply, and must neither block nor call back into the Ingest.
	OnFlap func(host, desc string)

	clock func() time.Time

	mu    sync.Mutex
	state ingestState
	epoch uint64
	rows  map[uint32]*row
	// base is the local time of the probe's helloAt. It is fixed for the
	// connection: taken anew from each message, it would pull results held
	// back by a stall together onto the time they arrived.
	base    time.Time
	helloAt time.Duration
	// lastSeen is the latest observation applied.
	lastSeen time.Time
}

type row struct {
	stats *stats.TargetStats
	// probe is the current window's. A reset of the target invalidates it,
	// so no result can slip from one window into the next.
	probe    stats.Probe
	inFlight int
}

// NewIngest prepares to receive results for targets, keyed by the ID they
// were sent with, from a probe started with epoch.
func NewIngest(targets map[uint32]*stats.TargetStats, epoch uint64) *Ingest {
	rows := make(map[uint32]*row, len(targets))
	for id, t := range targets {
		rows[id] = &row{stats: t, probe: t.NewProbe()}
	}
	return &Ingest{clock: time.Now, epoch: epoch, rows: rows}
}

// Apply records one report. An error means that the connection must be
// closed: the probe reported one (an *Error) or broke the protocol.
func (in *Ingest) Apply(m Message) error {
	in.mu.Lock()
	defer in.mu.Unlock()
	if in.state == disconnected {
		return errors.New("already disconnected")
	}
	switch m := m.(type) {
	case *Error:
		return m
	case *Hello:
		if in.state != awaitingHello {
			return errors.New("unexpected hello")
		}
		if m.Protocol != ProtocolVersion {
			return fmt.Errorf("incompatible mping %s on the remote host: it speaks protocol %d, this one %d", m.Version, m.Protocol, ProtocolVersion)
		}
		in.base, in.helloAt = in.clock(), m.At
		in.state = awaitingReady
		return nil
	case *Ready:
		if in.state != awaitingReady {
			return errors.New("unexpected ready")
		}
		in.state = measuring
		return nil
	case *TargetMeta:
		return in.applyMeta(m)
	case *Ping:
		if in.state != measuring {
			return errors.New("results before ready")
		}
		for _, e := range m.Events {
			if err := in.applyEvent(e); err != nil {
				return fmt.Errorf("ping: %w", err)
			}
		}
		return nil
	case *Route:
		return in.applyRoute(m)
	default:
		return fmt.Errorf("unexpected %s", m.kind())
	}
}

func (in *Ingest) applyMeta(m *TargetMeta) error {
	if in.state != measuring {
		return errors.New("target metadata before ready")
	}
	r, err := in.row(m.ID)
	if err != nil {
		return err
	}
	at, err := in.localTime(m.At)
	if err != nil {
		return err
	}
	r.stats.SetMetadataAt(stats.TargetMetadata{
		IP: m.IP, ASN: m.ASN, Country: m.Country, Org: m.Org, PTR: m.PTR,
		SourceIP: m.SourceIP, IfaceMTU: m.MTU,
	}, at)
	return nil
}

func (in *Ingest) applyRoute(m *Route) error {
	if in.state != measuring {
		return errors.New("route before ready")
	}
	r, err := in.resultRow(m.ID, m.Epoch)
	if r == nil {
		return err
	}
	var flapAt time.Time
	if m.Flaps > 0 {
		if flapAt, err = in.localTime(m.FlapAt); err != nil {
			return err
		}
	}
	if _, err := in.observed(m.At); err != nil {
		return err
	}
	route := r.stats.MTR()
	known, _, _ := route.FlapInfo()
	route.Replace(m.View(flapAt))
	if m.Flaps > known && in.OnFlap != nil {
		in.OnFlap(r.stats.DisplayName(), m.FlapDesc)
	}
	return nil
}

func (in *Ingest) applyEvent(e Event) error {
	r, err := in.resultRow(e.ID, e.Epoch)
	if r == nil {
		return err
	}
	at, err := in.observed(e.At)
	if err != nil {
		return err
	}
	switch e.Kind {
	case KindSent:
		r.inFlight++
	case KindReply, KindLost, KindCancelled:
		r.inFlight--
	}
	if r.inFlight < 0 || r.inFlight > maxInFlight {
		return fmt.Errorf("target %d: %s leaves %d probes in flight", e.ID, e.Kind, r.inFlight)
	}
	probe := r.probe.At(at)
	switch e.Kind {
	case KindSent:
		probe.IncSent()
	case KindReply:
		probe.OnSuccess(e.RTT, e.TTL)
	case KindLost:
		probe.OnFailure(e.Reason)
	case KindUnsent:
		probe.OnUnsent(e.Reason)
	case KindCancelled:
		probe.OnCancelled()
	case KindDuplicate:
		probe.OnDuplicate()
	case KindLate:
		probe.OnLateReply()
	}
	return nil
}

func (in *Ingest) row(id uint32) (*row, error) {
	r, ok := in.rows[id]
	if !ok {
		return nil, fmt.Errorf("unknown target %d", id)
	}
	return r, nil
}

// resultRow is the row a result of epoch belongs to. It is nil without an
// error for a result sent before the probe heard of a reset, which is dropped.
func (in *Ingest) resultRow(id uint32, epoch uint64) (*row, error) {
	r, err := in.row(id)
	if err != nil {
		return nil, err
	}
	if epoch > in.epoch {
		return nil, fmt.Errorf("epoch %d is ahead of %d", epoch, in.epoch)
	}
	if epoch < in.epoch {
		return nil, nil
	}
	return r, nil
}

// observed is localTime for an observation, which LastSeen then covers.
func (in *Ingest) observed(at time.Duration) (time.Time, error) {
	local, err := in.localTime(at)
	if err == nil && local.After(in.lastSeen) {
		in.lastSeen = local
	}
	return local, err
}

// localTime converts a time of the probe to the local clock. Hello's own
// travel time makes the result slightly late, so it is kept from passing now.
func (in *Ingest) localTime(at time.Duration) (time.Time, error) {
	if at < in.helloAt {
		return time.Time{}, errors.New("observed before the probe said hello")
	}
	now := in.clock()
	if elapsed := at - in.helloAt; elapsed < now.Sub(in.base) {
		return in.base.Add(elapsed), nil
	}
	return now, nil
}

// LastSeen is when the probe made its latest observation, zero before any.
func (in *Ingest) LastSeen() time.Time {
	in.mu.Lock()
	defer in.mu.Unlock()
	return in.lastSeen
}

// Reset starts a new statistics window for every target and returns its
// epoch, which the probe must be told. Results of earlier epochs still on
// their way are dropped.
func (in *Ingest) Reset() uint64 {
	in.mu.Lock()
	defer in.mu.Unlock()
	in.epoch++
	for _, r := range in.rows {
		r.stats.Reset()
		r.probe = r.stats.NewProbe()
		r.inFlight = 0
	}
	return in.epoch
}

// Disconnect ends the connection: the probes still in flight are recorded as
// interrupted, not as lost, and no further report is accepted.
func (in *Ingest) Disconnect() {
	in.mu.Lock()
	defer in.mu.Unlock()
	in.state = disconnected
	for _, r := range in.rows {
		for ; r.inFlight > 0; r.inFlight-- {
			r.probe.OnInterrupted()
		}
	}
}
