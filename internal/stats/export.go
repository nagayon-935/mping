package stats

import "time"

// ExportSnapshot is the root of the JSON statistics export.
type ExportSnapshot struct {
	Timestamp  time.Time          `json:"timestamp"`
	Targets    []TargetSummary    `json:"targets"`
	HTTPChecks []HTTPCheckSummary `json:"http_checks,omitempty"`
}

// TargetSummary is a JSON-serialisable summary for a single ping target.
type TargetSummary struct {
	Health           Health    `json:"health"`
	Levels           Levels    `json:"levels"`
	MeasurementState string    `json:"measurement_state"`
	ID               uint64    `json:"id"`
	StartedAt        time.Time `json:"started_at"`
	Cancelled        int       `json:"cancelled,omitempty"`
	Interrupted      int       `json:"interrupted,omitempty"` // the part of cancelled lost with a probe connection
	Probe            string    `json:"probe,omitempty"`       // remote probe name; absent for mping itself
	Host             string    `json:"host"`
	IP               string    `json:"ip"`
	ASN              string    `json:"asn,omitempty"`
	Country          string    `json:"country,omitempty"`
	Org              string    `json:"org,omitempty"`
	PTR              string    `json:"ptr,omitempty"`
	Sent             int       `json:"sent"`
	Recv             int       `json:"recv"`
	Loss             int       `json:"loss"`
	// Duplicates and LateReplies are omitempty since the overwhelming
	// majority of runs never see either; see the stats.TargetStats fields
	// duplicates and lateReplies for what each counts and why neither is
	// folded into Recv or Loss.
	Duplicates       int           `json:"duplicates,omitempty"`
	LateReplies      int           `json:"late_replies,omitempty"`
	LossRatePct      float64       `json:"loss_rate_pct"`
	MinRTTMs         float64       `json:"min_rtt_ms"`
	AvgRTTMs         float64       `json:"avg_rtt_ms"`
	MaxRTTMs         float64       `json:"max_rtt_ms"`
	LastRTTMs        float64       `json:"last_rtt_ms"`
	JitterMs         float64       `json:"jitter_ms"`
	LastTTL          int           `json:"last_ttl"`
	LastError        string        `json:"last_error,omitempty"`
	LastLossTime     *time.Time    `json:"last_loss_time,omitempty"`
	PortResults      []PortSummary `json:"port_results,omitempty"`
	PMTU             int           `json:"pmtu,omitempty"`
	PathMTU          int           `json:"path_mtu,omitempty"`
	PMTUSource       string        `json:"pmtu_source,omitempty"`
	PMTUStatus       string        `json:"pmtu_status,omitempty"`
	PMTUBottleneckIP string        `json:"pmtu_bottleneck_ip,omitempty"`
	MTRHops          []HopSummary  `json:"mtr_hops,omitempty"`
	MTRError         string        `json:"mtr_error,omitempty"`
}

// HopSummary is a JSON-serialisable summary for a single MTR hop.
type HopSummary struct {
	TTL                int     `json:"ttl"`
	IP                 string  `json:"ip"` // "" when hop never responded
	ASN                string  `json:"asn,omitempty"`
	Country            string  `json:"country,omitempty"`
	Org                string  `json:"org,omitempty"`
	PTR                string  `json:"ptr,omitempty"`
	Sent               int     `json:"sent"`
	Recv               int     `json:"recv"`
	LossPct            float64 `json:"loss_pct"`
	LossLevel          Level   `json:"loss_level"`
	EffectiveLossPct   float64 `json:"effective_loss_pct"`
	EffectiveLossLevel Level   `json:"effective_loss_level"`
	LastRTTMs          float64 `json:"last_rtt_ms"`
	AvgRTTMs           float64 `json:"avg_rtt_ms"`
	MinRTTMs           float64 `json:"min_rtt_ms"`
	MaxRTTMs           float64 `json:"max_rtt_ms"`
	JitterMs           float64 `json:"jitter_ms"`
}

// PortSummary is a JSON-serialisable summary for a single port check result.
type PortSummary struct {
	Port        int     `json:"port"`
	Protocol    string  `json:"protocol"`
	Status      string  `json:"status"`
	Level       Level   `json:"level"`
	RTTMs       float64 `json:"rtt_ms"`
	OpenCount   int     `json:"open_count"`
	ClosedCount int     `json:"closed_count"`
}

// HTTPCheckSummary is a JSON-serialisable summary for a single HTTP health check.
type HTTPCheckSummary struct {
	Reason     string  `json:"reason,omitempty"`
	URL        string  `json:"url"`
	Status     string  `json:"status"`
	Level      Level   `json:"level"`
	StatusCode int     `json:"status_code"`
	LastRTTMs  float64 `json:"last_rtt_ms"`
	MinRTTMs   float64 `json:"min_rtt_ms,omitempty"`
	AvgRTTMs   float64 `json:"avg_rtt_ms,omitempty"`
	MaxRTTMs   float64 `json:"max_rtt_ms,omitempty"`
	UpCount    int     `json:"up_count"`
	DownCount  int     `json:"down_count"`
}

// DurationMs converts a duration to milliseconds without truncating to whole microseconds.
func DurationMs(d time.Duration) float64 {
	return float64(d) / float64(time.Millisecond)
}

