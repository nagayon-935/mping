package ui

import (
	"fmt"
	"strings"
	"time"

	"github.com/nagayon-935/mping/internal/stats"
	"github.com/rivo/tview"
)

func writeDetailHeader(b *strings.Builder, v stats.TargetView, opts RunOptions) {
	fmt.Fprintf(b, "[yellow::b]%s[-::-]  Target #%d\n", tview.Escape(v.Host), v.ID)
	fmt.Fprintf(b, "IP: %s\nSource: %s\nStarted: %s  (%s elapsed)\n", tview.Escape(v.IP), tview.Escape(opts.sources().forDst(v.IP)), detailTimestamp(v.StartedAt), time.Since(v.StartedAt).Round(time.Second))
	fmt.Fprintf(b, "Ping statistics window: %s\n", detailTimestamp(v.WindowStartedAt))
	if v.Health.Configured {
		fmt.Fprintf(b, "Measurements: %s | Health: %s — %s\nRecent loss (%.0fs): %.1f%% | Consecutive failures / replies: %d / %d\nLast probe: %s | Last reply: %s\n", tview.Escape(v.MeasurementState), v.Health.Status, tview.Escape(v.Health.Reason), v.Health.WindowSeconds, v.Health.RecentLossPct, v.Health.ConsecutiveFailures, v.Health.ConsecutiveSuccesses, detailTimestamp(v.Health.LastProbeAt), detailTimestamp(v.Health.LastReplyAt))
	}
	fmt.Fprintf(b, "Interval: %s | Timeout: %s | Payload: %d bytes", opts.Interval, opts.Timeout, opts.PacketSize)
	fmt.Fprint(b, "\n\n")
}

func writeDetailPing(b *strings.Builder, v stats.TargetView) {
	fmt.Fprintf(b, "[yellow]Ping[-]\nSent: %d | Received: %d | Loss: %d | Cancelled: %d\nLoss ratio (completed attempts): %.1f%% | DUP: %d | Late: %d\n", v.Sent, v.Recv, v.Loss, v.Cancelled, stats.LossRatio(v.Recv, v.Loss), v.Duplicates, v.LateReplies)
	fmt.Fprintf(b, "RTT last/min/avg/max: %s / %s / %s / %s\nJitter: %s | TTL: %s | Last loss: %s\nError: %s\n", formatFixedMs(v.LastRTT), formatFixedMs(v.MinRTT), formatFixedMs(v.AvgRTT), formatFixedMs(v.MaxRTT), formatFixedMs(v.Jitter), intOrDash(v.LastTTL), formatLossAgo(v.LastLossTime), tview.Escape(v.LastError))
}

func writeDetailAnnotations(b *strings.Builder, v stats.TargetView, opts RunOptions) {
	var annotations []string
	if opts.ASNEnabled {
		annotations = append(annotations, fmt.Sprintf("ASN: %s %s", tview.Escape(v.ASN), tview.Escape(v.Org)))
	}
	if opts.PTREnabled {
		annotations = append(annotations, "PTR: "+tview.Escape(v.PTR))
	}
	if v.IfaceMTU > 0 {
		annotations = append(annotations, fmt.Sprintf("Interface MTU: %d", v.IfaceMTU))
	}
	if opts.MTUEnabled && v.PMTU > 0 {
		if v.PathMTU > 0 {
			annotations = append(annotations, fmt.Sprintf("PMTU: %d (%s)", v.PathMTU, v.PMTUStatus))
		}
		annotations = append(annotations, fmt.Sprintf("PMTU payload: %d", v.PMTU))
	}
	if len(annotations) > 0 {
		fmt.Fprintln(b, strings.Join(annotations, " | "))
	}
	if v.IPChanges > 0 {
		fmt.Fprintf(b, "[yellow]Destination IP changed %d times during this measurement.[-]\n", v.IPChanges)
	}
	for _, change := range v.IPHistory {
		fmt.Fprintf(b, "  %s  IP %s\n", change.At.Local().Format(logTimeLayout), tview.Escape(change.IP))
	}
}

func writeDetailRoute(b *strings.Builder, v stats.TargetView, route RouteMode) {
	if route == RouteOff {
		return
	}
	title := "Route"
	if route == RouteMonitor {
		title = "MTR"
	}
	fmt.Fprintf(b, "\n[yellow]%s[-]\n", title)
	if v.MTRError != "" {
		fmt.Fprintln(b, routeDiscoveryFailed+tview.Escape(v.MTRError))
	} else if len(v.MTRHops) == 0 {
		fmt.Fprintln(b, "Route not discovered yet.")
	}
	switch route {
	case RoutePath:
		if len(v.MTRHops) > 0 {
			fmt.Fprintln(b, tview.Escape(strings.Join(hopLabels(v.MTRHops), " → ")))
		}
	case RouteMonitor:
		for _, hop := range v.MTRHops {
			fmt.Fprintf(b, "%2d  %-20s Loss %.1f%%  Sent %d  Last %s  Avg %s\n", hop.TTL, tview.Escape(hop.IP), hop.LossPct, hop.Sent, formatFixedMs(hop.LastRTT), formatFixedMs(hop.AvgRTT))
		}
	}
}

func writeDetailPorts(b *strings.Builder, results []stats.PortCheckView) {
	fmt.Fprintln(b, "\n[yellow]Ports[-]")
	if len(results) == 0 {
		fmt.Fprintln(b, "Port checks not enabled.")
	}
	for _, port := range results {
		fmt.Fprintf(b, "%d/%s  %s  RTT %s  Open %d  Closed/Filtered %d\n", port.Port, port.Protocol, tview.Escape(port.Status), formatFixedMs(port.RTT), port.OpenCount, port.ClosedCount)
	}
}

func writeDetailEvents(b *strings.Builder, events []stats.Event, dropped int) {
	fmt.Fprintln(b, "\n[yellow]Target Events[-]")
	if dropped > 0 {
		fmt.Fprintf(b, "%d older events omitted.\n", dropped)
	}
	if len(events) == 0 {
		fmt.Fprintln(b, "No events recorded.")
	}
	for _, event := range events {
		fmt.Fprintf(b, "%s  %s: %s\n", event.At.Local().Format(logTimeLayout), tview.Escape(event.Kind), tview.Escape(event.Message))
	}
}

func detailTimestamp(at time.Time) string {
	if at.IsZero() {
		return "-"
	}
	return at.Local().Format("2006-01-02 15:04:05")
}
