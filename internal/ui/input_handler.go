package ui

import (
	"fmt"
	"time"

	"github.com/gdamore/tcell/v2"
	"github.com/rivo/tview"

	"github.com/nagayon-935/mping/internal/stats"
)

// inputHandlerDeps bundles everything the main key handler needs: widgets
// and callbacks that stay fixed for Run()'s lifetime, plus pointers to the
// render state it shares with tableRenderer (rowCount, and the viewState with
// the error log and per-host alert/status caches) — pointers because both
// sides must observe the same reassignment (e.g. the 'R' key resetting
// errorLogs to a fresh slice).
type inputHandlerDeps struct {
	app             *tview.Application
	table           *tview.Table
	addHostInput    *tview.InputField
	deleteHostInput *tview.InputField
	footer          *tview.TextView
	pages           *tview.Pages
	targets         func() []*stats.TargetStats

	rowCount *int
	vs       *viewState
	// forceUpdate re-renders the table immediately after a scroll key
	// changes the offset, rather than waiting for the next (possibly
	// dirty-gated, see run_support.go's shouldRedraw) refresh tick — table
	// rows are now rendered only within the visible scroll window, so
	// without this a scroll could momentarily show blank rows until the
	// next tick populates them.
	forceUpdate    func()
	navigate       func(tcell.Key)
	openDetails    func()
	deleteSelected func()

	routeEnabled bool
	portEnabled  bool
	httpEnabled  bool

	onReset          func()
	onStop           func()
	measurementState func() string
	onRestart        func() error
	onResetRoute     func()
	onResetPort      func()
	onResetHTTP      func()
	onAddHost        func(host string) error
	onDeleteHost     func(host string) error

	session *uiSession
}

// monitorState describes UI operation progress. The supervisor owns the
// actual measurement state: stopping/restarting last until its callback
// completes. S during stopping is queued after stop; repeated S while
// restarting is ignored. R leaves the running/stopped state unchanged.
type monitorState uint8

const (
	monitorRunning monitorState = iota
	monitorStopping
	monitorStopped
	monitorRestarting
)

// inputHandler owns UI state transitions on the event loop. Callback
// operations execute FIFO on the session worker, and results return through
// its cancellable UI mailbox. Stop, restart, and reset can never overtake.
type inputHandler struct {
	inputHandlerDeps
	state monitorState
}

// newInputHandler returns the main key handler for Run's input capture.
func newInputHandler(d inputHandlerDeps) func(event *tcell.EventKey) *tcell.EventKey {
	h := &inputHandler{inputHandlerDeps: d, state: monitorRunning}
	return h.handle
}

func (h *inputHandler) handle(event *tcell.EventKey) *tcell.EventKey {
	// Browser controls and count completion can change the supervisor while
	// this input handler is idle. Never override an operation still queued.
	if h.measurementState != nil && (h.state == monitorRunning || h.state == monitorStopped) {
		state := h.measurementState()
		if state == "stopped" || state == "finished" {
			h.state = monitorStopped
		} else if state == "running" {
			h.state = monitorRunning
		}
	}
	// Pass all events through when a text input is focused.
	switch h.app.GetFocus() {
	case h.addHostInput, h.deleteHostInput:
		return event
	}
	if h.app.GetFocus() == h.table {
		switch event.Key() {
		case tcell.KeyEnter:
			if h.openDetails != nil {
				h.openDetails()
				return nil
			}
		case tcell.KeyUp, tcell.KeyDown, tcell.KeyPgUp, tcell.KeyPgDn:
			if h.navigate != nil {
				h.navigate(event.Key())
			} else {
				h.scrollTable(event.Key())
			}
			return nil
		}
	}
	switch event.Rune() {
	case 'a':
		if h.onAddHost != nil {
			h.pages.SwitchToPage("addHost")
			h.app.SetFocus(h.addHostInput)
			return nil
		}
	case 'd':
		if h.deleteSelected != nil {
			h.deleteSelected()
			return nil
		}
		// Compatibility path for standalone handlers without deleteSelected.
		// Run always wires deleteSelected, so production never reaches this
		// path even though cmd/main also supplies OnDeleteHost.
		if h.onDeleteHost != nil {
			h.pages.SwitchToPage("deleteHost")
			h.app.SetFocus(h.deleteHostInput)
			return nil
		}
	case 'q':
		h.session.Stop()
		h.app.Stop()
	case 's':
		h.stop()
	case 'S':
		h.restart()
	case 'R':
		h.reset()
	}
	return event
}

