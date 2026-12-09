package ui

import (
	"fmt"
	"strings"
	"time"

	"github.com/gdamore/tcell/v2"
	"github.com/nagayon-935/mping/internal/stats"
	"github.com/rivo/tview"
)

type hostDetails struct {
	targetID uint64
	open     bool
	text     *tview.TextView
	graph    *graphView
	pane     *tview.Flex
	footer   *tview.TextView
	opts     RunOptions
}

func newHostDetails(opts RunOptions) *hostDetails {
	d := &hostDetails{opts: opts, text: tview.NewTextView().SetDynamicColors(true).SetScrollable(true).SetWrap(true), graph: newGraphView(nil, opts.Interval)}
	d.text.SetBorder(true).SetTitle(" Host Details ").SetBackgroundColor(tcell.ColorBlack)
	d.graph.includePorts = true
	d.graph.SetBorder(true).SetTitle(" Target RTT ").SetBackgroundColor(tcell.ColorBlack)
	d.footer = tview.NewTextView().SetText("? Help | Esc: Back | Tab: Panes | ↑↓: Scroll | d: Delete | w: Save | q: Quit").SetWrap(false)
	d.footer.SetBackgroundColor(tcell.ColorBlack)
	d.pane = tview.NewFlex().SetDirection(tview.FlexRow).AddItem(d.text, 0, 3, true).AddItem(d.graph, 0, 2, false).AddItem(d.footer, 1, 0, false)
	return d
}

func (d *hostDetails) refresh(targets []*stats.TargetStats) bool {
	for _, t := range targets {
		if t.ID() != d.targetID {
			continue
		}
		d.text.SetText(renderHostDetails(t, d.opts))
		d.graph.targets = []*stats.TargetStats{t}
		return true
	}
	return false
}

func renderHostDetails(t *stats.TargetStats, opts RunOptions) string {
	v := t.GetViewWindow(0)
	var b strings.Builder
	fmt.Fprintf(&b, "[yellow::b]%s[-::-]  Target #%d\n", tview.Escape(v.Host), v.ID)
	fmt.Fprintf(&b, "IP: %s\nSource: %s\nStarted: %s  (%s elapsed)\n", tview.Escape(v.IP), tview.Escape(opts.sources().forDst(v.IP)), detailTimestamp(v.StartedAt), time.Since(v.StartedAt).Round(time.Second))
	fmt.Fprintf(&b, "Ping statistics window: %s\n", detailTimestamp(v.WindowStartedAt))
	if v.Health.Configured {
		fmt.Fprintf(&b, "Measurements: %s | Health: %s — %s\nRecent loss (%.0fs): %.1f%% | Consecutive failures / replies: %d / %d\nLast probe: %s | Last reply: %s\n", tview.Escape(v.MeasurementState), v.Health.Status, tview.Escape(v.Health.Reason), v.Health.WindowSeconds, v.Health.RecentLossPct, v.Health.ConsecutiveFailures, v.Health.ConsecutiveSuccesses, detailTimestamp(v.Health.LastProbeAt), detailTimestamp(v.Health.LastReplyAt))
	}
	fmt.Fprintf(&b, "Interval: %s | Timeout: %s | Payload: %d bytes", opts.Interval, opts.Timeout, opts.PacketSize)
	fmt.Fprint(&b, "\n\n")
	fmt.Fprintf(&b, "[yellow]Ping[-]\nSent: %d | Received: %d | Loss: %d | Cancelled: %d\nLoss ratio (completed attempts): %.1f%% | DUP: %d | Late: %d\n", v.Sent, v.Recv, v.Loss, v.Cancelled, stats.LossRatio(v.Recv, v.Loss), v.Duplicates, v.LateReplies)
	fmt.Fprintf(&b, "RTT last/min/avg/max: %s / %s / %s / %s\nJitter: %s | TTL: %s | Last loss: %s\nError: %s\n", formatFixedMs(v.LastRTT), formatFixedMs(v.MinRTT), formatFixedMs(v.AvgRTT), formatFixedMs(v.MaxRTT), formatFixedMs(v.Jitter), intOrDash(v.LastTTL), formatLossAgo(v.LastLossTime), tview.Escape(v.LastError))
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
		fmt.Fprintln(&b, strings.Join(annotations, " | "))
	}
	if v.IPChanges > 0 {
		fmt.Fprintf(&b, "[yellow]Destination IP changed %d times during this measurement.[-]\n", v.IPChanges)
	}
	for _, change := range v.IPHistory {
		fmt.Fprintf(&b, "  %s  IP %s\n", change.At.Local().Format(logTimeLayout), tview.Escape(change.IP))
	}
	if opts.Route != RouteOff {
		title := "Route"
		if opts.Route == RouteMonitor {
			title = "MTR"
		}
		fmt.Fprintf(&b, "\n[yellow]%s[-]\n", title)
		if v.MTRError != "" {
			fmt.Fprintln(&b, routeDiscoveryFailed+tview.Escape(v.MTRError))
		} else if len(v.MTRHops) == 0 {
			fmt.Fprintln(&b, "Route not discovered yet.")
		}
		switch opts.Route {
		case RoutePath:
			if len(v.MTRHops) > 0 {
				fmt.Fprintln(&b, tview.Escape(strings.Join(hopLabels(v.MTRHops), " → ")))
			}
		case RouteMonitor:
			for _, hop := range v.MTRHops {
				fmt.Fprintf(&b, "%2d  %-20s Loss %.1f%%  Sent %d  Last %s  Avg %s\n", hop.TTL, tview.Escape(hop.IP), hop.LossPct, hop.Sent, formatFixedMs(hop.LastRTT), formatFixedMs(hop.AvgRTT))
			}
		}
	}
	if opts.PortEnabled {
		fmt.Fprintln(&b, "\n[yellow]Ports[-]")
		if len(v.PortResults) == 0 {
			fmt.Fprintln(&b, "Port checks not enabled.")
		}
		for _, port := range v.PortResults {
			fmt.Fprintf(&b, "%d/%s  %s  RTT %s  Open %d  Closed/Filtered %d\n", port.Port, port.Protocol, tview.Escape(port.Status), formatFixedMs(port.RTT), port.OpenCount, port.ClosedCount)
		}
	}
	fmt.Fprintln(&b, "\n[yellow]Target Events[-]")
	events, dropped := t.Events()
	if dropped > 0 {
		fmt.Fprintf(&b, "%d older events omitted.\n", dropped)
	}
	if len(events) == 0 {
		fmt.Fprintln(&b, "No events recorded.")
	}
	for _, event := range events {
		fmt.Fprintf(&b, "%s  %s: %s\n", event.At.Local().Format(logTimeLayout), tview.Escape(event.Kind), tview.Escape(event.Message))
	}
	return b.String()
}

func detailTimestamp(at time.Time) string {
	if at.IsZero() {
		return "-"
	}
	return at.Local().Format("2006-01-02 15:04:05")
}
