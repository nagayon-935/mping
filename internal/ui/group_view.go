package ui

import (
	"fmt"
	"strings"
	"time"

	"github.com/gdamore/tcell/v2"
	"github.com/mattn/go-runewidth"
	"github.com/rivo/tview"

	"github.com/nagayon-935/mping/internal/stats"
)

// Banner colors for group section headers. Kept distinct from the main
// table header (black background, headerColor text) so a group boundary
// reads as a strong band rather than another data row.
var (
	groupBannerBg = tcell.NewRGBColor(20, 55, 80)
	groupBannerFg = vividCyan
)

// TargetGroup describes a named group of targets for display purposes.
// Indices refer to positions in RunOptions.Targets.
type TargetGroup struct {
	Name    string
	Indices []int
	// Probe is set when the group is what one remote probe measures.
	Probe *ProbeStatus
}

// ProbeConnected is the state of a probe that is measuring. The others are
// stats.StateConnecting and stats.StateDisconnected.
const ProbeConnected = "connected"

// ProbeStatus is the state of the connection to a remote probe.
type ProbeStatus struct {
	State    string
	Reason   string    // why it is disconnected
	LastSeen time.Time // its latest observation, set once disconnected
}

// ProbeSuffix is what a target's label ends with when probe measures it.
func ProbeSuffix(probe string) string { return " @" + probe }

// hostInGroup is the target's label without the probe, which the banner of
// its group names.
func hostInGroup(v stats.TargetView) string {
	if v.Probe == "" {
		return v.Host
	}
	return strings.TrimSuffix(v.Host, ProbeSuffix(v.Probe))
}

// groupTableRowKind classifies each rendered row in the grouped table.
type groupTableRowKind int

const (
	groupRowUngrouped groupTableRowKind = iota // plain target, no group
	groupRowSpacer                             // blank separator row between sections
	groupRowHeader                             // group name banner row
	groupRowSubHeader                          // column header row repeated inside a group section
	groupRowTarget                             // individual target within a group
)

// groupTableRow maps a logical table row to its content source.
type groupTableRow struct {
	kind      groupTableRowKind
	targetIdx int // index into Targets; -1 for header/spacer/subheader rows
	groupIdx  int // index into Groups; -1 for ungrouped targets and spacer rows
}

// buildGroupRows returns the ordered list of table rows for the groups
// layout. Ungrouped targets appear first as a flat section (unchanged
// format), then each group renders as a self-contained section: a blank
// spacer row (when something precedes it), a banner header row, a repeated
// column-header row, and finally the group's target rows.
func buildGroupRows(
	targets []*stats.TargetStats,
	groups []TargetGroup,
) []groupTableRow {
	// Build a set of target indices that belong to any group.
	groupedIdx := make(map[int]struct{})
	for _, g := range groups {
		for _, idx := range g.Indices {
			groupedIdx[idx] = struct{}{}
		}
	}

	var rows []groupTableRow

	// Ungrouped targets first, preserving original order.
	for i := range targets {
		if _, inGroup := groupedIdx[i]; inGroup {
			continue
		}
		rows = append(rows, groupTableRow{
			kind: groupRowUngrouped, targetIdx: i, groupIdx: -1,
		})
	}

	// Groups in definition order: [spacer →] banner header → column header → targets.
	for gi, g := range groups {
		if len(rows) > 0 {
			rows = append(rows, groupTableRow{kind: groupRowSpacer, targetIdx: -1, groupIdx: -1})
		}
		rows = append(rows, groupTableRow{
			kind: groupRowHeader, targetIdx: -1, groupIdx: gi,
		})
		rows = append(rows, groupTableRow{kind: groupRowSubHeader, targetIdx: -1, groupIdx: gi})
		for _, idx := range g.Indices {
			if idx >= len(targets) {
				continue
			}
			rows = append(rows, groupTableRow{
				kind: groupRowTarget, targetIdx: idx, groupIdx: gi,
			})
		}
	}

	return rows
}

