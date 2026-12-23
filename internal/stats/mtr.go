package stats

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
)

// hopStats accumulates per-hop probe statistics for one TTL position.
type hopStats struct {
	TTL     int    // hop number (1-based)
	IP      string // live display IP (updated by both discovery and probe replies)
	routeIP string // IP from last explicit discovery (SetIP only); used for flap detection
	ASN     string // cached ASN annotation
	Country string // two-letter country code (from Cymru)
	Org     string // organization name (from Cymru)
	PTR     string // reverse DNS name of IP, "" when unknown
	Sent    int
	Recv    int
	LastRTT time.Duration
	MinRTT  time.Duration
	MaxRTT  time.Duration
	SumRTT  time.Duration
	jitter  int64 // ns, RFC 1889 smoothing
}

// annotate overwrites IP/ASN/Country/Org/PTR with each non-empty argument;
// empty arguments leave the existing value untouched. A new responder IP clears
// all previous annotations (ASN, Country, Org, PTR). Caller must hold the
// owning MTRStats.mu.
func (h *hopStats) annotate(ip string, a HopAnnotation) bool {
	before := *h
	if ip != "" {
		if ip != h.IP {
			// A different responder: the previous router's annotations no
			// longer apply until a lookup for ip fills them in.
			h.ASN, h.Country, h.Org, h.PTR = "", "", "", ""
		}
		h.IP = ip
	}
	if a.ASN != "" {
		h.ASN = a.ASN
	}
	if a.Country != "" {
		h.Country = a.Country
	}
	if a.Org != "" {
		h.Org = a.Org
	}
	if a.PTR != "" {
		h.PTR = a.PTR
	}
	return *h != before
}

// HopAnnotation is the lookup-derived description of a hop's responder.
type HopAnnotation struct {
	ASN, Country, Org, PTR string
}

// HopView is the read-only per-hop snapshot for UI/export.
type HopView struct {
	TTL     int
	IP      string // "" when no responder has ever answered (rendered as "*")
	ASN     string
	Country string
	Org     string
	PTR     string
	Sent    int
	Recv    int
	LossPct float64
	LastRTT time.Duration
	AvgRTT  time.Duration
	MinRTT  time.Duration
	MaxRTT  time.Duration
	Jitter  time.Duration
}

// RouteView is a consistent snapshot of a target's route, flap state and error.
type RouteView struct {
	Hops         []HopView
	FlapCount    int
	LastFlapAt   time.Time
	LastFlapDesc string
	Error        string
}

// Equal reports whether v and other carry the same route snapshot.
func (v RouteView) Equal(other RouteView) bool {
	return v.FlapCount == other.FlapCount &&
		v.LastFlapAt.Equal(other.LastFlapAt) &&
		v.LastFlapDesc == other.LastFlapDesc &&
		v.Error == other.Error &&
		slices.Equal(v.Hops, other.Hops)
}

// MTRStats holds the full hop path and per-hop stats for one target.
// Self-locking so the MTR engine never contends on TargetStats.mu.
type MTRStats struct {
	mu           sync.RWMutex
	hops         []*hopStats
	remote       []HopView // display-only snapshot stored by Replace
	flapCount    int
	lastFlapAt   time.Time
	lastFlapDesc string
	lastErr      string // why the route could not be discovered, "" once it was
}

// NewMTRStats returns an empty MTRStats.
func NewMTRStats() *MTRStats {
	return &MTRStats{}
}

// EnsureLen grows the hop slice to n entries if it is currently shorter.
// Existing hop data is preserved; this is a no-op when len >= n.
func (m *MTRStats) EnsureLen(n int) {
	m.mu.Lock()
	grew := len(m.hops) < n
	for len(m.hops) < n {
		ttl := len(m.hops) + 1
		m.hops = append(m.hops, &hopStats{TTL: ttl})
	}
	m.mu.Unlock()
	if grew {
		bumpGeneration()
	}
}

// TruncateLen shrinks the hop slice to n entries if it is currently longer,
// discarding stale trailing hops. Used after a rediscovery finds a shorter
// path so the UI stops rendering frozen data for hops that no longer exist.
// This is a no-op when len <= n.
func (m *MTRStats) TruncateLen(n int) {
	m.mu.Lock()
	if n < 0 {
		n = 0
	}
	shrunk := len(m.hops) > n
	if shrunk {
		m.hops = m.hops[:n]
	}
	m.mu.Unlock()
	if shrunk {
		bumpGeneration()
	}
}

