package stats

import (
	"sync"
	"sync/atomic"
	"time"
)

const (
	// HistoryCapacity is the depth of each target's RTT ring: about 5 minutes
	// of ping samples at the minimum ping interval (100ms).
	HistoryCapacity = 3000
	jitterDivisor   = 16 // RFC 1889 §A.8 smoothing factor: J = J + (|D| - J) / 16
)

// targetIDs allocates TargetStats.ID() values.
var targetIDs atomic.Uint64

// PathMTUInfo keeps the kernel estimate's confidence and destination together.
// MTU counts the entire IP packet; Payload counts ICMP data bytes only.
type PathMTUInfo struct {
	IP           string
	MTU          int
	Payload      int
	Source       string
	Status       string
	BottleneckIP string
}

// TargetStats holds the statistics for a single ping target.
//
// Every field is unexported and guarded by mu: writers go through the
// Set*/On*/Inc* methods, and readers take a consistent copy through GetView
// (or one of the narrower accessors below), so no caller can read or write a
// counter without holding the lock. id and host never change after
// NewTargetStats and are exposed through ID() and Host().
type TargetStats struct {
	id              uint64 // never reused within this process
	host            string // as configured; the display label is displayNameLocked
	startedAt       time.Time
	windowStartedAt time.Time
	ipHistory       []IPChange
	ipChanges       int
	cancelled       int
	interrupted     int // the part of cancelled lost with a remote probe connection

	ip          string
	asn         string
	country     string
	org         string
	ptr         string // reverse DNS (PTR) hostname for IP, when --ptr is enabled
	dnsServer   string
	ifaceMTU    int
	pathMTU     PathMTUInfo
	portResults []*PortCheckResult
	mtrStats    *MTRStats
	sent        int
	recv        int
	loss        int
	// duplicates counts replies that repeat a seq already resolved (either
	// by a successful reply or an ICMP error) -- a network-level dup
	// (routing loop, L2 duplication, NAT/load-balancer anomaly), not a
	// second successful probe. Never folded into recv: doing so would
	// understate the real loss rate, exactly the reason Apple's ping.c
	// decrements nreceived when it detects a dup.
	duplicates int
	// lateReplies counts replies that arrive for a seq whose `unacked`
	// entry was already swept as a timeout (and so already counted in
	// loss). Tracked separately so a target that's simply slow can be told
	// apart from one that's truly dropping packets -- mirrors ping.c's
	// -W/nrcvtimeout. The loss already recorded for that probe is left
	// standing; a late reply never decrements it.
	lateReplies       int
	lastRTT           time.Duration
	lastTTL           int
	lastLossTime      time.Time
	lastError         string
	lastFailureReason string

	// RTT statistics and history (ring buffer for Sparkline).
	rtt rttAccumulator

	// Jitter (RFC 1889)
	jitter           int64 // Stored as nanoseconds for smooth calculation
	events           []Event
	eventsDropped    int
	probeEpoch       uint64 // Reset invalidates every probe from the previous window.
	displayName      string
	probe            string // see SetProbe
	sourceIP         string // see SetSourceIP
	resolveAddress   string
	health           targetHealth
	historyTimes     []int64
	measurementState string
	eventSink        func(Event)
	probeObserver    func(ProbeEvent)

	mu sync.RWMutex
}

// NewTargetStats creates a running target with a unique identity and empty statistics.
func NewTargetStats(host string) *TargetStats {
	now := time.Now()
	return &TargetStats{
		host:             host,
		id:               targetIDs.Add(1),
		startedAt:        now,
		windowStartedAt:  now,
		measurementState: "running",
	}
}

// ID returns the target's immutable identity.
func (t *TargetStats) ID() uint64 { return t.id }

// Host returns the host exactly as configured (hostname or literal IP). It
// never changes; the label shown to the user is DisplayName.
func (t *TargetStats) Host() string { return t.host }

// MTR returns the MTRStats for this target, creating it lazily on first call.
func (t *TargetStats) MTR() *MTRStats {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.mtrStats == nil {
		t.mtrStats = NewMTRStats()
	}
	return t.mtrStats
}

// SetIP records the resolved IP, tracking changes and clearing estimates for another IP.
func (t *TargetStats) SetIP(ip string) { t.SetIPAt(ip, time.Now()) }

