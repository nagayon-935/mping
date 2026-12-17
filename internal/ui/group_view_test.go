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

func TestBuildGroupRows_Layout(t *testing.T) {
	// Each wantRow checks: header -> groupIdx and group name; ungrouped/target
	// -> targetIdx; subheader/spacer -> kind only.
	type wantRow struct {
		kind      groupTableRowKind
		groupIdx  int
		groupName string
		targetIdx int
	}
	tests := []struct {
		name    string
		targets []string
		groups  []TargetGroup
		want    []wantRow
	}{
		{
			// targets: 0=ungrouped, 1+2=group G1
			// expect: ungrouped(0), spacer, header(G1), subheader, target(1), target(2)
			name:    "ungrouped targets come first",
			targets: []string{"ungrouped", "g1-a", "g1-b"},
			groups:  []TargetGroup{{Name: "G1", Indices: []int{1, 2}}},
			want: []wantRow{
				{kind: groupRowUngrouped, targetIdx: 0},
				{kind: groupRowSpacer},
				{kind: groupRowHeader, groupIdx: 0, groupName: "G1"},
				{kind: groupRowSubHeader},
				{kind: groupRowTarget, targetIdx: 1},
				{kind: groupRowTarget, targetIdx: 2},
			},
		},
		{
			// expect: header(G1), subheader, target(0), spacer, header(G2), subheader, target(1)
			// (no ungrouped targets, so no spacer precedes the first group's header)
			name:    "multiple groups are separated by a spacer",
			targets: []string{"g1-a", "g2-a"},
			groups: []TargetGroup{
				{Name: "G1", Indices: []int{0}},
				{Name: "G2", Indices: []int{1}},
			},
			want: []wantRow{
				{kind: groupRowHeader, groupIdx: 0, groupName: "G1"},
				{kind: groupRowSubHeader},
				{kind: groupRowTarget, targetIdx: 0},
				{kind: groupRowSpacer},
				{kind: groupRowHeader, groupIdx: 1, groupName: "G2"},
				{kind: groupRowSubHeader},
				{kind: groupRowTarget, targetIdx: 1},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			targets := make([]*stats.TargetStats, len(tt.targets))
			for i, host := range tt.targets {
				targets[i] = stats.NewTargetStats(host)
			}

			rows := buildGroupRows(targets, tt.groups)

			if len(rows) != len(tt.want) {
				t.Fatalf("want %d rows, got %d: %v", len(tt.want), len(rows), rows)
			}
			for i, w := range tt.want {
				r := rows[i]
				if r.kind != w.kind {
					t.Errorf("row%d: want kind %v, got %+v", i, w.kind, r)
					continue
				}
				switch w.kind {
				case groupRowHeader:
					if r.groupIdx != w.groupIdx || tt.groups[r.groupIdx].Name != w.groupName {
						t.Errorf("row%d: want header %s (group %d), got %+v", i, w.groupName, w.groupIdx, r)
					}
				case groupRowUngrouped, groupRowTarget:
					if r.targetIdx != w.targetIdx {
						t.Errorf("row%d: want target %d, got %+v", i, w.targetIdx, r)
					}
				}
			}
		})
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

// The last judgments of targets whose probe is not connected must not be
// counted, or a lost site would still read "all OK".
func TestGroupBannerShowsTheProbeState(t *testing.T) {
	seen := time.Date(2026, 1, 2, 3, 4, 5, 0, time.Local)
	for _, tt := range []struct {
		name  string
		probe ProbeStatus
		want  string
	}{
		{"connected", ProbeStatus{State: ProbeConnected}, " · ○ all OK"},
		{"connecting", ProbeStatus{State: stats.StateConnecting}, " · – connecting"},
		{"disconnected", ProbeStatus{State: stats.StateDisconnected, LastSeen: seen}, " · ◼ disconnected · last 03:04:05"},
		{"never connected", ProbeStatus{State: stats.StateDisconnected}, " · ◼ disconnected"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rows := make([]columnRowContext, 1)
			rows[0].view.Health.Status = string(stats.LevelOK)
			total, summary := groupStatusSummary(TargetGroup{Name: "tokyo", Indices: []int{0}, Probe: &tt.probe}, rows)
			var text strings.Builder
			for _, part := range summary {
				text.WriteString(part.text)
			}
			if total != 1 || text.String() != tt.want {
				t.Errorf("banner = %d %q, want 1 %q", total, text.String(), tt.want)
			}
		})
	}
}

func TestRemoteRowsShowTheProbesOwnView(t *testing.T) {
	target := stats.NewTargetStats("a.example" + ProbeSuffix("tokyo"))
	target.SetProbe("tokyo")
	target.SetMeasurementState(stats.StateDisconnected)
	sources := sourceIPs{v4: "192.0.2.1", lookup: func(string) string { return "192.0.2.2" }}

	v := target.GetView()
	if got := hostInGroup(v); got != "a.example" {
		t.Errorf("label below the banner = %q, want it without the probe", got)
	}
	if got := sources.forView(v); got != "–" {
		t.Errorf("source before it is known = %q, want this host's hint left out", got)
	}
	target.SetMetadataAt(stats.TargetMetadata{SourceIP: "198.51.100.7"}, time.Now())
	if got := sources.forView(target.GetView()); got != "198.51.100.7" {
		t.Errorf("source = %q, want the probe's", got)
	}
	if got := targetStatusLevel(v); got != levelStopped {
		t.Errorf("status level = %q, want stopped", got)
	}
	if got := graphLabel(v); got != "a.example @tokyo (disconnected, not updating)" {
		t.Errorf("graph label = %q", got)
	}
}

// The columns are as wide as their data, and none needs to have room for the
// state next to the group's name.
func TestProbeStateIsShownWhateverTheColumnWidths(t *testing.T) {
	probe := &ProbeStatus{State: stats.StateDisconnected, LastSeen: time.Date(2026, 1, 2, 3, 4, 5, 0, time.Local)}
	for _, tt := range []struct {
		name   string
		widths []int
		want   []string
	}{
		{"label in the second last column", []int{14, 12, 8, 18, 18, 22, 17}, []string{"nag-nuc", "◼ disconnected", "last 03:04:05"}},
		{"label first", []int{26, 12, 20, 18}, []string{"nag-nuc", "◼ disconnected", "last 03:04:05"}},
		{"no room for the word", []int{10, 10, 24}, []string{"◼ nag-nuc"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			table := tview.NewTable()
			setGroupHeaderRow(table, 0, tt.widths, TargetGroup{Name: "nag-nuc", Indices: []int{0, 1}, Probe: probe}, make([]columnRowContext, 2))
			var banner strings.Builder
			for c, w := range tt.widths {
				text := table.GetCell(0, c).Text
				if got := tview.TaggedStringWidth(text); got != w {
					t.Errorf("cell %d is %d wide, want %d", c, got, w)
				}
				banner.WriteString(text)
			}
			for _, want := range tt.want {
				if !strings.Contains(banner.String(), want) {
					t.Errorf("banner %q lacks %q", banner.String(), want)
				}
			}
		})
	}
}