// RecordReply records a successful probe response for the hop at ttl
// (1-based), applying a's annotations (PTR included) in the same update so a
// hop that switches responder gets the new router's annotations at once.
func (m *MTRStats) RecordReply(ttl int, ip string, a HopAnnotation, rtt time.Duration) {
	defer bumpGeneration()
	m.mu.Lock()
	defer m.mu.Unlock()
	h := m.hopAt(ttl)
	if h == nil {
		return
	}
	h.Sent++
	h.Recv++
	h.annotate(ip, a)
	// RFC 1889 jitter
	if h.Recv > 1 {
		h.jitter = updateJitter(h.jitter, rtt, h.LastRTT)
	}
	h.LastRTT = rtt
	h.SumRTT += rtt
	if h.MinRTT == 0 || rtt < h.MinRTT {
		h.MinRTT = rtt
	}
	if rtt > h.MaxRTT {
		h.MaxRTT = rtt
	}
}

// RecordLoss records a probe timeout (no response) for the hop at ttl.
// ttl is 1-based.
func (m *MTRStats) RecordLoss(ttl int) {
	defer bumpGeneration()
	m.mu.Lock()
	defer m.mu.Unlock()
	h := m.hopAt(ttl)
	if h == nil {
		return
	}
	h.Sent++
}

// SetIP updates the responder identity for the hop at ttl without a sample.
// Used during discovery when no RTT measurement was taken (see RecordReply).
// ttl is 1-based.
func (m *MTRStats) SetIP(ttl int, ip string, a HopAnnotation) {
	m.mu.Lock()
	h := m.hopAt(ttl)
	changed := false
	if h != nil {
		changed = h.annotate(ip, a)
		if ip != "" && h.routeIP != ip {
			h.routeIP = ip // track discovery-time IP separately for flap detection
			changed = true
		}
	}
	m.mu.Unlock()
	if changed {
		bumpGeneration()
	}
}

// AnnotateIP applies lookup results to every hop still answering from ip.
// Results for an IP no hop uses any more are dropped, so a late lookup can
// never label a different router. Empty values leave fields unchanged.
func (m *MTRStats) AnnotateIP(ip, asn, country, org, ptr string) {
	m.mu.Lock()
	changed := false
	for _, h := range m.hops {
		if h == nil || h.IP != ip {
			continue
		}
		if h.annotate(ip, HopAnnotation{ASN: asn, Country: country, Org: org, PTR: ptr}) {
			changed = true
		}
	}
	m.mu.Unlock()
	if changed {
		bumpGeneration()
	}
}

// SetError records why the route could not be discovered; "" clears it.
func (m *MTRStats) SetError(msg string) {
	m.mu.Lock()
	changed := m.lastErr != msg
	m.lastErr = msg
	m.mu.Unlock()
	if changed {
		bumpGeneration()
	}
}

// Error returns the last route discovery error, or "".
func (m *MTRStats) Error() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.lastErr
}

// View returns an ordered read-only snapshot of all hops.
func (m *MTRStats) View() []HopView {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.viewLocked()
}

// Snapshot returns the hops, flap state and discovery error under one lock.
func (m *MTRStats) Snapshot() RouteView {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.snapshotLocked()
}

// Replace stores a snapshot produced elsewhere (a remote probe) for display.
// Generation is only bumped when the snapshot differs from what is already stored.
func (m *MTRStats) Replace(v RouteView) {
	m.mu.Lock()
	if v.Equal(m.snapshotLocked()) {
		m.mu.Unlock()
		return
	}
	m.hops = nil
	m.remote = slices.Clone(v.Hops)
	m.flapCount = v.FlapCount
	m.lastFlapAt = v.LastFlapAt
	m.lastFlapDesc = v.LastFlapDesc
	m.lastErr = v.Error
	m.mu.Unlock()
	bumpGeneration()
}

func (m *MTRStats) snapshotLocked() RouteView {
	return RouteView{
		Hops:         m.viewLocked(),
		FlapCount:    m.flapCount,
		LastFlapAt:   m.lastFlapAt,
		LastFlapDesc: m.lastFlapDesc,
		Error:        m.lastErr,
	}
}

