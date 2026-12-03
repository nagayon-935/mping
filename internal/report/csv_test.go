package report

import (
	"bytes"
	"encoding/csv"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nagayon-935/mping/internal/stats"
)

func fullReport() Report {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	removed := now.Add(time.Minute)
	full := Target{
		Statistics:       stats.TargetSummary{Host: "example.com", IP: "192.0.2.1", ID: 1, MTRHops: []stats.HopSummary{{TTL: 1, IP: "10.0.0.1", PTR: "gw.example"}, {TTL: 2}}, MTRError: "socket: permission denied"},
		WindowStartedAt:  now,
		Group:            "g",
		IPChanges:        2,
		IPHistoryDropped: 1,
		IPHistory:        []stats.IPChange{{At: now, IP: "192.0.2.1"}},
		MTRFlapCount:     3,
		MTRLastFlapAt:    now,
		MTRLastFlapDesc:  "route changed",
		PortDetails:      []Port{{Port: 443, Protocol: "tcp", Status: "Open", LastChange: now}},
		Events:           []stats.Event{{At: now, Kind: "k", Message: "m"}},
		EventsDropped:    4,
	}
	gone := full
	gone.RemovedAt = &removed
	return Report{
		SchemaVersion: 1, SessionStartedAt: now, CollectionStartedAt: now, CapturedAt: now, CaptureCompletedAt: now,
		State: "running", Scope: "all",
		Targets:               []Target{full},
		RemovedTargets:        []Target{gone},
		RemovedTargetsDropped: 5,
		HTTPChecks:            []stats.HTTPCheckSummary{{URL: "https://example.com", Status: "UP", StatusCode: 200}},
	}
}

func TestCSVHasOneRowPerTargetIncludingRemovedOnes(t *testing.T) {
	r := fullReport()
	r.Targets[0].Statistics.Sent, r.Targets[0].Statistics.Recv = 10, 9
	r.Targets[0].Statistics.LastRTTMs, r.Targets[0].Statistics.AvgRTTMs = 12.3456, 10
	r.Targets[0].Statistics.PathMTU, r.Targets[0].Statistics.PMTU = 1450, 1402
	r.Targets[0].Statistics.PMTUStatus, r.Targets[0].Statistics.PMTUSource = "estimated", "os"
	r.Targets[0].SourceIP = "192.0.2.254"
	data, err := r.CSV()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(data, []byte("\ufeff")) {
		t.Fatal("CSV lacks the UTF-8 byte order mark")
	}
	rows, err := csv.NewReader(bytes.NewReader(bytes.TrimPrefix(data, []byte("\ufeff")))).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 3 || !slices.Equal(rows[0], csvHeader) {
		t.Fatalf("rows = %q, want the header, one active and one removed target", rows)
	}
	col := func(row []string, name string) string { return row[slices.Index(csvHeader, name)] }
	active, removed := rows[1], rows[2]
	for name, want := range map[string]string{
		"captured_at": "2026-01-02T03:04:05Z", "target_id": "1", "host": "example.com", "group": "g", "source_ip": "192.0.2.254",
		"removed_at": "", "sent": "10", "received": "9", "last_rtt_ms": "12.346", "avg_rtt_ms": "10.000",
		"route_changes": "3", "statistics_since": "2026-01-02T03:04:05Z",
		"path_mtu": "1450", "pmtu_payload": "1402", "pmtu_status": "estimated", "pmtu_source": "os",
	} {
		if got := col(active, name); got != want {
			t.Errorf("active %s = %q, want %q", name, got, want)
		}
	}
	if got := col(removed, "removed_at"); got != "2026-01-02T03:05:05Z" {
		t.Errorf("removed_at = %q", got)
	}
	// No reply yet: RTT and TTL are blank rather than zero.
	if got := col(removed, "avg_rtt_ms") + col(removed, "last_ttl"); got != "" {
		t.Errorf("RTT/TTL without replies = %q, want blank", got)
	}
}

func TestCSVKeepsTextCellsFromBecomingFormulas(t *testing.T) {
	r := Report{Targets: []Target{{Statistics: stats.TargetSummary{Host: "=HYPERLINK(\"x\")", Org: "+evil", PTR: "-1", LastError: "@x"}}}}
	data, err := r.CSV()
	if err != nil {
		t.Fatal(err)
	}
	rows, err := csv.NewReader(bytes.NewReader(bytes.TrimPrefix(data, []byte("\ufeff")))).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"host", "org", "ptr", "last_error"} {
		if got := rows[1][slices.Index(csvHeader, name)]; !strings.HasPrefix(got, "'") {
			t.Errorf("%s = %q, want a leading quote", name, got)
		}
	}
}
