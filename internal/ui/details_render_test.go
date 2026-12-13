package ui

import (
	"flag"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/nagayon-935/mping/internal/stats"
)

var updateDetailGolden = flag.Bool("update-details-golden", false, "rewrite testdata/details_*.golden")

var (
	detailFullTimeRe = regexp.MustCompile(`\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}`)
	detailClockRe    = regexp.MustCompile(`\d{2}:\d{2}:\d{2}`)
	detailElapsedRe  = regexp.MustCompile(`\([^()]* elapsed\)`)
	detailAgoRe      = regexp.MustCompile(`[0-9a-z.]+ ago`)
	detailIDRe       = regexp.MustCompile(`Target #\d+`)
)

// normalizeDetails masks wall-clock dependent text so output can be compared exactly.
func normalizeDetails(s string) string {
	s = detailIDRe.ReplaceAllString(s, "Target #<ID>")
	s = detailFullTimeRe.ReplaceAllString(s, "<DATETIME>")
	s = detailClockRe.ReplaceAllString(s, "<CLOCK>")
	s = detailElapsedRe.ReplaceAllString(s, "(<ELAPSED> elapsed)")
	return detailAgoRe.ReplaceAllString(s, "<AGO>")
}

func populatedDetailTarget() *stats.TargetStats {
	target := stats.NewTargetStats("router.[example]")
	target.SetIP("192.0.2.1")
	target.SetIP("192.0.2.2")
	target.ConfigureHealth(stats.DefaultHealthPolicy())
	target.SetMeasurementState("running")
	target.SetASNInfo("AS64500", "JP", "Example [Org]")
	target.SetPTR("router.[ptr]")
	target.SetIfaceMTU(1500)
	target.SetPathMTU(stats.PathMTUInfo{MTU: 1450, Payload: 1402, Source: "os", Status: "estimated"})
	for range 5 {
		target.IncSent()
	}
	target.OnSuccess(12*time.Millisecond, 57)
	target.OnSuccess(18*time.Millisecond, 57)
	target.OnDuplicate()
	target.OnLateReply()
	target.OnFailure("timeout [x]")
	m := target.MTR()
	m.EnsureLen(2)
	m.SetIP(1, "10.0.0.1", stats.HopAnnotation{})
	m.SetIP(2, "198.51.100.[9]", stats.HopAnnotation{})
	m.RecordReply(1, "10.0.0.1", stats.HopAnnotation{}, 3*time.Millisecond)
	m.RecordLoss(2)
	open := stats.NewPortCheckResult(443, "tcp")
	open.SetResult("Open", 4*time.Millisecond)
	closed := stats.NewPortCheckResult(53, "udp")
	closed.SetResult("Closed [filtered]", 0)
	target.SetPortResults([]*stats.PortCheckResult{open, closed})
	for i := range 130 {
		target.RecordEvent("ping", "event [tag] "+string(rune('a'+i%26)))
	}
	return target
}

// TestDetailsGolden pins the full rendered text of a fully populated target.
func TestDetailsGolden(t *testing.T) {
	base := RunOptions{Interval: time.Second, Timeout: 2 * time.Second, PacketSize: 56, ASNEnabled: true, PTREnabled: true, MTUEnabled: true, PortEnabled: true}
	withRoute := func(r RouteMode) RunOptions { o := base; o.Route = r; return o }
	cases := []struct {
		name string
		opts RunOptions
	}{
		{"route_off", withRoute(RouteOff)},
		{"route_path", withRoute(RoutePath)},
		{"route_monitor", withRoute(RouteMonitor)},
		{"bare", RunOptions{}},
	}
	target := populatedDetailTarget()
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			got := normalizeDetails(renderHostDetails(target, tt.opts))
			path := filepath.Join("testdata", "details_"+tt.name+".golden")
			if *updateDetailGolden {
				if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			want, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if got != string(want) {
				t.Fatalf("details output changed:\n--- got ---\n%s\n--- want ---\n%s", got, want)
			}
		})
	}
}

func TestDetailRouteErrorWithCachedHops(t *testing.T) {
	target := stats.NewTargetStats("r")
	setRouteHops(target, "192.0.2.1")
	target.MTR().SetError("boom [x]")
	for _, mode := range []RouteMode{RoutePath, RouteMonitor} {
		out := renderHostDetails(target, RunOptions{Route: mode})
		if !strings.Contains(out, routeDiscoveryFailed) || !strings.Contains(out, "192.0.2.1") {
			t.Fatalf("mode %v lost error or cached hops:\n%s", mode, out)
		}
	}
}

func TestDetailEventsDroppedAndEmpty(t *testing.T) {
	empty := renderHostDetails(stats.NewTargetStats("r"), RunOptions{})
	if !strings.Contains(empty, "No events recorded.") || strings.Contains(empty, "omitted") {
		t.Fatalf("empty events text wrong:\n%s", empty)
	}
	full := renderHostDetails(populatedDetailTarget(), RunOptions{})
	if !strings.Contains(full, " older events omitted.") || strings.Contains(full, "No events recorded.") {
		t.Fatalf("dropped events text wrong:\n%s", full)
	}
}
