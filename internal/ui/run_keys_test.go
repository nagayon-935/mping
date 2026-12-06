package ui

import (
	"fmt"
	"regexp"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nagayon-935/mping/internal/stats"

	"github.com/gdamore/tcell/v2"
)

// TestRunKeyboardStop presses s and expects the stopped footer. A second s
// must be ignored: the R pressed after it runs on the same FIFO worker, so
// when its callback fires any stop wrongly queued by the second s has
// already been counted.
func TestRunKeyboardStop(t *testing.T) {
	tests := []struct {
		name   string
		onStop bool
	}{
		{"calls OnStop once", true},
		{"works without an OnStop callback", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stops atomic.Int32
			reset := make(chan struct{}, 1)
			opts := RunOptions{
				Targets: []*stats.TargetStats{stats.NewTargetStats("example.com")},
				OnReset: func() { reset <- struct{}{} },
			}
			if tt.onStop {
				opts.OnStop = func() { stops.Add(1) }
			}
			h := startTUI(t, opts, 200, 50)
			h.wait("Ping Monitor")
			h.press('s')
			h.wait("Stopped. Press 'S' to restart")
			h.press('s') // already stopped: ignored
			h.press('R')
			recvWithin(t, reset, "the reset callback")
			if want := map[bool]int32{true: 1, false: 0}[tt.onStop]; stops.Load() != want {
				t.Errorf("OnStop called %d times, want %d", stops.Load(), want)
			}
			h.quit()
		})
	}
}

// TestRunKeyboardRestart stops and then restarts measuring: OnRestart runs
// and the footer returns to the running key hints.
func TestRunKeyboardRestart(t *testing.T) {
	restarted := make(chan struct{}, 1)
	h := startTUI(t, RunOptions{
		Targets:   []*stats.TargetStats{stats.NewTargetStats("example.com")},
		OnStop:    func() {},
		OnRestart: func() error { restarted <- struct{}{}; return nil },
	}, 200, 50)
	h.wait("Ping Monitor")
	h.press('s')
	h.wait("Stopped. Press 'S' to restart")
	h.press('S')
	recvWithin(t, restarted, "the restart callback")
	h.waitWithout(footerHelpText, "Stopped.")
	h.quit()
}

// TestRunKeyboardReset presses R and delegates the statistics and monitor
// reset to OnReset, on the same FIFO worker as stop and restart.
func TestRunKeyboardReset(t *testing.T) {
	target := stats.NewTargetStats("example.com")
	target.SetIP("127.0.0.1")
	target.IncSent()
	target.OnSuccess(10*time.Millisecond, 64)
	target.MTR().EnsureLen(2)
	target.MTR().RecordReply(1, "10.0.0.1", stats.HopAnnotation{}, 5*time.Millisecond)
	target.SetPortResults([]*stats.PortCheckResult{portResult(80, "tcp", "Open")})
	if len(target.MTR().View()) == 0 {
		t.Fatal("fixture did not record any hops")
	}

	resets := make(chan string, 2)
	h := startTUI(t, RunOptions{
		Targets:     []*stats.TargetStats{target},
		Route:       RouteMonitor,
		PortEnabled: true,
		OnReset: func() {
			target.Reset()
			resets <- "route"
			resets <- "port"
		},
	}, 200, 50)
	h.wait("Ping Monitor")
	h.press('R')
	for _, want := range []string{"route", "port"} {
		if got := recvWithin(t, resets, "monitor reset "+want); got != want {
			t.Fatalf("monitor reset %q, want %q", got, want)
		}
	}
	if v := target.GetView(); v.Sent != 0 || v.Recv != 0 {
		t.Errorf("counters not cleared after R: sent=%d recv=%d", v.Sent, v.Recv)
	}
	if hops := target.MTR().View(); len(hops) != 0 {
		t.Errorf("MTR hop stats not cleared after R: got %d hops", len(hops))
	}
	h.quit()
}

