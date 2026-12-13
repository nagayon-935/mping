package ui

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/gdamore/tcell/v2"
	"github.com/nagayon-935/mping/internal/stats"
)

// TestRunHostPrompts drives the add-host (a) prompt. The callback returns
// an error so the TUI does not reload, and the error must reach the Log pane.
//
// The abandon cases open a second prompt and submit a sentinel host. Callbacks
// run FIFO on one worker, so if the abandoned prompt had submitted anything
// it would arrive before the sentinel.
func TestRunHostPrompts(t *testing.T) {
	kinds := []struct {
		name   string
		key    rune
		prompt string
		wire   func(opts *RunOptions, callback func(host string) error)
	}{
		{"add", 'a', "Add host:", func(o *RunOptions, f func(string) error) { o.OnAddHost = f }},
	}
	abandons := []struct {
		name    string
		abandon func(h *tuiHarness)
	}{
		{"submitting an empty host", func(h *tuiHarness) { h.key(tcell.KeyEnter) }},
		{"pressing Escape after typing", func(h *tuiHarness) { h.typeText("8.8.8.8"); h.key(tcell.KeyEscape) }},
	}
	for _, kind := range kinds {
		start := func(t *testing.T) (*tuiHarness, chan string) {
			hosts := make(chan string, 4)
			opts := RunOptions{Targets: []*stats.TargetStats{stats.NewTargetStats("8.8.8.8")}}
			kind.wire(&opts, func(host string) error {
				hosts <- host
				return errors.New("test stop")
			})
			h := startTUI(t, opts, 120, 40)
			h.wait("Ping Monitor")
			return h, hosts
		}
		submit := func(h *tuiHarness, host string) {
			h.press(kind.key)
			h.wait(kind.prompt)
			h.typeText(host)
			h.key(tcell.KeyEnter)
		}

		t.Run(kind.name+" submits the typed host", func(t *testing.T) {
			h, hosts := start(t)
			submit(h, "1.2.3.4")
			if got := recvWithin(t, hosts, "the host callback"); got != "1.2.3.4" {
				t.Fatalf("callback host = %q, want %q", got, "1.2.3.4")
			}
			h.wait("host error: test stop")
			h.quit()
		})
		for _, a := range abandons {
			t.Run(kind.name+" ignores "+a.name, func(t *testing.T) {
				h, hosts := start(t)
				h.press(kind.key)
				h.wait(kind.prompt)
				a.abandon(h)
				submit(h, "1.2.3.4")
				if got := recvWithin(t, hosts, "the host callback"); got != "1.2.3.4" {
					t.Fatalf("first callback host = %q, want only the sentinel %q", got, "1.2.3.4")
				}
				h.quit()
			})
		}
	}
}

func TestDeleteConfirmationDoesNotReplaceDisappearingTarget(t *testing.T) {
	a, b := stats.NewTargetStats("same"), stats.NewTargetStats("same")
	type targetSet struct{ targets []*stats.TargetStats }
	var source atomic.Pointer[targetSet]
	source.Store(&targetSet{[]*stats.TargetStats{a, b}})
	refreshed := make(chan struct{})
	var once sync.Once
	deleted := make(chan uint64, 1)
	h := startTUI(t, RunOptions{
		Targets: []*stats.TargetStats{a, b},
		TargetSource: func() TargetSet {
			targets := source.Load().targets
			if len(targets) == 1 {
				once.Do(func() { close(refreshed) })
			}
			return TargetSet{Targets: targets}
		},
		OnDeleteTarget: func(id uint64) error { deleted <- id; return errors.New("selected target is no longer active") },
	}, 140, 45)
	h.wait("Ping Monitor")
	h.key(tcell.KeyDown)
	h.key(tcell.KeyEnter)
	h.wait("Host Details")
	h.press('d')
	h.wait("このホストを削除しますか？")
	source.Store(&targetSet{[]*stats.TargetStats{a}})
	b.RecordEvent("test", "removed elsewhere")
	recvWithin(t, refreshed, "the target list refresh")
	h.key(tcell.KeyRight)
	h.key(tcell.KeyEnter)
	if id := recvWithin(t, deleted, "the delete confirmation callback"); id != b.ID() {
		t.Fatal("confirmation substituted another target")
	}
	h.wait("Delete target: selected target is no longer active")
	h.wait("Ping Monitor")
	h.quit()
}

func TestLastTargetDeletionOffersQuitAndCanReturn(t *testing.T) {
	const lastDialog = "最後のホストです。"
	for _, details := range []bool{false, true} {
		t.Run(fmt.Sprintf("details=%t", details), func(t *testing.T) {
			target := stats.NewTargetStats("last.example")
			deleted := make(chan uint64, 1)
			h := startTUI(t, RunOptions{
				Targets:        []*stats.TargetStats{target},
				OnDeleteTarget: func(id uint64) error { deleted <- id; return nil },
			}, 140, 45)
			// waitView waits for a frame showing marker with the last-host
			// dialog open or closed, as asked.
			waitView := func(marker string, dialog bool) {
				t.Helper()
				h.waitFrame(fmt.Sprintf("%q (dialog=%t)", marker, dialog), func(f string) bool {
					return strings.Contains(f, marker) && strings.Contains(f, lastDialog) == dialog
				})
			}
			waitView("Ping Monitor", false)
			marker := "Ping Monitor"
			if details {
				h.key(tcell.KeyEnter)
				marker = "Host Details"
				waitView(marker, false)
			}
			for _, cancel := range []tcell.Key{tcell.KeyEnter, tcell.KeyEscape} {
				h.press('d')
				waitView("終了するには q キーを押してください。", true)
				h.press('d')
				h.key(cancel)
				waitView(marker, false)
				select {
				case <-deleted:
					t.Fatal("last target was deleted")
				default:
				}
			}
			h.press('d')
			waitView("終了するには q キーを押してください。", true)
			h.quit()
			select {
			case <-deleted:
				t.Fatal("quitting deleted the last measurement")
			default:
			}
			if target.GetView().Host != "last.example" {
				t.Fatal("last measurement was lost")
			}
		})
	}
}