// SetIPAt is SetIP for an address that was resolved at the given time.
func (t *TargetStats) SetIPAt(ip string, at time.Time) {
	t.mu.Lock()
	changed := t.setIPLocked(ip, at)
	t.mu.Unlock()
	if changed {
		bumpGeneration()
	}
}

func (t *TargetStats) setIPLocked(ip string, at time.Time) bool {
	changed := false
	if t.pathMTU.IP != "" && t.pathMTU.IP != ip {
		t.pathMTU = PathMTUInfo{}
		changed = true
	}
	if t.ip != ip {
		changed = true
		t.recordEventLocked(at, "dns", "IP: "+t.ip+" → "+ip)
		if t.ip != "" {
			t.ipChanges++
			t.asn, t.country, t.org, t.ptr = "", "", "", ""
		}
		t.ipHistory = append(t.ipHistory, IPChange{At: at, IP: ip})
		if len(t.ipHistory) > 64 {
			t.ipHistory = append([]IPChange(nil), t.ipHistory[len(t.ipHistory)-64:]...)
		}
		t.ip = ip
	}
	return changed
}

// TargetMetadata describes the current destination and the path used to reach it.
type TargetMetadata struct {
	IP, ASN, Country, Org, PTR string
	SourceIP                   string
	IfaceMTU                   int
}

func (t *TargetStats) metadataLocked() TargetMetadata {
	return TargetMetadata{
		IP: t.ip, ASN: t.asn, Country: t.country, Org: t.org, PTR: t.ptr,
		SourceIP: t.sourceIP, IfaceMTU: t.ifaceMTU,
	}
}

// Metadata returns the address information and time of the last IP change
// without copying the route, ping samples or IP history.
func (t *TargetStats) Metadata() (TargetMetadata, time.Time) {
	t.mu.RLock()
	defer t.mu.RUnlock()
	var at time.Time
	if n := len(t.ipHistory); n > 0 {
		at = t.ipHistory[n-1].At
	}
	return t.metadataLocked(), at
}

// SetMetadataAt applies a whole remote report under one lock so readers
// never see a new destination paired with the previous source or MTU.
func (t *TargetStats) SetMetadataAt(m TargetMetadata, at time.Time) {
	t.mu.Lock()
	changed := t.setIPLocked(m.IP, at)
	if t.metadataLocked() != m {
		t.asn, t.country, t.org, t.ptr = m.ASN, m.Country, m.Org, m.PTR
		t.sourceIP, t.ifaceMTU = m.SourceIP, m.IfaceMTU
		changed = true
	}
	t.mu.Unlock()
	if changed {
		bumpGeneration()
	}
}

// SetASNInfo records the resolved ASN number, country and organization.
func (t *TargetStats) SetASNInfo(number, country, org string) {
	t.mu.Lock()
	changed := t.asn != number || t.country != country || t.org != org
	t.asn = number
	t.country = country
	t.org = org
	t.mu.Unlock()
	if changed {
		bumpGeneration()
	}
}

// SetASNInfoForIP is SetASNInfo for a lookup of ip. It is dropped, and
// reports false, when t has moved to another address since.
func (t *TargetStats) SetASNInfoForIP(ip, number, country, org string) bool {
	t.mu.Lock()
	if t.ip != "" && t.ip != ip {
		t.mu.Unlock()
		return false
	}
	changed := t.asn != number || t.country != country || t.org != org
	t.asn, t.country, t.org = number, country, org
	t.mu.Unlock()
	if changed {
		bumpGeneration()
	}
	return true
}

// SetPTRForIP is SetPTR for a lookup of ip. It is dropped, and reports
// false, when t has moved to another address since.
func (t *TargetStats) SetPTRForIP(ip, name string) bool {
	t.mu.Lock()
	if t.ip != "" && t.ip != ip {
		t.mu.Unlock()
		return false
	}
	changed := t.ptr != name
	t.ptr = name
	t.mu.Unlock()
	if changed {
		bumpGeneration()
	}
	return true
}

// SetPTR records the resolved PTR (reverse DNS) hostname for t's IP.
func (t *TargetStats) SetPTR(name string) {
	t.mu.Lock()
	changed := t.ptr != name
	t.ptr = name
	t.mu.Unlock()
	if changed {
		bumpGeneration()
	}
}

// SetDNSServer records the DNS server used to resolve the target.
func (t *TargetStats) SetDNSServer(dnsServer string) {
	t.mu.Lock()
	changed := t.dnsServer != dnsServer
	t.dnsServer = dnsServer
	t.mu.Unlock()
	if changed {
		bumpGeneration()
	}
}

