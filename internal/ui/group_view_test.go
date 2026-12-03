package ui

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/nagayon-935/mping/internal/stats"

	"github.com/rivo/tview"
)

// ── buildGroupRows ────────────────────────────────────────────────────────────

func TestBuildGroupRows_NoGroups(t *testing.T) {
	targets := []*stats.TargetStats{
		stats.NewTargetStats("a"),
		stats.NewTargetStats("b"),
	}
	rows := buildGroupRows(targets, nil)
	if len(rows) != 2 {
		t.Fatalf("want 2 rows, got %d", len(rows))
	}
	for i, r := range rows {
		if r.kind != groupRowUngrouped {
			t.Errorf("row %d: want groupRowUngrouped, got %v", i, r.kind)
		}
		if r.targetIdx != i {
			t.Errorf("row %d: want targetIdx=%d, got %d", i, i, r.targetIdx)
		}
		if r.groupIdx != -1 {
			t.Errorf("row %d: want groupIdx=-1, got %d", i, r.groupIdx)
		}
	}
}

func TestBuildGroupRows_UngroupedFirst(t *testing.T) {
	// targets: 0=ungrouped, 1+2=group G1
	targets := []*stats.TargetStats{
		stats.NewTargetStats("ungrouped"),
		stats.NewTargetStats("g1-a"),
		stats.NewTargetStats("g1-b"),
	}
	groups := []TargetGroup{{Name: "G1", Indices: []int{1, 2}}}
	rows := buildGroupRows(targets, groups)
	// expect: ungrouped(0), spacer, header(G1), subheader, target(1), target(2) = 6 rows
	if len(rows) != 6 {
		t.Fatalf("want 6 rows, got %d: %v", len(rows), rows)
	}
	if rows[0].kind != groupRowUngrouped || rows[0].targetIdx != 0 {
		t.Errorf("row0: want ungrouped target 0, got %+v", rows[0])
	}
	if rows[1].kind != groupRowSpacer {
		t.Errorf("row1: want spacer, got %+v", rows[1])
	}
	if rows[2].kind != groupRowHeader || rows[2].groupIdx != 0 || groups[rows[2].groupIdx].Name != "G1" {
		t.Errorf("row2: want header G1, got %+v", rows[2])
	}
	if rows[3].kind != groupRowSubHeader {
		t.Errorf("row3: want subheader, got %+v", rows[3])
	}
	if rows[4].kind != groupRowTarget || rows[4].targetIdx != 1 {
		t.Errorf("row4: want target 1, got %+v", rows[4])
	}
	if rows[5].kind != groupRowTarget || rows[5].targetIdx != 2 {
		t.Errorf("row5: want target 2, got %+v", rows[5])
	}
}

func TestBuildGroupRows_MultipleGroups(t *testing.T) {
	targets := []*stats.TargetStats{
		stats.NewTargetStats("g1-a"), // 0
		stats.NewTargetStats("g2-a"), // 1
	}
	groups := []TargetGroup{
		{Name: "G1", Indices: []int{0}},
		{Name: "G2", Indices: []int{1}},
	}
	rows := buildGroupRows(targets, groups)
	// expect: header(G1), subheader, target(0), spacer, header(G2), subheader, target(1) = 7
	// (no ungrouped targets, so no spacer precedes the first group's header)
	if len(rows) != 7 {
		t.Fatalf("want 7 rows, got %d", len(rows))
	}
	if rows[0].kind != groupRowHeader || rows[0].groupIdx != 0 || groups[rows[0].groupIdx].Name != "G1" {
		t.Errorf("row0: %+v", rows[0])
	}
	if rows[1].kind != groupRowSubHeader {
		t.Errorf("row1: want subheader, got %+v", rows[1])
	}
	if rows[2].kind != groupRowTarget || rows[2].targetIdx != 0 {
		t.Errorf("row2: %+v", rows[2])
	}
	if rows[3].kind != groupRowSpacer {
		t.Errorf("row3: want spacer, got %+v", rows[3])
	}
	if rows[4].kind != groupRowHeader || rows[4].groupIdx != 1 || groups[rows[4].groupIdx].Name != "G2" {
		t.Errorf("row4: %+v", rows[4])
	}
	if rows[5].kind != groupRowSubHeader {
		t.Errorf("row5: want subheader, got %+v", rows[5])
	}
	if rows[6].kind != groupRowTarget || rows[6].targetIdx != 1 {
		t.Errorf("row6: %+v", rows[6])
	}
}

func TestBuildGroupRows_HeaderGroupIdxSet(t *testing.T) {
	targets := []*stats.TargetStats{
		stats.NewTargetStats("h"),
	}
	groups := []TargetGroup{{Name: "G1", Indices: []int{0}}}
	rows := buildGroupRows(targets, groups)
	for _, r := range rows {
		if r.groupIdx < 0 {
			continue
		}
		if r.groupIdx != 0 {
			t.Errorf("all grouped rows should have groupIdx=0, got %d", r.groupIdx)
		}
	}
}

