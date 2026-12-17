package ui

import (
	"errors"
	"strings"
	"testing"

	"github.com/gdamore/tcell/v2"
	"github.com/rivo/tview"

	"github.com/nagayon-935/mping/internal/stats"
)

// newTestInputHandler builds a handler whose focus starts on the table.
// Callers adjust the returned deps before calling build.
func newTestInputHandler(t *testing.T) (*inputHandlerDeps, func() *inputHandler) {
	t.Helper()
	s := newUISession()
	t.Cleanup(func() { s.Stop(); s.Wait() })
	app := tview.NewApplication()
	table := tview.NewTable()
	app.SetFocus(table)
	d := &inputHandlerDeps{
		app: app, table: table, addHostInput: tview.NewInputField(),
		footer: tview.NewTextView(), pages: tview.NewPages(),
		vs: newViewState(tview.NewTextView()), session: s,
	}
	return d, func() *inputHandler { return &inputHandler{inputHandlerDeps: *d, state: monitorRunning} }
}

func press(h *inputHandler, key tcell.Key, r rune) *tcell.EventKey {
	return h.handle(tcell.NewEventKey(key, r, tcell.ModNone))
}

// runNextUpdate runs one UI update posted by a session callback, as tview's
// input loop would.
func runNextUpdate(t *testing.T, s *uiSession) {
	t.Helper()
	recvWithin(t, s.updates, "a UI update to be posted")()
}

func TestStopWithAFullQueueStaysRunningAndTellsTheUser(t *testing.T) {
	d, build := newTestInputHandler(t)
	d.session.Stop() // a stopped session refuses work like a full queue
	h := build()

	press(h, tcell.KeyRune, 's')

	if h.state != monitorRunning {
		t.Fatalf("state = %d, want running after a refused stop", h.state)
	}
	if !strings.Contains(strings.Join(h.vs.errorLogs, "\n"), "Operation queue full") {
		t.Fatalf("log = %q, want a queue-full message", h.vs.errorLogs)
	}
}

func TestRestartFailureReturnsToStoppedAndLogsTheError(t *testing.T) {
	d, build := newTestInputHandler(t)
	d.onRestart = func() error { return errors.New("socket closed") }
	h := build()
	h.state = monitorStopped

	press(h, tcell.KeyRune, 'S')
	runNextUpdate(t, h.session)

	if h.state != monitorStopped {
		t.Fatalf("state = %d, want stopped", h.state)
	}
	if !strings.HasPrefix(h.footer.GetText(false), "Stopped.") {
		t.Fatalf("footer = %q, want the stopped hint", h.footer.GetText(false))
	}
	if !strings.Contains(strings.Join(h.vs.errorLogs, "\n"), "Restart failed: socket closed") {
		t.Fatalf("log = %q, want the restart error", h.vs.errorLogs)
	}
}

func TestRestartSuccessShowsTheRunningKeyHints(t *testing.T) {
	d, build := newTestInputHandler(t)
	d.onRestart = func() error { return nil }
	h := build()
	h.state = monitorStopped

	press(h, tcell.KeyRune, 'S')
	runNextUpdate(t, h.session)

	if h.state != monitorRunning {
		t.Fatalf("state = %d, want running", h.state)
	}
	if h.footer.GetText(false) != footerHelpText {
		t.Fatalf("footer = %q, want the running key hints", h.footer.GetText(false))
	}
}

func TestInputStateFollowsBrowserControlsWithoutOvertakingPendingOperations(t *testing.T) {
	actual := "stopped"
	h := &inputHandler{inputHandlerDeps: inputHandlerDeps{app: tview.NewApplication(), measurementState: func() string { return actual }}}
	h.handle(tcell.NewEventKey(tcell.KeyRune, 'x', tcell.ModNone))
	if h.state != monitorStopped {
		t.Fatal("browser stop did not reach keyboard state")
	}
	actual = "running"
	h.handle(tcell.NewEventKey(tcell.KeyRune, 'x', tcell.ModNone))
	if h.state != monitorRunning {
		t.Fatal("browser restart did not reach keyboard state")
	}
	h.state = monitorStopping
	h.handle(tcell.NewEventKey(tcell.KeyRune, 'x', tcell.ModNone))
	if h.state != monitorStopping {
		t.Fatal("external state overtook queued stop")
	}
}

func TestResetWithoutCallbackOnlyClearsViewState(t *testing.T) {
	target := stats.NewTargetStats("example.com")
	target.IncSent()
	setRouteHops(target, "192.0.2.1")
	before := target.GetView()
	tui := newTUI(RunOptions{Targets: []*stats.TargetStats{target}})
	tui.session = newUISession()
	defer func() { tui.session.Stop(); tui.session.Wait() }()
	tui.vs.appendLog("old log")
	tui.vs.lastPortStatuses["example.com:80"] = "Open"
	h := &inputHandler{inputHandlerDeps: tui.inputDeps(), state: monitorRunning}

	h.reset()
	finished := make(chan struct{})
	tui.session.Submit(func() { close(finished) })
	awaitSessionSignal(t, finished) // any reset work would run before this barrier

	if got := target.GetView(); got.Sent != before.Sent || len(got.MTRHops) != len(before.MTRHops) {
		t.Fatalf("reset without OnReset changed measurement statistics: sent=%d hops=%d", got.Sent, len(got.MTRHops))
	}
	if len(tui.vs.errorLogs) != 0 || tui.vs.errorView.GetText(false) != "" || len(tui.vs.lastPortStatuses) != 0 {
		t.Fatal("reset did not clear the view's log and status cache")
	}
}

func TestDeleteWithoutTargetCallbackKeepsTableFocus(t *testing.T) {
	tui := newTUI(RunOptions{Targets: []*stats.TargetStats{stats.NewTargetStats("example.com")}})
	tui.app.SetFocus(tui.table)
	h := &inputHandler{inputHandlerDeps: tui.inputDeps()}

	press(h, tcell.KeyRune, 'd')

	if page, _ := tui.pages.GetFrontPage(); page != "footer" || tui.app.GetFocus() != tui.table {
		t.Fatalf("delete without OnDeleteTarget opened a host prompt: page=%q", page)
	}
}

func TestReadOnlySessionRefusesMeasurementKeys(t *testing.T) {
	ui := newTUI(RunOptions{
		Targets: []*stats.TargetStats{stats.NewTargetStats("a")}, ReadOnly: "not with --from",
		OnStop: func() { t.Error("stopped") }, OnReset: func() { t.Error("reset") },
	})
	ui.session = newUISession()
	defer func() { ui.session.Stop(); ui.session.Wait() }()
	ui.buildLayout()
	ui.buildDialogs()
	input := newInputHandler(ui.inputDeps())
	for i, r := range "adsSR" {
		if got := ui.handleKey(tcell.NewEventKey(tcell.KeyRune, r, tcell.ModNone), input); got != nil {
			t.Errorf("%c was passed on", r)
		}
		if n := len(ui.vs.errorLogs); n != i+1 || !strings.Contains(ui.vs.errorLogs[i], "not with --from") {
			t.Fatalf("after %c the log is %q, want the reason added", r, ui.vs.errorLogs)
		}
	}
}
