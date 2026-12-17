// Package report formats immutable investigation results independently of TUI.
package report

import (
	"time"

	"github.com/nagayon-935/mping/internal/stats"
)

// Settings records the measurement configuration used for a report.
type Settings struct {
	IntervalMS          int64              `json:"interval_ms"`
	TimeoutMS           int64              `json:"timeout_ms"`
	PayloadBytes        int                `json:"payload_bytes"`
	Interface           string             `json:"interface,omitempty"`
	BoundSource         string             `json:"bound_source,omitempty"`
	SourceIPv4Hint      string             `json:"source_ipv4_hint,omitempty"` // session-wide, from the first IPv4 target with a route; Target.SourceIP is per target
	SourceIPv6Hint      string             `json:"source_ipv6_hint,omitempty"` // session-wide, from the first IPv6 target with a route; Target.SourceIP is per target
	Network             string             `json:"network"`
	Count               int                `json:"count"`
	DurationDeadline    *time.Time         `json:"duration_deadline,omitempty"`
	PMTUDiscovery       bool               `json:"pmtu_discovery"`
	Duration            string             `json:"duration"`
	DNSServer           string             `json:"dns_server,omitempty"`
	ResolveAll          bool               `json:"resolve_all"`
	Traceroute          bool               `json:"traceroute"`
	MTR                 bool               `json:"mtr"`
	Ports               []string           `json:"ports,omitempty"`
	HTTPURLs            []string           `json:"http_urls,omitempty"`
	Thresholds          map[string]float64 `json:"thresholds"`
	HealthFailures      int                `json:"health_failures"`
	HealthRecoveries    int                `json:"health_recoveries"`
	HealthWindowSeconds float64            `json:"health_window_seconds"`
	HTTPFollowRedirects bool               `json:"http_follow_redirects"`
}

// Port uses milliseconds throughout, matching the statistics export.
type Port struct {
	Port        int       `json:"port"`
	Protocol    string    `json:"protocol"`
	Status      string    `json:"status"`
	LastRTTMS   float64   `json:"last_rtt_ms"`
	MinRTTMS    float64   `json:"min_rtt_ms"`
	AvgRTTMS    float64   `json:"avg_rtt_ms"`
	MaxRTTMS    float64   `json:"max_rtt_ms"`
	OpenCount   int       `json:"open_count"`
	ClosedCount int       `json:"closed_count"`
	LastChange  time.Time `json:"last_change"`
}

// Target combines statistics, history and events captured for one target.
type Target struct {
	Statistics       stats.TargetSummary `json:"statistics"`
	WindowStartedAt  time.Time           `json:"window_started_at"`
	Group            string              `json:"group,omitempty"`
	InterfaceMTU     int                 `json:"interface_mtu,omitempty"`
	DNSServer        string              `json:"dns_server,omitempty"`
	SourceIP         string              `json:"source_ip,omitempty"` // source the route to this target selected at capture (removal for removed targets)
	MTRFlapCount     int                 `json:"mtr_flap_count"`
	MTRLastFlapAt    time.Time           `json:"mtr_last_flap_at,omitzero"`
	MTRLastFlapDesc  string              `json:"mtr_last_flap_description,omitempty"`
	IPHistoryDropped int                 `json:"ip_history_dropped"`
	IPChanges        int                 `json:"ip_changes"`
	IPHistory        []stats.IPChange    `json:"ip_history,omitempty"`
	Events           []stats.Event       `json:"events,omitempty"`
	EventsDropped    int                 `json:"events_dropped"`
	RemovedAt        *time.Time          `json:"removed_at,omitempty"`
	PortDetails      []Port              `json:"port_details,omitempty"`
}

// NewTarget reads the target once; all output formats use this same data.
func NewTarget(t *stats.TargetStats) Target {
	v, events, dropped := t.ReportData()
	summary := stats.TargetSummaryFromView(v)
	ports := make([]Port, 0, len(v.PortResults))
	for _, p := range v.PortResults {
		ports = append(ports, Port{
			Port:        p.Port,
			Protocol:    p.Protocol,
			Status:      p.Status,
			LastRTTMS:   stats.DurationMs(p.RTT),
			MinRTTMS:    stats.DurationMs(p.MinRTT),
			AvgRTTMS:    stats.DurationMs(p.AvgRTT),
			MaxRTTMS:    stats.DurationMs(p.MaxRTT),
			OpenCount:   p.OpenCount,
			ClosedCount: p.ClosedCount,
			LastChange:  p.LastChange,
		})
	}
	ipDropped := 0
	if len(v.IPHistory) > 0 {
		ipDropped = max(0, v.IPChanges+1-len(v.IPHistory))
	}
	return Target{
		InterfaceMTU:     v.IfaceMTU,
		SourceIP:         v.SourceIP,
		DNSServer:        v.DNSServer,
		MTRFlapCount:     v.MTRFlapCount,
		MTRLastFlapAt:    v.MTRLastFlapAt,
		MTRLastFlapDesc:  v.MTRLastFlapDesc,
		IPHistoryDropped: ipDropped,
		Statistics:       summary,
		WindowStartedAt:  v.WindowStartedAt,
		IPChanges:        v.IPChanges,
		IPHistory:        v.IPHistory,
		Events:           events,
		EventsDropped:    dropped,
		PortDetails:      ports,
	}
}

// Probe is the outcome of one remote probe (--from).
type Probe struct {
	Name     string     `json:"name"`
	State    string     `json:"state"`                  // connecting, connected or disconnected
	Reason   string     `json:"reason,omitempty"`       // why it is disconnected
	ExitCode *int       `json:"exit_code,omitempty"`    // of its ssh process; absent when mping ended it
	LastSeen *time.Time `json:"last_seen_at,omitempty"` // its latest observation
}

// Report is an immutable investigation snapshot shared by all output formats.
type Report struct {
	SchemaVersion         int                      `json:"schema_version"`
	CollectionStartedAt   time.Time                `json:"collection_started_at"`
	SessionStartedAt      time.Time                `json:"session_started_at"`
	CapturedAt            time.Time                `json:"captured_at"`
	CaptureCompletedAt    time.Time                `json:"capture_completed_at"`
	State                 string                   `json:"state"`
	PingFinished          bool                     `json:"ping_finished"`
	Scope                 string                   `json:"scope"`
	Settings              Settings                 `json:"settings"`
	Targets               []Target                 `json:"targets"`
	RemovedTargets        []Target                 `json:"removed_targets,omitempty"`
	RemovedTargetsDropped int                      `json:"removed_targets_dropped"`
	HTTPChecks            []stats.HTTPCheckSummary `json:"http_checks,omitempty"`
	Probes                []Probe                  `json:"probes,omitempty"`
}