// TestTableRendererUpdate_GroupHeaderRendersEvenWhenMembersOffWindow guards
// windowed rendering's group-rendering risk: the visible row window is computed by
// table-row index (into groupRowMap), not target index, so a group header
// that falls inside the window must render even when most of that group's
// members fall outside it.
func TestTableRendererUpdate_GroupHeaderRendersEvenWhenMembersOffWindow(t *testing.T) {
	const perGroup = 20
	const numGroups = 3
	targets := make([]*stats.TargetStats, perGroup*numGroups)
	for i := range targets {
		targets[i] = stats.NewTargetStats(fmt.Sprintf("host%03d", i))
		targets[i].SetIP("10.0.0.1")
		targets[i].IncSent()
		targets[i].OnSuccess(10*time.Millisecond, 64)
	}
	groups := make([]TargetGroup, numGroups)
	for g := range numGroups {
		indices := make([]int, perGroup)
		for i := range indices {
			indices[i] = g*perGroup + i
		}
		groups[g] = TargetGroup{Name: fmt.Sprintf("Group%d", g), Indices: indices}
	}

	table := tview.NewTable().SetBorders(true).SetSelectable(false, false).SetFixed(1, 1)
	tablePane := tview.NewFlex().SetDirection(tview.FlexRow).AddItem(table, 0, 1, true)
	tablePane.SetBorder(true)
	tablePane.SetRect(0, 0, 200, 12) // inner height 10: the minimum visible window
	vs := newViewState(tview.NewTextView())
	tr := newTableRenderer(targets, sourceIPs{v4: "10.0.0.1"}, 56, columnOptions{}, groups, table, tablePane, nil, vs)

	// groupRowMap layout (no ungrouped targets, each group section is now
	// header + repeated column subheader + members, joined by spacer rows):
	//   rowIdx 0:      header G0
	//   rowIdx 1:      subheader G0
	//   rowIdx 2-21:   20 members of G0
	//   rowIdx 22:     spacer
	//   rowIdx 23:     header G1
	//   rowIdx 24:     subheader G1
	//   rowIdx 25-44:  20 members of G1
	//   rowIdx 45:     spacer
	//   rowIdx 46:     header G2
	//   rowIdx 47:     subheader G2
	//   rowIdx 48-67:  20 members of G2
	// Scrolling to rowIdx 23 centers the window on the G1 header while most
	// of G1's members (rowIdx 25-44) fall at or past the window's far edge.
	tr.table.SetOffset(23, 0)
	tr.update()

	headerTableRow := 24 // rowIdx 23 -> table row rowIdx+1
	// Look for the label across the banner cells.
	var got string
	for c := range tr.table.GetColumnCount() {
		got += tr.table.GetCell(headerTableRow, c).Text
	}
	if !strings.Contains(got, "▸ Group1  (20 hosts)") {
		t.Fatalf("group header row %d = %q, want the Group1 label", headerTableRow, got)
	}

	// G1's last member is rowIdx 44 -> table row 45, well past the window
	// end (23+tableMinVisibleRows+1+rowRenderMargin = 23+10+1+5 = 39) and should
	// be empty.
	farRow := 45
	if got := tr.table.GetCell(farRow, 0).Text; got != "" {
		t.Errorf("G1's last member (table row %d, outside window) expected empty cell, got %q", farRow, got)
	}
}

func TestGroupStatusSummary(t *testing.T) {
	for _, tt := range []struct {
		name, want string
		levels     []stats.Level
	}{
		{"healthy", " · ○ all OK", []stats.Level{stats.LevelOK, stats.LevelOK}},
		{"mixed", " · × 1 · △ 2 · – 1 · ◼ 1", []stats.Level{stats.LevelOK, levelStopped, stats.LevelWarn, stats.LevelPending, stats.LevelWarn, stats.LevelCrit}},
		{"stopped only", " · ◼ 1", []stats.Level{levelStopped}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			group := TargetGroup{Name: "internet"}
			rows := make([]columnRowContext, len(tt.levels))
			for i, level := range tt.levels {
				group.Indices = append(group.Indices, i)
				if level == levelStopped {
					rows[i].view.MeasurementState = "finished"
					level = stats.LevelCrit
				}
				rows[i].view.Health.Status = string(level)
			}
			total, summary := groupStatusSummary(group, rows)
			var text strings.Builder
			for _, part := range summary {
				text.WriteString(part.text)
			}
			if total != len(rows) || text.String() != tt.want {
				t.Errorf("group summary = %d %q, want %d %q", total, text.String(), len(rows), tt.want)
			}
		})
	}
}
