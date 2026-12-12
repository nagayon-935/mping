package ui

import (
	"fmt"
	"time"

	"github.com/mattn/go-runewidth"
	"github.com/nagayon-935/mping/internal/stats"
	"github.com/rivo/tview"
)

// maxPortColumnWidth returns the widest extracted port value or header, plus padding.
func maxPortColumnWidth(header string, views []stats.TargetView, extractor func(stats.PortCheckView) string) int {
	w := runewidth.StringWidth(header)
	for _, view := range views {
		for _, pr := range view.PortResults {
			if cur := runewidth.StringWidth(extractor(pr)); cur > w {
				w = cur
			}
		}
	}
	return w + 2
}

// portRow is one port result of a target. first marks the target's first
// row, which is the only one that names the target.
type portRow struct {
	host  string
	pr    stats.PortCheckView
	first bool
}

func portLabel(pr stats.PortCheckView) string { return fmt.Sprintf("%d/%s", pr.Port, pr.Protocol) }

// collectPortViews snapshots the targets that have port results and records
// each port's status, logging changes through logStatusChangeIfNeeded.
func collectPortViews(targets []*stats.TargetStats, lastStatuses map[string]string, log func(string)) []stats.TargetView {
	var views []stats.TargetView
	for _, t := range targets {
		view := t.GetPortView()
		if len(view.PortResults) == 0 {
			continue
		}
		views = append(views, view)
		for _, pr := range view.PortResults {
			key := fmt.Sprintf("%s|%d/%s", targetViewKey(view), pr.Port, pr.Protocol)
			subject := func() string {
				return fmt.Sprintf("[white]%s[-] [white]%d/%s:[white]", tview.Escape(view.Host), pr.Port, pr.Protocol)
			}
			logStatusChangeIfNeeded(lastStatuses, key, pr.Status, statusColorTag, subject, log)
		}
	}
	return views
}

// portLastText is the Last column text: the RTT when open, "timeout" when a
// filtered probe took time, "-" otherwise.
func portLastText(pr stats.PortCheckView) string {
	switch pr.Status {
	case "Open":
		return formatFixedMs(pr.RTT)
	case "Filtered", "Open|Filtered":
		if pr.RTT > 0 {
			return "timeout"
		}
	}
	return "-"
}

func portLastCell(r portRow) boxCell {
	text := portLastText(r.pr)
	if text == "timeout" {
		return boxCell{text: text, tag: levelTag(stats.LevelNone)}
	}
	return boxCell{text: text}
}

// portMonitorColumns defines every port monitor column in display order.
// targetWidth is the Target column's minimum width.
func portMonitorColumns(views []stats.TargetView, targetWidth int) []monitorColumn[portRow] {
	// col is a plain column of the given width showing text per port result.
	col := func(header string, width int, text func(stats.PortCheckView) string, full bool) monitorColumn[portRow] {
		return monitorColumn[portRow]{boxColumn{header: header, width: width},
			plainCell(func(r portRow) string { return text(r.pr) }), full}
	}
	// sized fits a plain column to its widest value.
	sized := func(header string, text func(stats.PortCheckView) string, full bool) monitorColumn[portRow] {
		return col(header, maxPortColumnWidth(header, views, text), text, full)
	}
	// Latency and count columns have fixed widths so the table does not
	// shift as values change, like the other monitors.
	latency := func(header string, text func(stats.PortCheckView) string, full bool) monitorColumn[portRow] {
		c := col(header, fixedMsColW, text, full)
		c.rightAlign = true
		return c
	}
	rtt := func(get func(stats.PortCheckView) time.Duration) func(stats.PortCheckView) string {
		return func(pr stats.PortCheckView) string {
			if pr.Status != "Open" {
				return "-"
			}
			return formatFixedMs(get(pr))
		}
	}
	// The target name is shown on the target's first port only.
	// Its minimum fits host names up to maxPortTargetW, so the full layout is
	// not picked at the cost of cutting short names that compact would show.
	target := monitorColumn[portRow]{boxColumn: boxColumn{header: "Target", width: targetWidth},
		cell: func(r portRow) boxCell {
			if r.first {
				return boxCell{text: r.host}
			}
			return boxCell{}
		}}
	port := sized("Port", portLabel, false)
	service := sized("Service", func(pr stats.PortCheckView) string { return portServiceName(pr.Port, pr.Protocol) }, true)
	status := monitorColumn[portRow]{boxColumn{header: "Status", width: runewidth.StringWidth("Open|Filtered") + 2},
		func(r portRow) boxCell { return boxCell{text: r.pr.Status, tag: statusColorTag(r.pr.Status)} }, false}
	last := latency("Last", portLastText, false)
	last.cell = portLastCell
	minC := latency("Min", rtt(func(pr stats.PortCheckView) time.Duration { return pr.MinRTT }), true)
	avg := latency("Avg", rtt(func(pr stats.PortCheckView) time.Duration { return pr.AvgRTT }), true)
	maxC := latency("Max", rtt(func(pr stats.PortCheckView) time.Duration { return pr.MaxRTT }), true)
	count := col("Open/Closed", runewidth.StringWidth("Open/Closed")+2, func(pr stats.PortCheckView) string {
		return fmt.Sprintf("%d/%d", pr.OpenCount, pr.ClosedCount)
	}, true)
	count.rightAlign = true
	change := col("Last Change", timeAgoColW, func(pr stats.PortCheckView) string {
		return formatLossAgo(pr.LastChange)
	}, true)

	return []monitorColumn[portRow]{target, port, service, status, last, minC, avg, maxC, count, change}
}

// portMonitorRows builds one row group per target, one row per port.
func portMonitorRows(views []stats.TargetView, cols []monitorColumn[portRow]) [][][]boxCell {
	groups := make([][][]boxCell, len(views))
	for ti, view := range views {
		for i, pr := range view.PortResults {
			groups[ti] = append(groups[ti], rowCells(cols, portRow{host: view.Host, pr: pr, first: i == 0}))
		}
	}
	return groups
}