// scrollTable moves the table's row offset when no selection-based
// navigation is wired (standalone callers). Run always wires navigate,
// so this fallback is unused in production.
func (h *inputHandler) scrollTable(key tcell.Key) {
	rowOffset, colOffset := h.table.GetOffset()
	maxOffset := max(*h.rowCount-(tableMinVisibleRows+1), 0)
	switch key {
	case tcell.KeyUp:
		rowOffset--
	case tcell.KeyDown:
		rowOffset++
	case tcell.KeyPgUp:
		rowOffset -= tableMinVisibleRows
	case tcell.KeyPgDn:
		rowOffset += tableMinVisibleRows
	}
	h.table.SetOffset(min(max(rowOffset, 0), maxOffset), colOffset)
	if h.forceUpdate != nil {
		h.forceUpdate()
	}
}

func (h *inputHandler) showState() {
	if h.footer == nil {
		return
	}
	switch h.state {
	case monitorRunning:
		h.footer.SetText(footerHelpText)
	case monitorStopping:
		h.footer.SetText("Stopping... Press 'S' to restart after stop, 'q' to quit | ? Help")
	case monitorStopped:
		h.footer.SetText("Stopped. Press 'S' to restart, 'q' to quit, 'R' to reset stats | ? Help")
	case monitorRestarting:
		h.footer.SetText("Restarting... Press 'q' to quit | ? Help")
	}
	h.footer.SetTextColor(tcell.ColorYellow)
}

func (h *inputHandler) submit(f func()) bool {
	if h.session.Submit(f) {
		return true
	}
	h.vs.appendLog(queueFullLog)
	return false
}

// stop ('s') stops measuring; only from running.
func (h *inputHandler) stop() {
	if h.state != monitorRunning {
		return
	}
	h.state = monitorStopping
	h.vs.appendLog(fmt.Sprintf("[yellow][%s] Stop requested by user[-]", time.Now().Format(logTimeLayout)))
	if !h.submit(func() {
		if h.onStop != nil {
			h.onStop()
		}
		h.session.Post(func() {
			if h.state == monitorStopping {
				h.state = monitorStopped
				h.showState()
			}
		})
	}) {
		h.state = monitorRunning
		return
	}
	h.showState()
}

// restart ('S') resumes measuring after a stop, queued behind it if the stop
// is still in progress.
func (h *inputHandler) restart() {
	if (h.state != monitorStopping && h.state != monitorStopped) || h.onRestart == nil {
		return
	}
	previous := h.state
	h.state = monitorRestarting
	h.vs.appendLog(fmt.Sprintf("[yellow][%s] Restart requested by user[-]", time.Now().Format(logTimeLayout)))
	if !h.submit(func() {
		err := h.onRestart()
		h.session.Post(func() {
			if err != nil {
				h.state = monitorStopped
				h.showState()
				h.vs.appendLog(fmt.Sprintf("[red][%s] Restart failed: %v[-]", time.Now().Format(logTimeLayout), err))
				return
			}
			h.state = monitorRunning
			h.showState()
		})
	}) {
		h.state = previous
	}
	h.showState()
}

// reset ('R') clears statistics and restarts the running monitors.
func (h *inputHandler) reset() {
	h.vs.reset()
	if h.onReset != nil {
		h.submit(h.onReset)
		return
	}
	// Compatibility path for standalone callers. cmd/main always supplies
	// OnReset, so production returns above even though the individual reset
	// callbacks are also supplied when their monitors are enabled. Keep even
	// the counter reset on the same FIFO worker as stop and restart.
	running := h.state == monitorRunning || h.state == monitorRestarting
	var targets []*stats.TargetStats
	if h.targets != nil {
		targets = h.targets()
	}
	h.submit(func() {
		for _, t := range targets {
			t.Reset()
		}
		if !running {
			return
		}
		if h.routeEnabled && h.onResetRoute != nil {
			h.onResetRoute()
		}
		if h.portEnabled && h.onResetPort != nil {
			h.onResetPort()
		}
		if h.httpEnabled && h.onResetHTTP != nil {
			h.onResetHTTP()
		}
	})
}
