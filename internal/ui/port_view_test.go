package ui

import (
	"strings"
	"testing"
	"time"

	"github.com/nagayon-935/mping/internal/stats"
)

func portTarget(host string, results ...*stats.PortCheckResult) *stats.TargetStats {
	target := stats.NewTargetStats(host)
	target.SetPortResults(results)
	return target
}

func portCheck(port int, proto, status string, rtt time.Duration) *stats.PortCheckResult {
	r := stats.NewPortCheckResult(port, proto)
	r.SetResult(status, rtt)
	return r
}

func TestPortMonitorTracksChangesWhenTooNarrow(t *testing.T) {
	// Arrange
	target := portTarget("example.com", portCheck(443, "tcp", "Open", 5*time.Millisecond))
	key := targetViewKey(target.GetView()) + "|443/tcp"
	statuses := map[string]string{key: "Closed"}
	var logs []string

	// Act
	renderPortMonitorTable([]*stats.TargetStats{target}, 3, statuses, func(msg string) { logs = append(logs, msg) })

	// Assert
	if len(logs) != 1 || !strings.Contains(logs[0], "Open") {
		t.Fatalf("expected one status-change log even when too narrow, got logs=%q", logs)
	}
	if statuses[key] != "Open" {
		t.Fatalf("status = %q, want Open", statuses[key])
	}
}

func TestPortMonitorKeepsDuplicateHostsSeparate(t *testing.T) {
	// Arrange
	a := portTarget("dup.example", portCheck(80, "tcp", "Open", time.Millisecond))
	b := portTarget("dup.example", portCheck(80, "tcp", "Closed", 0))
	statuses := map[string]string{}

	// Act
	renderPortMonitorTable([]*stats.TargetStats{a, b}, 140, statuses, nil)

	// Assert
	if len(statuses) != 2 {
		t.Fatalf("expected two independent status keys, got %v", statuses)
	}
	if statuses[targetViewKey(a.GetView())+"|80/tcp"] != "Open" || statuses[targetViewKey(b.GetView())+"|80/tcp"] != "Closed" {
		t.Fatalf("statuses not tracked per target: %v", statuses)
	}
}

func TestPortMonitorMultiplePortsShowHostOnce(t *testing.T) {
	// Arrange
	target := portTarget("multi.example",
		portCheck(22, "tcp", "Open", time.Millisecond),
		portCheck(80, "tcp", "Open", time.Millisecond),
		portCheck(443, "tcp", "Open", time.Millisecond))

	// Act
	got := renderPortMonitorTable([]*stats.TargetStats{target}, 140, map[string]string{}, nil)

	// Assert
	if n := strings.Count(got, "multi.example"); n != 1 {
		t.Fatalf("host shown %d times, want 1:\n%s", n, got)
	}
	var rows []string
	for _, line := range strings.Split(got, "\n") {
		if strings.Contains(line, "/tcp") {
			rows = append(rows, line)
		}
	}
	if len(rows) != 3 {
		t.Fatalf("got %d port rows, want 3:\n%s", len(rows), got)
	}
	if !strings.Contains(rows[0], "multi.example") || !strings.Contains(rows[0], "22/tcp") {
		t.Errorf("first port row lacks host/port 22: %q", rows[0])
	}
	for i, row := range rows[1:] {
		if strings.Contains(row, "multi.example") {
			t.Errorf("row %d repeats the host: %q", i+1, row)
		}
	}
}
