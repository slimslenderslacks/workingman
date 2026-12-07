package tui

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"

	"github.com/slimslenderslacks/work/internal/task"
)

func plainLines(lines []string) []string {
	out := make([]string, len(lines))
	for i, l := range lines {
		out[i] = ansi.Strip(l)
	}
	return out
}

// The tree draws every task of the project, not just the selection's
// connected component: an isolated task with no edges is its own root.
func TestTaskDepTreeShowsWholeGraphIncludingIsolatedTasks(t *testing.T) {
	tasks := []TaskView{
		{Name: "alpha", Path: "/t/alpha.yaml", Status: task.StatusCommitted},
		{Name: "beta", Path: "/t/beta.yaml", Status: task.StatusReady, DependsOn: []string{"alpha"}},
		{Name: "loner", Path: "/t/loner.yaml", Status: task.StatusReady},
	}
	// The isolated task is selected: the old tree drew nothing for it.
	got := plainLines(taskDepTree(tasks, "/t/loner.yaml", "", 200, 20))
	want := []string{
		"├── ✓ alpha",
		"│   └── ○ beta · builds on",
		"└── ○ loner",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("tree =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// The tree gets half the pane's data rows, rounded down; the table keeps the
// rest (never less than one row) so the task list itself stays scrollable.
func TestTaskTreeMaxLinesLeavesTheTableHalfThePane(t *testing.T) {
	for _, h := range []int{0, 3, 4, 5, 10, 40} {
		want := listMaxRows(h) / 2
		if got := taskTreeMaxLines(h); got != want {
			t.Errorf("taskTreeMaxLines(%d) = %d, want %d", h, got, want)
		}
		if h > listPaneChromeRows && listMaxRows(h)-taskTreeMaxLines(h) < 1 {
			t.Errorf("taskTreeMaxLines(%d) leaves no table row", h)
		}
	}

	const n = 12
	tasks := make([]TaskView, n)
	for i := range tasks {
		tasks[i] = TaskView{Name: fmt.Sprintf("t%02d", i), Path: fmt.Sprintf("/t/%02d.yaml", i), Status: task.StatusReady}
		if i > 0 {
			tasks[i].DependsOn = []string{tasks[i-1].Name}
		}
	}
	if got := taskDepTree(tasks, "", "", 200, 20); len(got) != n {
		t.Errorf("12-task chain with room for 20 lines drew %d lines, want %d (no 6-line cap)", len(got), n)
	}
	// Short of room with nothing selected, the window pins to the top and
	// the last line becomes "… N more"; the count still matches maxLines.
	got := plainLines(taskDepTree(tasks, "", "", 200, 5))
	if len(got) != 5 || got[4] != "… 8 more" {
		t.Errorf("tree capped at 5 = %q, want 5 lines ending in \"… 8 more\"", got)
	}
}

// A tree taller than its budget is windowed around the selected task, so the
// selection's line is always drawn and markers stand in for both cut ends.
func TestTaskDepTreeWindowFollowsSelection(t *testing.T) {
	const n = 20
	tasks := make([]TaskView, n)
	for i := range tasks {
		tasks[i] = TaskView{Name: fmt.Sprintf("t%02d", i), Path: fmt.Sprintf("/t/%02d.yaml", i), Status: task.StatusReady}
	}
	for _, sel := range []int{0, 1, 5, 10, 18, 19} {
		got := plainLines(taskDepTree(tasks, tasks[sel].Path, "", 200, 5))
		if len(got) != 5 {
			t.Fatalf("sel %d: tree drew %d lines, want 5", sel, len(got))
		}
		if !strings.Contains(strings.Join(got, "\n"), tasks[sel].Name) {
			t.Errorf("sel %d: selected task's line missing from %q", sel, got)
		}
	}
	mid := plainLines(taskDepTree(tasks, tasks[10].Path, "", 200, 5))
	// centerWindow(20, 10, 5) = [8, 13): lines 8 and 12 become the markers.
	want := []string{"… 9 more above", "├── ○ t09", "├── ○ t10", "├── ○ t11", "… 8 more"}
	if strings.Join(mid, "\n") != strings.Join(want, "\n") {
		t.Errorf("sel 10 tree = %q, want %q", mid, want)
	}
	last := plainLines(taskDepTree(tasks, tasks[19].Path, "", 200, 5))
	if last[0] != "… 16 more above" || !strings.Contains(last[4], "t19") {
		t.Errorf("sel 19 tree = %q, want a top marker and t19 last", last)
	}
}

// renderTasks keeps the table at least half the pane whatever the tree's
// size, so a long project's rows are still there to scroll through.
func TestRenderTasksTallTreeKeepsTableRows(t *testing.T) {
	const n = 30
	tasks := make([]TaskView, n)
	for i := range tasks {
		tasks[i] = TaskView{Name: fmt.Sprintf("task-%02d", i), Path: fmt.Sprintf("/p/tasks/%02d.yaml", i), Status: task.StatusReady}
	}
	m := newModel(nil, nil, &fakeAttacher{})
	m.width = 120
	m.projects = []ProjectView{{Name: "p", Path: "/p", Status: "working", Tasks: tasks}}
	m.projSel = "/p"
	m.taskSel = tasks[20].Path

	out := ansi.Strip(m.renderTasks(m.width, 20))
	table := taskTableSection(out)
	if table == "" {
		t.Fatalf("column header missing; got:\n%s", out)
	}
	if !strings.Contains(table, "task-20") {
		t.Errorf("selected row should stay visible below a tall tree; got:\n%s", out)
	}
	// 20 rows - 2 border - 1 header = 17 data rows: 8 tree lines, 9 table rows.
	if rows := strings.Count(table, "task-"); rows != 9 {
		t.Errorf("table shows %d rows, want 9; got:\n%s", rows, out)
	}
	if !strings.Contains(out, "… 17 more above") || !strings.Contains(out, "… 7 more") {
		t.Errorf("tree should be windowed around task-20 with markers on both ends; got:\n%s", out)
	}

	out = ansi.Strip(m.renderTasks(m.width, 70))
	if strings.Contains(out, "more") {
		t.Errorf("a 70-row pane fits all 30 tree lines; got:\n%s", out)
	}
}

// A recorded depends_on_reasons entry is drawn on the edge after the name,
// truncated to the pane width.
func TestTaskDepTreeShowsRecordedReason(t *testing.T) {
	tasks := []TaskView{
		{Name: "tui-task-viewer", Path: "/t/a.yaml", Status: task.StatusCommitted},
		{Name: "tui-task-viewer-docs", Path: "/t/b.yaml", Status: task.StatusReady,
			DependsOn:        []string{"tui-task-viewer"},
			DependsOnReasons: map[string]string{"tui-task-viewer": "documents the viewer's keys"}},
	}
	got := plainLines(taskDepTree(tasks, "", "", 200, 10))
	if want := "    └── ○ tui-task-viewer-docs · documents the viewer's keys"; got[1] != want {
		t.Errorf("edge line = %q, want %q", got[1], want)
	}

	narrow := plainLines(taskDepTree(tasks, "", "", 40, 10))
	if w := len([]rune(narrow[1])); w > 40 {
		t.Errorf("edge line %q is %d wide, want <= 40", narrow[1], w)
	}
	if !strings.HasPrefix(narrow[1], "    └── ○ tui-task-viewer-docs · doc") || !strings.HasSuffix(narrow[1], "…") {
		t.Errorf("narrow edge line = %q, want the reason truncated with an ellipsis", narrow[1])
	}
}

// With no recorded reason, the edge says what the two tasks share, else
// "builds on".
func TestTaskDepTreeDerivedReason(t *testing.T) {
	tasks := []TaskView{
		{Name: "base", Path: "/t/base.yaml", Status: task.StatusCommitted,
			Touches: []string{"repo/internal/tui/**", "repo/go.mod"}, Areas: []string{"go-deps"}},
		{Name: "shared", Path: "/t/shared.yaml", Status: task.StatusReady, DependsOn: []string{"base"},
			Touches: []string{"repo/internal/tui/**"}, Areas: []string{"go-deps"}},
		{Name: "nested", Path: "/t/nested.yaml", Status: task.StatusReady, DependsOn: []string{"base"},
			Touches: []string{"repo/internal/tui/tui.go"}},
		{Name: "plain", Path: "/t/plain.yaml", Status: task.StatusReady, DependsOn: []string{"base"},
			Touches: []string{"repo/docs/**"}},
	}
	got := plainLines(taskDepTree(tasks, "", "", 200, 10))
	want := []string{
		"└── ✓ base",
		"    ├── ○ shared · shares area:go-deps, repo/internal/tui/**",
		"    ├── ○ nested · shares repo/internal/tui/tui.go & repo/internal/tui/**",
		"    └── ○ plain · builds on",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("tree =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// A ready task held back behind an in-flight task it overlaps carries a
// "deferred: overlaps …" note naming that task and what they share.
func TestTaskDepTreeDeferredOverlapNote(t *testing.T) {
	dir := t.TempDir()
	tasksDir := filepath.Join(dir, "tasks")
	if err := os.MkdirAll(tasksDir, 0o755); err != nil {
		t.Fatal(err)
	}
	tui := []string{"workingman/internal/tui/**"}
	docs := []string{"workingman/docs/**"}
	for _, tk := range []*task.Task{
		{Name: "readme-quick-start-rewrite", Status: task.StatusRunning, Touches: &tui},
		{Name: "tui-graph", Status: task.StatusReady, Touches: &tui},
		{Name: "docs-only", Status: task.StatusReady, Touches: &docs},
	} {
		if err := task.Save(filepath.Join(tasksDir, tk.Name+".yaml"), tk); err != nil {
			t.Fatal(err)
		}
	}
	_, views, _ := tasksFor(tasksDir)
	byName := viewsByName(views)
	if got := byName["tui-graph"].DeferredBehind; len(got) != 1 ||
		got[0] != (TaskOverlap{Behind: "readme-quick-start-rewrite", Reason: "workingman/internal/tui/**"}) {
		t.Errorf("tui-graph DeferredBehind = %+v", got)
	}
	if got := byName["docs-only"].DeferredBehind; got != nil {
		t.Errorf("docs-only overlaps nothing in flight, DeferredBehind = %+v", got)
	}

	var line string
	for _, l := range plainLines(taskDepTree(views, "", "", 200, 10)) {
		if strings.Contains(l, "tui-graph") {
			line = l
		}
	}
	if want := "· deferred: overlaps readme-quick-start-rewrite (workingman/internal/tui/**)"; !strings.HasSuffix(line, want) {
		t.Errorf("tui-graph tree line = %q, want suffix %q", line, want)
	}
}

// tasksFor carries depends_on_reasons and areas into the view, and
// projectViewEqual notices when they change so live refresh redraws.
func TestTasksForCarriesReasonsAndEqualityNoticesThem(t *testing.T) {
	dir := t.TempDir()
	if err := task.Save(filepath.Join(dir, "a.yaml"), &task.Task{Name: "a", Status: task.StatusCommitted}); err != nil {
		t.Fatal(err)
	}
	if err := task.Save(filepath.Join(dir, "b.yaml"), &task.Task{Name: "b", Status: task.StatusReady,
		DependsOn: []string{"a"}, DependsOnReasons: map[string]string{"a": "uses a's API"}, Areas: []string{"go-deps"}}); err != nil {
		t.Fatal(err)
	}
	_, views, _ := tasksFor(dir)
	b := viewsByName(views)["b"]
	if b.DependsOnReasons["a"] != "uses a's API" {
		t.Errorf("DependsOnReasons = %v", b.DependsOnReasons)
	}
	if len(b.Areas) != 1 || b.Areas[0] != "go-deps" {
		t.Errorf("Areas = %v", b.Areas)
	}

	changed := b
	changed.DependsOnReasons = map[string]string{"a": "something else"}
	if taskViewEqual(b, changed) {
		t.Error("taskViewEqual ignores a changed depends_on_reasons entry")
	}
	changed = b
	changed.DeferredBehind = []TaskOverlap{{Behind: "x", Reason: "exclusive"}}
	if taskViewEqual(b, changed) {
		t.Error("taskViewEqual ignores a changed DeferredBehind")
	}
	if !taskViewEqual(b, b) {
		t.Error("taskViewEqual(b, b) = false")
	}
}

// Clicking a table row below a tall tree still selects the row under the
// pointer: handleCenterClick and renderTasks agree on the tree's height.
func TestMouseClickBelowTallTreeSelectsRow(t *testing.T) {
	root := t.TempDir()
	pDir := filepath.Join(root, "proj")
	if err := os.MkdirAll(filepath.Join(pDir, "tasks"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pDir, "project.yaml"),
		[]byte("description: d\nbranch: b\nstatus: working\nupdated_by: agent\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	const n = 10
	for i := 0; i < n; i++ {
		if err := task.Save(filepath.Join(pDir, "tasks", fmt.Sprintf("t%02d.yaml", i)),
			&task.Task{Name: fmt.Sprintf("t%02d", i), Status: task.StatusReady}); err != nil {
			t.Fatal(err)
		}
	}
	m := newModel(nil, make(<-chan []SessionView), &fakeAttacher{})
	sized, _ := m.Update(tea.WindowSizeMsg{Width: 160, Height: 60})
	m = sized.(model)
	views, err := ScanProjects([]string{root})
	if err != nil {
		t.Fatal(err)
	}
	step, _ := m.Update(projectsMsg{views: views})
	m = step.(model)

	tasks := m.selectedProjectTasks()
	l := m.computeLayout()
	treeRows := len(taskDepTree(tasks, m.taskSel, "", 0, taskTreeMaxLines(l.tasksH)))
	if treeRows <= 6 {
		t.Fatalf("want a tree taller than the old 6-line cap for this test, got %d lines (tasksH %d)", treeRows, l.tasksH)
	}

	// Find the row the renderer actually drew for the third visible task, and
	// click exactly there.
	pane := strings.Split(ansi.Strip(m.renderTasks(l.centerW, l.tasksH)), "\n")
	start, end := centerWindow(len(tasks), taskIndex(tasks, m.taskSel), listMaxRows(l.tasksH)-treeRows)
	if end-start < 3 {
		t.Fatalf("want at least 3 visible rows, got %d", end-start)
	}
	target := tasks[start+2]
	rowY := -1
	header := false
	for y, line := range pane {
		if !header {
			header = strings.Contains(line, "name ") && strings.Contains(line, "status")
			continue
		}
		if strings.Contains(line, target.Name) {
			rowY = y
			break
		}
	}
	if rowY < 0 {
		t.Fatalf("row for %s not found in pane:\n%s", target.Name, strings.Join(pane, "\n"))
	}
	step, _ = m.Update(tea.MouseMsg{
		Action: tea.MouseActionPress,
		Button: tea.MouseButtonLeft,
		X:      l.leftW + 5,
		Y:      l.projectsH + rowY,
	})
	m = step.(model)
	if m.taskSel != target.Path {
		t.Errorf("click on %s's row (pane y %d, tree %d lines) selected %q, want %q", target.Name, rowY, treeRows, m.taskSel, target.Path)
	}
}

// A task with several dependencies is drawn exactly once, under the one that
// comes latest in topological order, with the rest named in an "also needs"
// note — never repeated under each parent.
func TestTaskDepTreeMultiParentDrawsEachTaskOnce(t *testing.T) {
	tasks := []TaskView{
		{Name: "a", Path: "/t/a.yaml", Status: task.StatusCommitted},
		{Name: "b", Path: "/t/b.yaml", Status: task.StatusReady, DependsOn: []string{"a"}},
		{Name: "c", Path: "/t/c.yaml", Status: task.StatusReady, DependsOn: []string{"a"}},
		{Name: "d", Path: "/t/d.yaml", Status: task.StatusReady, DependsOn: []string{"b", "c"},
			DependsOnReasons: map[string]string{"c": "extends c's parser"}},
		// e's dependencies are listed shallowest first; it still hangs under
		// d, its deepest prerequisite.
		{Name: "e", Path: "/t/e.yaml", Status: task.StatusReady, DependsOn: []string{"a", "d", "b"}},
		{Name: "f", Path: "/t/f.yaml", Status: task.StatusReady},
	}
	got := plainLines(taskDepTree(tasks, "/t/d.yaml", "", 200, 20))
	want := []string{
		"├── ✓ a",
		"│   ├── ○ b · builds on",
		"│   └── ○ c · builds on",
		"│       └── ○ d · extends c's parser · also needs: b",
		"│           └── ○ e · builds on · also needs: a, b",
		"└── ○ f",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("tree =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if len(got) != len(tasks) {
		t.Errorf("tree drew %d lines for %d tasks", len(got), len(tasks))
	}
}

// A wide fan-in project (every task depending on all earlier ones) still
// gets one line per task, so the line count equals the task count.
func TestTaskDepTreeLineCountEqualsTaskCount(t *testing.T) {
	const n = 15
	tasks := make([]TaskView, n)
	for i := range tasks {
		tasks[i] = TaskView{Name: fmt.Sprintf("t%02d", i), Path: fmt.Sprintf("/t/%02d.yaml", i), Status: task.StatusReady}
		for j := 0; j < i; j++ {
			tasks[i].DependsOn = append(tasks[i].DependsOn, tasks[j].Name)
		}
	}
	got := plainLines(taskDepTree(tasks, "", "", 200, 100))
	if len(got) != n {
		t.Fatalf("tree drew %d lines for %d tasks:\n%s", len(got), n, strings.Join(got, "\n"))
	}
	for i, l := range got {
		if strings.Count(l, tasks[i].Name) != 1 {
			t.Errorf("line %d = %q, want task %s on it", i, l, tasks[i].Name)
		}
	}
}

// A dependency cycle has no root, but every member is still listed once:
// the earliest is drawn as a root noting what it needs, the rest below it.
func TestTaskDepTreeCycleListsEveryTask(t *testing.T) {
	tasks := []TaskView{
		{Name: "x", Path: "/t/x.yaml", Status: task.StatusReady, DependsOn: []string{"y"}},
		{Name: "y", Path: "/t/y.yaml", Status: task.StatusReady, DependsOn: []string{"x"}},
		{Name: "z", Path: "/t/z.yaml", Status: task.StatusReady, DependsOn: []string{"x", "z"}},
		{Name: "w", Path: "/t/w.yaml", Status: task.StatusReady},
	}
	got := plainLines(taskDepTree(tasks, "/t/y.yaml", "", 200, 20))
	want := []string{
		"├── ○ x · needs: y",
		"│   ├── ○ y · builds on",
		"│   └── ○ z · builds on · also needs: z",
		"└── ○ w",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("tree =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