func groupStatusSummary(group TargetGroup, rows []columnRowContext) (int, []boxCell) {
	// Without a connection the targets' last judgments say nothing.
	if p := group.Probe; p != nil && p.State != ProbeConnected {
		level := stats.LevelPending
		if p.State == stats.StateDisconnected {
			level = levelStopped
		}
		summary := []boxCell{{text: fmt.Sprintf(" · %s %s", statusSymbol(level), p.State), tag: levelTag(level)}}
		if !p.LastSeen.IsZero() {
			summary = append(summary, boxCell{text: " · last " + p.LastSeen.Format(logTimeLayout), tag: levelTag(level)})
		}
		return len(group.Indices), summary
	}
	counts := make(map[stats.Level]int)
	total := 0
	for _, i := range group.Indices {
		if i < 0 || i >= len(rows) {
			continue
		}
		level := targetStatusLevel(rows[i].view)
		if level == stats.LevelNone || level == "" {
			level = stats.LevelPending
		}
		counts[level]++
		total++
	}
	if total > 0 && counts[stats.LevelOK] == total {
		tag := levelTag(stats.LevelOK)
		return total, []boxCell{
			{text: " · " + statusSymbol(stats.LevelOK), tag: tag},
			{text: " all OK", tag: tag},
		}
	}
	var summary []boxCell
	for _, level := range []stats.Level{stats.LevelCrit, stats.LevelWarn, stats.LevelPending, levelStopped} {
		if count := counts[level]; count > 0 {
			summary = append(summary, boxCell{text: fmt.Sprintf(" · %s %d", statusSymbol(level), count), tag: levelTag(level)})
		}
	}
	return total, summary
}

// setGroupHeaderRow fills a table row with a group banner: a colored band
// spanning every column so the group boundary is visually strong even
// though the table keeps a single set of borders/rules. The label (group
// name + member count) lives in column 0 when it fits. Status counts
// flow into following cells as needed.
func setGroupHeaderRow(table *tview.Table, tableRow int, widths []int,
	group TargetGroup, rows []columnRowContext,
) {
	total, summary := groupStatusSummary(group, rows)
	label := fmt.Sprintf("▸ %s  (%d hosts)", group.Name, total)
	if p := group.Probe; p != nil && p.State == stats.StateDisconnected {
		// Shown even when no column has room for the word.
		label = fmt.Sprintf("▸ %s %s  (%d hosts)", statusSymbol(levelStopped), group.Name, total)
	}
	// The banner must not widen a column (that pushes the last columns off
	// the table), so the label goes in the first column when it fits there,
	// else in the widest one, cut to that column's width.
	labelCol := 0
	if runewidth.StringWidth(label) > widths[0]-boxCellPadding {
		for c, w := range widths {
			if w > widths[labelCol] {
				labelCol = c
			}
		}
	}
	texts := make([]string, len(widths))
	texts[labelCol] = tview.Escape(truncateToDisplayWidth(label, widths[labelCol]-boxCellPadding))
	// The summary follows the label; what has no room there goes into the
	// columns before it.
	for i := range widths {
		c := (labelCol + i) % len(widths)
		remaining := widths[c] - boxCellPadding - tview.TaggedStringWidth(texts[c])
		for len(summary) > 0 {
			part := summary[0].text
			if texts[c] == "" {
				part = strings.TrimPrefix(part, " · ")
			}
			width := runewidth.StringWidth(part)
			if width > remaining {
				break
			}
			texts[c] += summary[0].tag + part + "[-]"
			remaining -= width
			summary = summary[1:]
		}
	}
	for c, w := range widths {
		innerWidth, text := w-boxCellPadding, texts[c]
		text = " " + text + strings.Repeat(" ", max(innerWidth-tview.TaggedStringWidth(text), 0)+1)
		cell := tview.NewTableCell(text).
			SetTextColor(groupBannerFg).
			SetBackgroundColor(groupBannerBg).
			SetAttributes(tcell.AttrBold).
			SetSelectable(false).
			SetMaxWidth(w)
		table.SetCell(tableRow, c, cell)
	}
}

// setGroupSpacerRow fills a table row with blank, non-selectable cells —
// the visual gap between the ungrouped section / previous group and the
// next group's banner.
func setGroupSpacerRow(table *tview.Table, tableRow int, widths []int) {
	for c, w := range widths {
		cell := tview.NewTableCell(strings.Repeat(" ", w)).
			SetBackgroundColor(tcell.ColorBlack).
			SetSelectable(false)
		table.SetCell(tableRow, c, cell)
	}
}

// setHeaderRow fills a table row with the column header cells. Shared by
// the main table header (row 0) and each group section's repeated column
// header, so both stay pixel-for-pixel consistent with the single column
// width calculation for this tick.
func setHeaderRow(table *tview.Table, tableRow int, headers []string, widths []int, aligns []int, color tcell.Color) {
	for i, h := range headers {
		text := padBoxCell(h, widths[i], aligns[i])
		cell := tview.NewTableCell(text).
			SetBackgroundColor(tcell.ColorBlack).
			SetTextColor(color).
			SetAttributes(tcell.AttrBold | tcell.AttrUnderline).
			SetSelectable(false).
			SetAlign(aligns[i])
		table.SetCell(tableRow, i, cell)
	}
}
