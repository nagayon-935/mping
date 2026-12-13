package ui

import (
	"strings"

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
	writeDetailHeader(&b, v, opts)
	writeDetailPing(&b, v)
	writeDetailAnnotations(&b, v, opts)
	writeDetailRoute(&b, v, opts.Route)
	if opts.PortEnabled {
		writeDetailPorts(&b, v.PortResults)
	}
	events, dropped := t.Events()
	writeDetailEvents(&b, events, dropped)
	return b.String()
}