// SetIfaceMTU records the outgoing interface MTU in bytes.
func (t *TargetStats) SetIfaceMTU(mtu int) {
	t.mu.Lock()
	changed := t.ifaceMTU != mtu
	t.ifaceMTU = mtu
	t.mu.Unlock()
	if changed {
		bumpGeneration()
	}
}

// SetPathMTU replaces the path MTU estimate and its associated metadata.
func (t *TargetStats) SetPathMTU(info PathMTUInfo) {
	t.mu.Lock()
	changed := t.pathMTU != info
	t.pathMTU = info
	t.mu.Unlock()
	if changed {
		bumpGeneration()
	}
}

// SetPathMTUForIP stores info only when ip is still the target's current IP
// (or the target has none yet; SetIP then discards a mismatching estimate).
// A probe that finishes after DNS moved the target must not resurrect the
// previous address's estimate that SetIP just cleared. It reports whether
// info was applied.
func (t *TargetStats) SetPathMTUForIP(ip string, info PathMTUInfo) bool {
	t.mu.Lock()
	if t.ip != "" && t.ip != ip {
		t.mu.Unlock()
		return false
	}
	changed := t.pathMTU != info
	t.pathMTU = info
	t.mu.Unlock()
	if changed {
		bumpGeneration()
	}
	return true
}

// SetPortResults replaces the port check results slice atomically.
func (t *TargetStats) SetPortResults(results []*PortCheckResult) {
	defer bumpGeneration()
	t.mu.Lock()
	defer t.mu.Unlock()
	t.portResults = results
}

// IncSent records a transmitted ping probe.
func (t *TargetStats) IncSent() {
	defer bumpGeneration()
	t.mu.Lock()
	defer t.mu.Unlock()
	t.sent++
}

// OnSuccess records a ping reply and updates RTT, TTL, jitter and health.
func (t *TargetStats) OnSuccess(rtt time.Duration, ttl int) {
	defer bumpGeneration()
	t.mu.Lock()
	defer t.mu.Unlock()
	t.onSuccessLocked(time.Now(), rtt, ttl)
}

func (t *TargetStats) onSuccessLocked(now time.Time, rtt time.Duration, ttl int) {
	if t.lastError != "" {
		t.recordEventLocked(now, "recovery", "Ping replies resumed")
	}
	// RFC 1889 Jitter Calculation: J = J + (|D| - J) / 16
	if t.recv > 0 {
		t.jitter = updateJitter(t.jitter, rtt, t.lastRTT)
	}

	t.recv++
	t.lastRTT = rtt
	t.lastTTL = ttl
	t.rtt.record(rtt)
	t.appendHistoryLocked(rtt, now)
	t.recordOutcomeLocked(now, true)

	t.lastError = ""
	t.lastFailureReason = ""
}

// OnDuplicate records a reply that repeats a seq already resolved. See the
// duplicates field's doc for why this must never be folded into recv.
func (t *TargetStats) OnDuplicate() {
	defer bumpGeneration()
	t.mu.Lock()
	defer t.mu.Unlock()
	t.duplicates++
}

// OnLateReply records a reply that arrived after its probe's `unacked`
// entry was already swept as a timeout. See the lateReplies field's doc for
// why the loss already recorded for that probe is left untouched here.
func (t *TargetStats) OnLateReply() {
	defer bumpGeneration()
	t.mu.Lock()
	defer t.mu.Unlock()
	t.lateReplies++
}

// PingTimeoutReason identifies a probe that expired without a reply.
const PingTimeoutReason = "Timeout"

// OnFailure records a lost ping probe, its reason and the loss time.
func (t *TargetStats) OnFailure(reason string) {
	defer bumpGeneration()
	t.mu.Lock()
	defer t.mu.Unlock()
	t.onFailureLocked(time.Now(), reason)
}

func (t *TargetStats) onFailureLocked(now time.Time, reason string) {
	t.loss++
	t.lastLossTime = now
	t.lastFailureReason = reason
	// Keep a more specific failure, including a DNS error, until a reply
	// succeeds or another specific failure replaces it.
	if reason != PingTimeoutReason || t.lastError == "" {
		t.lastError = reason
	}
	t.recordEventLocked(now, "ping", reason)
	t.appendHistoryLocked(0, now)
	t.recordOutcomeLocked(now, false)
}