// BuildSnapshot builds an ExportSnapshot from the given targets and optional HTTP results.
// GetViewWindow is called once per target without copying unused RTT history.
// If targets is nil or empty, Targets in the returned snapshot is a non-nil,
// empty slice (JSON encodes as [] rather than null).
func BuildSnapshot(targets []*TargetStats, httpResults []*HTTPCheckResult) ExportSnapshot {
	snap := ExportSnapshot{Targets: make([]TargetSummary, len(targets))}
	for i, t := range targets {
		snap.Targets[i] = TargetSummaryFromView(t.GetViewWindow(0))
	}
	snap.HTTPChecks = HTTPCheckSummaries(httpResults)
	snap.Timestamp = time.Now().UTC()
	return snap
}

// TargetSummaryFromView converts one immutable target view without reading live state.
func TargetSummaryFromView(v TargetView) TargetSummary {
	// Same definition as the TUI: completed attempts (recv+loss). Sent is not
	// the denominator because unsent failures (DNS/write errors) add to Loss only.
	lossRatePct := LossRatio(v.Recv, v.Loss)

	var lastLossTime *time.Time
	if !v.LastLossTime.IsZero() {
		ts := v.LastLossTime.UTC()
		lastLossTime = &ts
	}

	return TargetSummary{
		Health: v.Health, Levels: v.Levels, MeasurementState: v.MeasurementState,
		ID: v.ID, StartedAt: v.StartedAt, Cancelled: v.Cancelled, Interrupted: v.Interrupted, Probe: v.Probe,
		Host:             v.Host,
		IP:               v.IP,
		ASN:              v.ASN,
		Country:          v.Country,
		Org:              v.Org,
		PTR:              v.PTR,
		Sent:             v.Sent,
		Recv:             v.Recv,
		Loss:             v.Loss,
		Duplicates:       v.Duplicates,
		LateReplies:      v.LateReplies,
		LossRatePct:      lossRatePct,
		MinRTTMs:         DurationMs(v.MinRTT),
		AvgRTTMs:         DurationMs(v.AvgRTT),
		MaxRTTMs:         DurationMs(v.MaxRTT),
		LastRTTMs:        DurationMs(v.LastRTT),
		JitterMs:         DurationMs(v.Jitter),
		LastTTL:          v.LastTTL,
		LastError:        v.LastError,
		LastLossTime:     lastLossTime,
		PortResults:      portSummaries(v.PortResults),
		PMTU:             v.PMTU,
		PathMTU:          v.PathMTU,
		PMTUSource:       v.PMTUSource,
		PMTUStatus:       v.PMTUStatus,
		PMTUBottleneckIP: v.PMTUBottleneckIP,
		MTRHops:          hopSummaries(v.MTRHops, v.Thresholds),
		MTRError:         v.MTRError,
	}
}

func portSummaries(results []PortCheckView) []PortSummary {
	var portResults []PortSummary
	for _, p := range results {
		portResults = append(portResults, PortSummary{
			Port:        p.Port,
			Protocol:    p.Protocol,
			Status:      p.Status,
			Level:       PortStatusLevel(p.Status),
			RTTMs:       DurationMs(p.RTT),
			OpenCount:   p.OpenCount,
			ClosedCount: p.ClosedCount,
		})
	}
	return portResults
}

func hopSummaries(hops []HopView, thresholds Thresholds) []HopSummary {
	var mtrHops []HopSummary
	effective := EffectiveHopLosses(hops)
	for i, h := range hops {
		mtrHops = append(mtrHops, HopSummary{
			TTL:                h.TTL,
			IP:                 h.IP,
			ASN:                h.ASN,
			Country:            h.Country,
			Org:                h.Org,
			PTR:                h.PTR,
			Sent:               h.Sent,
			Recv:               h.Recv,
			LossPct:            h.LossPct,
			LossLevel:          thresholds.HopLoss(h.LossPct),
			EffectiveLossPct:   effective[i],
			EffectiveLossLevel: thresholds.HopLoss(effective[i]),
			LastRTTMs:          DurationMs(h.LastRTT),
			AvgRTTMs:           DurationMs(h.AvgRTT),
			MinRTTMs:           DurationMs(h.MinRTT),
			MaxRTTMs:           DurationMs(h.MaxRTT),
			JitterMs:           DurationMs(h.Jitter),
		})
	}
	return mtrHops
}

// HTTPCheckSummaries snapshots each check once and returns nil for an empty set.
func HTTPCheckSummaries(httpResults []*HTTPCheckResult) []HTTPCheckSummary {
	if len(httpResults) == 0 {
		return nil
	}
	summaries := make([]HTTPCheckSummary, len(httpResults))
	for i, r := range httpResults {
		v := r.GetView()
		summaries[i] = HTTPCheckSummary{
			URL:        v.URL,
			Status:     v.Status,
			Level:      HTTPStatusLevel(v.Status),
			Reason:     v.Reason,
			StatusCode: v.StatusCode,
			LastRTTMs:  DurationMs(v.RTT),
			MinRTTMs:   DurationMs(v.MinRTT),
			AvgRTTMs:   DurationMs(v.AvgRTT),
			MaxRTTMs:   DurationMs(v.MaxRTT),
			UpCount:    v.UpCount,
			DownCount:  v.DownCount,
		}
	}

	return summaries
}
