package stats

import (
	"time"
)

// TargetView represents a read-only snapshot of the stats for UI rendering.
type TargetView struct {
	Health Health
	// Thresholds are the ones this target is judged by (its health policy's),
	// and Levels classify the latest statistics against them, so every
	// presentation colours the same values the same way.
	Thresholds       Thresholds
	Levels           Levels
	MeasurementState string
	ID               uint64
	StartedAt        time.Time
	WindowStartedAt  time.Time
	IPHistory        []IPChange
	IPChanges        int
	Cancelled        int
	Interrupted      int // the part of Cancelled whose result was lost with a remote probe connection

	Host             string
	Probe            string // the remote probe measuring the target, "" for mping itself
	SourceIP         string // only known here for a remote probe
	IP               string
	ASN              string
	Country          string
	Org              string
	PTR              string // reverse DNS (PTR) hostname for IP, when --ptr is enabled
	DNSServer        string
	IfaceMTU         int
	PMTU             int
	PathMTU          int
	PMTUSource       string
	PMTUStatus       string
	PMTUBottleneckIP string
	PortResults      []PortCheckView
	MTRHops          []HopView
	MTRFlapCount     int
	MTRLastFlapAt    time.Time
	MTRLastFlapDesc  string
	MTRError         string // why the route could not be discovered, "" once it was
	Sent             int
	Recv             int
	Loss             int
	Duplicates       int
	LateReplies      int
	LastRTT          time.Duration
	MinRTT           time.Duration
	MaxRTT           time.Duration
	AvgRTT           time.Duration // Calculated
	StdDev           time.Duration // Population stddev, via Welford's online algorithm
	Jitter           time.Duration // From RFC 1889 state
	History          []time.Duration
	LastTTL          int
	LastLossTime     time.Time
	LastError        string // latest non-timeout reason, or Timeout if no specific reason was recorded in the streak

	LastFailureReason string // latest reason in the current failure streak
}

// viewLocked captures the target and its monitors with up to n RTT samples
// per series. The caller holds t.mu for reading.
func (t *TargetStats) viewLocked(n int) TargetView {
	view := t.pingViewLocked(n)
	view.IPHistory = append([]IPChange(nil), t.ipHistory...)
	view.PortResults = t.portViewsLocked(n)
	// MTRStats carries its own lock; snapshot it while the target reference
	// is protected by TargetStats.mu.
	if t.mtrStats != nil {
		route := t.mtrStats.Snapshot()
		view.MTRHops = route.Hops
		view.MTRFlapCount = route.FlapCount
		view.MTRLastFlapAt = route.LastFlapAt
		view.MTRLastFlapDesc = route.LastFlapDesc
		view.MTRError = route.Error
	}
	return view
}

// portViewsLocked snapshots every port result with up to n RTT samples. The
// caller holds t.mu for reading (TargetStats.mu is taken before each
// PortCheckResult.mu).
func (t *TargetStats) portViewsLocked(n int) []PortCheckView {
	views := make([]PortCheckView, len(t.portResults))
	for i, result := range t.portResults {
		views[i] = result.getViewWindow(n)
	}
	return views
}

func (t *TargetStats) pingViewLocked(n int) TargetView {
	var avg time.Duration
	if t.recv > 0 {
		avg = t.rtt.sum / time.Duration(t.recv)
	}

	th := t.healthPolicyLocked().Thresholds
	return TargetView{
		Health: t.healthViewLocked(), MeasurementState: t.measurementState,
		Thresholds: th, Levels: th.levels(t.recv, t.loss, t.lastRTT, time.Duration(t.jitter)),
		IPChanges:        t.ipChanges,
		ID:               t.id,
		StartedAt:        t.startedAt,
		WindowStartedAt:  t.windowStartedAt,
		Cancelled:        t.cancelled,
		Interrupted:      t.interrupted,
		Host:             t.displayNameLocked(),
		Probe:            t.probe,
		SourceIP:         t.sourceIP,
		IP:               t.ip,
		ASN:              t.asn,
		Country:          t.country,
		Org:              t.org,
		PTR:              t.ptr,
		DNSServer:        t.dnsServer,
		IfaceMTU:         t.ifaceMTU,
		PMTU:             t.pathMTU.Payload,
		PathMTU:          t.pathMTU.MTU,
		PMTUSource:       t.pathMTU.Source,
		PMTUStatus:       t.pathMTU.Status,
		PMTUBottleneckIP: t.pathMTU.BottleneckIP,
		Sent:             t.sent,
		Recv:             t.recv,
		Loss:             t.loss,
		Duplicates:       t.duplicates,
		LateReplies:      t.lateReplies,
		LastRTT:          t.lastRTT,
		MinRTT:           t.rtt.min,
		MaxRTT:           t.rtt.max,
		AvgRTT:           avg,
		StdDev:           t.rtt.stddev(),
		Jitter:           time.Duration(t.jitter),
		History:          t.rtt.historySnapshotWindow(n),
		LastTTL:          t.lastTTL,
		LastLossTime:     t.lastLossTime,
		LastError:        t.lastError,

		LastFailureReason: t.lastFailureReason,
	}
}

// GetView returns a thread-safe snapshot of the current statistics,
// including the full RTT history ring (up to HistoryCapacity entries).
func (t *TargetStats) GetView() TargetView {
	return t.GetViewWindow(HistoryCapacity)
}

// GetViewWindow copies at most n trailing RTT samples for the target and
// each port. Use zero for consumers that only need statistics.
func (t *TargetStats) GetViewWindow(n int) TargetView {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.viewLocked(n)
}

// GetPingViewWindow returns the target's ICMP stats with up to n trailing
// RTT samples. Port checks, route monitoring and IP change history are
// omitted so Ping Monitor and its graph can refresh without copying them.
func (t *TargetStats) GetPingViewWindow(n int) TargetView {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.pingViewLocked(n)
}

// PingWindowMax returns the maximum RTT in the trailing n ping samples
// without copying the history. It returns zero for an empty window.
func (t *TargetStats) PingWindowMax(n int) time.Duration {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.rtt.windowMax(n)
}

// FormatASN renders an AS number with its operator name, falling back to the
// AS number alone when the operator name is unknown.
func FormatASN(number, org string) string {
	if number == "" {
		return ""
	}
	if org == "" {
		return number
	}
	return number + " " + org
}

// FormatHop labels a route hop as "IP(ASN Org) ptr", leaving out the parts
// that are unknown; a hop with no responder is "*".
func FormatHop(ip, asn, org, ptr string) string {
	if ip == "" {
		return "*"
	}
	out := ip
	if annotation := FormatASN(asn, org); annotation != "" {
		out += "(" + annotation + ")"
	}
	if ptr != "" {
		out += " " + ptr
	}
	return out
}

// GetPortView returns a snapshot limited to what the port monitor shows: the
// target's ID, display name and port results (without RTT history). It skips
// the IP history, MTR hops, flap info and ping statistics a full view copies.
func (t *TargetStats) GetPortView() TargetView {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return TargetView{ID: t.id, Host: t.displayNameLocked(), PortResults: t.portViewsLocked(0)}
}