func (m *MTRStats) viewLocked() []HopView {
	if len(m.remote) > 0 {
		return slices.Clone(m.remote)
	}
	views := make([]HopView, len(m.hops))
	for i, h := range m.hops {
		var avg time.Duration
		if h.Recv > 0 {
			avg = h.SumRTT / time.Duration(h.Recv)
		}
		views[i] = HopView{
			TTL:     h.TTL,
			IP:      h.IP,
			ASN:     h.ASN,
			Country: h.Country,
			Org:     h.Org,
			PTR:     h.PTR,
			Sent:    h.Sent,
			Recv:    h.Recv,
			LossPct: LossRatio(h.Recv, h.Sent-h.Recv),
			LastRTT: h.LastRTT,
			AvgRTT:  avg,
			MinRTT:  h.MinRTT,
			MaxRTT:  h.MaxRTT,
			Jitter:  time.Duration(h.jitter),
		}
	}
	return views
}

// RouteSnapshot returns the ordered discovery-time hop IPs for later comparison.
// Uses routeIP (set only by SetIP/discovery) rather than the live IP field
// (which can be updated by probe replies), so probe-reply IP updates do not
// mask route changes between successive discoveries.
func (m *MTRStats) RouteSnapshot() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.routeIPsLocked()
}

// routeIPsLocked returns the ordered discovery-time hop IPs (routeIP, not the
// live IP field). Caller must hold m.mu (read or write).
func (m *MTRStats) routeIPsLocked() []string {
	ips := make([]string, len(m.hops))
	for i, h := range m.hops {
		ips[i] = h.routeIP
	}
	return ips
}

// CheckFlap compares the current route against prevIPs (from a prior RouteSnapshot).
// If they differ, a flap is recorded and (true, description) is returned. A hop
// known on only one side is no difference: routers often rate-limit their
// replies, so one that starts answering was not necessarily added to the path.
func (m *MTRStats) CheckFlap(prevIPs []string, now time.Time) (bool, string) {
	m.mu.Lock()
	defer m.mu.Unlock()

	cur := m.routeIPsLocked() // compare discovery IPs, not live probe IPs

	if slices.EqualFunc(prevIPs, cur, func(a, b string) bool { return a == b || a == "" || b == "" }) {
		return false, ""
	}

	desc := buildFlapDesc(prevIPs, cur)
	bumpGeneration()
	m.flapCount++
	m.lastFlapAt = now
	m.lastFlapDesc = desc
	return true, desc
}

// FlapInfo returns the cumulative flap count, timestamp and description of the last flap.
func (m *MTRStats) FlapInfo() (count int, at time.Time, desc string) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.flapCount, m.lastFlapAt, m.lastFlapDesc
}

func buildFlapDesc(prev, cur []string) string {
	if len(prev) != len(cur) {
		return fmt.Sprintf("path length: %d → %d hops", len(prev), len(cur))
	}
	var changed []string
	for i := range prev {
		if prev[i] != cur[i] {
			old := prev[i]
			if old == "" {
				old = "*"
			}
			nw := cur[i]
			if nw == "" {
				nw = "*"
			}
			changed = append(changed, fmt.Sprintf("hop %d: %s → %s", i+1, old, nw))
		}
	}
	return strings.Join(changed, "; ")
}

// Reset clears all hop data, the flap history and the last error. The flap
// fields go with the hops: they describe route changes observed over a
// monitoring window that a reset discards, so leaving them behind would
// report a flap against a window the user just threw away.
func (m *MTRStats) Reset() {
	defer bumpGeneration()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.hops = nil
	m.remote = nil
	m.flapCount = 0
	m.lastFlapAt = time.Time{}
	m.lastFlapDesc = ""
	m.lastErr = ""
}

// ResetCounters clears per-hop probe counters, the flap history and the last
// error but keeps the discovered route: hop count, responder addresses and
// annotations.
func (m *MTRStats) ResetCounters() {
	defer bumpGeneration()
	m.mu.Lock()
	defer m.mu.Unlock()
	for i, h := range m.hops {
		m.hops[i] = &hopStats{
			TTL: h.TTL, IP: h.IP, routeIP: h.routeIP,
			ASN: h.ASN, Country: h.Country, Org: h.Org, PTR: h.PTR,
		}
	}
	for i, h := range m.remote {
		m.remote[i] = HopView{
			TTL: h.TTL, IP: h.IP,
			ASN: h.ASN, Country: h.Country, Org: h.Org, PTR: h.PTR,
		}
	}
	m.flapCount = 0
	m.lastFlapAt = time.Time{}
	m.lastFlapDesc = ""
	m.lastErr = ""
}

// hopAt returns the hopStats for ttl (1-based), or nil if out of range.
// Caller must hold m.mu.
func (m *MTRStats) hopAt(ttl int) *hopStats {
	idx := ttl - 1
	if idx < 0 || idx >= len(m.hops) {
		return nil
	}
	return m.hops[idx]
}