// TestRunKeyboardScroll moves the selection with the arrow and page keys.
func TestRunKeyboardScroll(t *testing.T) {
	t.Run("a single target has nothing to scroll", func(t *testing.T) {
		target := stats.NewTargetStats("example.com")
		target.SetIP("1.1.1.1")
		h := startTUI(t, RunOptions{Targets: []*stats.TargetStats{target}, SourceIPv4: "10.0.0.1"}, 200, 50)
		h.wait("example.com")
		for _, k := range []tcell.Key{tcell.KeyDown, tcell.KeyUp, tcell.KeyPgDn, tcell.KeyPgUp} {
			h.key(k)
		}
		h.wait("example.com")
		h.quit()
	})

	// With far more targets than rows, only a window of rows is rendered.
	// Paging to the bottom must bring the last host into view and paging
	// back must restore the first, and neither may crash or hang the app.
	//
	// Every key redraws the whole screen, which costs tens of milliseconds
	// under -race. A short screen and three pages of targets keep the queued
	// redraws well inside testTimeout even on a loaded machine; more targets
	// or rows would only repeat the same paging.
	t.Run("many targets scroll to the bottom and back", func(t *testing.T) {
		const numTargets = 3 * tableMinVisibleRows
		targets := make([]*stats.TargetStats, numTargets)
		for i := range targets {
			targets[i] = stats.NewTargetStats(fmt.Sprintf("host%03d", i))
			targets[i].SetIP("10.0.0.1")
			targets[i].IncSent()
			targets[i].OnSuccess(10*time.Millisecond, 64)
		}
		h := startTUI(t, RunOptions{Targets: targets}, 200, 24)
		first, last := "host000", fmt.Sprintf("host%03d", numTargets-1)
		frame := h.wait(first + " (")
		if requireAll(last)(frame) {
			t.Fatalf("last host visible before scrolling:\n%s", frame)
		}
		// A page is the number of rows the pane shows.
		pages := numTargets/len(regexp.MustCompile(`host\d{3} \(`).FindAllString(frame, -1)) + 2
		for range pages {
			h.key(tcell.KeyPgDn)
		}
		h.wait(last)
		for range pages {
			h.key(tcell.KeyPgUp)
		}
		h.waitWithout(first, last)
		h.quit()
	})

	// A pane shorter than tableMinVisibleRows must page by the rows it
	// actually shows: a larger step would jump past hosts that never appear.
	t.Run("paging a short pane never skips a host", func(t *testing.T) {
		const numTargets = 2 * tableMinVisibleRows
		targets := make([]*stats.TargetStats, numTargets)
		for i := range targets {
			targets[i] = stats.NewTargetStats(fmt.Sprintf("host%03d", i))
			targets[i].SetIP("10.0.0.1")
		}
		h := startTUI(t, RunOptions{Targets: targets}, 160, 24)
		rowRe := regexp.MustCompile(`host(\d{3}) \(`)
		rows := func(frame string) []int {
			var got []int
			for _, m := range rowRe.FindAllStringSubmatch(frame, -1) {
				n, _ := strconv.Atoi(m[1])
				got = append(got, n)
			}
			return got
		}
		shown := rows(h.wait("host000 ("))
		if len(shown) == 0 || len(shown) >= tableMinVisibleRows {
			t.Fatalf("pane shows %d rows, want 1..%d for this test", len(shown), tableMinVisibleRows-1)
		}
		for shown[len(shown)-1] < numTargets-1 {
			prev := shown
			h.key(tcell.KeyPgDn)
			shown = rows(h.waitFrame("the table to page down", func(f string) bool {
				r := rows(f)
				return len(r) > 0 && r[len(r)-1] > prev[len(prev)-1]
			}))
			if shown[0] > prev[len(prev)-1]+1 {
				t.Fatalf("PgDn jumped from rows %d..%d to %d..%d, skipping hosts", prev[0], prev[len(prev)-1], shown[0], shown[len(shown)-1])
			}
		}
		h.quit()
	})
}

// TestRunPaneControls checks that Tab, f and z reach the pane controls
// through Run: Tab moves focus to the next pane, which is what f then folds,
// and z maximizes the focused pane until Escape restores the layout.
func TestRunPaneControls(t *testing.T) {
	target := stats.NewTargetStats("example.com")
	target.SetIP("127.0.0.1")
	setRouteHops(target, "10.0.0.1", "1.1.1.1")
	target.SetPortResults([]*stats.PortCheckResult{portResult(443, "tcp", "Open")})
	h := startTUI(t, RunOptions{Targets: []*stats.TargetStats{target}, Route: RoutePath, PortEnabled: true}, 200, 50)
	h.wait("Port Monitor")

	h.key(tcell.KeyTab) // Ping Monitor -> Traceroute Monitor
	h.press('f')
	folded := h.wait("(f: Expand, z: Maximize)")
	if !requireAll("Traceroute Monitor", "Port Monitor")(folded) {
		t.Fatalf("expected only the Traceroute Monitor folded:\n%s", folded)
	}
	h.press('f')
	h.waitWithout("Traceroute Monitor", "(f: Expand")

	h.press('z')
	maximized := h.waitFrame("the Traceroute Monitor alone", func(f string) bool {
		return requireAll("Traceroute Monitor")(f) && !requireAll("Port Monitor")(f)
	})
	if requireAll("Ping Monitor")(maximized) {
		t.Errorf("maximized pane should hide the Ping Monitor:\n%s", maximized)
	}
	h.key(tcell.KeyEscape)
	h.waitFrame("the full layout", requireAll("Ping Monitor", "Traceroute Monitor", "Port Monitor"))
	h.quit()
}