// Reset starts a new statistics window, invalidating outstanding probes.
// Target identity, address metadata, port results and health policy are retained.
func (t *TargetStats) Reset() {
	t.reset(false)
}

// ResetKeepingRoute is Reset for a stopped session: ping and per-hop counters
// are cleared but the last discovered route (hop addresses and annotations)
// stays visible, since nothing is running to rediscover it.
func (t *TargetStats) ResetKeepingRoute() {
	t.reset(true)
}

func (t *TargetStats) reset(keepRoute bool) {
	defer bumpGeneration()
	t.mu.Lock()
	defer t.mu.Unlock()
	t.probeEpoch++
	// Each reset must identify a new window, even within the same clock tick.
	now := time.Now()
	if !now.After(t.windowStartedAt) || !now.Round(0).After(t.windowStartedAt.Round(0)) {
		now = t.windowStartedAt.Add(time.Nanosecond)
	}
	t.windowStartedAt = now
	t.recordEventLocked(now, "reset", "Statistics reset")
	t.sent = 0
	t.cancelled = 0
	t.interrupted = 0
	t.recv = 0
	t.loss = 0
	t.duplicates = 0
	t.lateReplies = 0
	t.lastRTT = 0
	t.lastTTL = 0
	t.lastLossTime = time.Time{}
	t.lastError = ""
	t.lastFailureReason = ""
	t.rtt = rttAccumulator{}
	t.historyTimes = nil
	policy, configured := t.health.policy, t.health.configured
	t.health = targetHealth{policy: policy, configured: configured}
	t.jitter = 0
	if t.mtrStats != nil {
		if keepRoute {
			t.mtrStats.ResetCounters()
		} else {
			t.mtrStats.Reset()
		}
	}
}

// displayNameLocked returns the label shown to the user: the display name
// when one was set, otherwise the configured host. The label may change
// while probes keep using their original transport address.
func (t *TargetStats) displayNameLocked() string {
	if t.displayName != "" {
		return t.displayName
	}
	return t.host
}

// SetDisplayName changes the displayed label without changing the configured host.
func (t *TargetStats) SetDisplayName(name string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if name == t.displayNameLocked() {
		return
	}
	t.displayName = name
	t.recordEventLocked(time.Now(), "renamed", "Display name changed to "+name)
	bumpGeneration()
}

// SetProbe names the remote probe that measures this target; "" means that
// mping measures it itself.
func (t *TargetStats) SetProbe(name string) {
	t.mu.Lock()
	changed := t.probe != name
	t.probe = name
	t.mu.Unlock()
	if changed {
		bumpGeneration()
	}
}

// SetSourceIP records the address a remote probe uses towards this target.
func (t *TargetStats) SetSourceIP(ip string) {
	t.mu.Lock()
	changed := t.sourceIP != ip
	t.sourceIP = ip
	t.mu.Unlock()
	if changed {
		bumpGeneration()
	}
}

// SetResolveAddress sets the address used for name resolution and auxiliary probes.
func (t *TargetStats) SetResolveAddress(address string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.resolveAddress = address
}

// ResolveAddress returns the resolution address, falling back to the configured host.
func (t *TargetStats) ResolveAddress() string {
	t.mu.RLock()
	defer t.mu.RUnlock()
	if t.resolveAddress != "" {
		return t.resolveAddress
	}
	return t.host
}

// DisplayName returns the target's display label (matching TargetView.Host)
// without copying RTT history or auxiliary monitor views.
func (t *TargetStats) DisplayName() string {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.displayNameLocked()
}

// CurrentIP returns the target's currently resolved IP address without
// copying RTT history or auxiliary monitor views.
func (t *TargetStats) CurrentIP() string {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.ip
}

// PortResults returns a copy of the live port check result slice.
func (t *TargetStats) PortResults() []*PortCheckResult {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return append([]*PortCheckResult(nil), t.portResults...)
}

// PortCount returns the number of port check results without copying them.
func (t *TargetStats) PortCount() int {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return len(t.portResults)
}

// EffectiveAddress returns the resolved IP when available, falling back to
// ResolveAddress() so auxiliary probes (traceroute, MTR) can start before or
// after the first DNS resolution completes without calling GetView().
func (t *TargetStats) EffectiveAddress() string {
	t.mu.RLock()
	defer t.mu.RUnlock()
	if t.ip != "" {
		return t.ip
	}
	if t.resolveAddress != "" {
		return t.resolveAddress
	}
	return t.host
}
