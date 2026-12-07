package tui

import (
	"fmt"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"

	"github.com/slimslenderslacks/work/internal/task"
)

// manyTasks returns n ready tasks named task-00.., in that (pane) order.
func manyTasks(n int) []TaskView {
	tasks := make([]TaskView, n)
	for i := range tasks {
		tasks[i] = TaskView{
			Name:   fmt.Sprintf("task-%02d", i),
			Path:   fmt.Sprintf("/p/tasks/%02d.yaml", i),
			Status: task.StatusReady,
		}
	}
	return tasks
}

// withManyTasks is a sized model whose one project holds far more tasks than
// the Tasks pane can show at once, with the Tasks pane focused and the first
// task selected.
func withManyTasks(t *testing.T, n int) model {
	t.Helper()
	m := newModel(nil, nil, &fakeAttacher{})
	step, _ := m.Update(tea.WindowSizeMsg{Width: 200, Height: 30})
	m = step.(model)
	step, _ = m.Update(projectsMsg{views: []ProjectView{{Name: "p", Path: "/p", Status: "working", Tasks: manyTasks(n)}}})
	m = step.(model)
	m = focusPane(t, m, paneTasks)
	if rows := taskTableRows(m.selectedProjectTasks(), m.taskSel, m.computeLayout().tasksH); rows < 2 || rows >= n {
		t.Fatalf("want a table of a few rows for %d tasks, got %d", n, rows)
	}
	return m
}

func sendKey(t *testing.T, m model, msg tea.KeyMsg) model {
	t.Helper()
	step, _ := m.Update(msg)
	return step.(model)
}

var (
	keyJ     = tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'j'}}
	keyK     = tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'k'}}
	keyCtrlF = tea.KeyMsg{Type: tea.KeyCtrlF}
	keyCtrlB = tea.KeyMsg{Type: tea.KeyCtrlB}
)

// visibleTaskRows is the names of the task rows the Tasks table draws right
// now, top to bottom — the table only, not the tree above it.
func visibleTaskRows(m model) []string {
	l := m.computeLayout()
	var names []string
	for _, line := range strings.Split(taskTableSection(ansi.Strip(m.renderTasks(l.centerW, l.tasksH))), "\n") {
		if f := strings.Fields(strings.Trim(line, "│ ")); len(f) > 0 && strings.HasPrefix(f[0], "task-") {
			names = append(names, f[0])
		}
	}
	return names
}

func selectedName(m model) string {
	for _, t := range m.selectedProjectTasks() {
		if t.Path == m.taskSel {
			return t.Name
		}
	}
	return ""
}

func assertSelectionVisible(t *testing.T, m model, when string) {
	t.Helper()
	rows := visibleTaskRows(m)
	for _, r := range rows {
		if r == selectedName(m) {
			return
		}
	}
	t.Errorf("%s: selected %q not among visible rows %v", when, selectedName(m), rows)
}

// j walks the selection through every task, one row at a time, with the
// window following it; k walks it back. Both clamp at the ends.
func TestTasksPaneJKReachesEveryTask(t *testing.T) {
	const n = 40
	m := withManyTasks(t, n)
	tasks := m.selectedProjectTasks()
	if len(tasks) != n {
		t.Fatalf("pane holds %d tasks, want all %d", len(tasks), n)
	}
	for i := 1; i < n; i++ {
		m = sendKey(t, m, keyJ)
		if m.taskSel != tasks[i].Path {
			t.Fatalf("after %d j, selected %q, want %q", i, selectedName(m), tasks[i].Name)
		}
		assertSelectionVisible(t, m, fmt.Sprintf("after %d j", i))
	}
	if rows := visibleTaskRows(m); rows[len(rows)-1] != tasks[n-1].Name {
		t.Errorf("at the bottom the last row should be %s, got %v", tasks[n-1].Name, rows)
	}
	m = sendKey(t, m, keyJ)
	if m.taskSel != tasks[n-1].Path {
		t.Errorf("j past the last task moved the selection to %q", selectedName(m))
	}

	for i := n - 2; i >= 0; i-- {
		m = sendKey(t, m, keyK)
		if m.taskSel != tasks[i].Path {
			t.Fatalf("k back to %d selected %q", i, selectedName(m))
		}
		assertSelectionVisible(t, m, fmt.Sprintf("k back to %d", i))
	}
	if rows := visibleTaskRows(m); rows[0] != tasks[0].Name {
		t.Errorf("at the top the first row should be %s, got %v", tasks[0].Name, rows)
	}
	m = sendKey(t, m, keyK)
	if m.taskSel != tasks[0].Path {
		t.Errorf("k above the first task moved the selection to %q", selectedName(m))
	}
}

// ctrl+f / ctrl+b page the selection by the table's height less two rows of
// overlap, clamping at both ends, and the selection stays on screen.
func TestTasksPaneCtrlFCtrlBPage(t *testing.T) {
	const n = 40
	m := withManyTasks(t, n)
	tasks := m.selectedProjectTasks()
	page := acpPageRows(taskTableRows(tasks, m.taskSel, m.computeLayout().tasksH))
	if m.tasksPage() != page {
		t.Fatalf("tasksPage() = %d, want %d", m.tasksPage(), page)
	}

	m = sendKey(t, m, keyCtrlF)
	if m.taskSel != tasks[page].Path {
		t.Errorf("ctrl+f selected %q, want %q", selectedName(m), tasks[page].Name)
	}
	assertSelectionVisible(t, m, "after ctrl+f")

	for i := 0; i < n; i++ {
		m = sendKey(t, m, keyCtrlF)
		assertSelectionVisible(t, m, "paging down")
	}
	if m.taskSel != tasks[n-1].Path {
		t.Errorf("ctrl+f past the end selected %q, want the last task", selectedName(m))
	}

	m = sendKey(t, m, keyCtrlB)
	if m.taskSel != tasks[n-1-page].Path {
		t.Errorf("ctrl+b selected %q, want %q", selectedName(m), tasks[n-1-page].Name)
	}
	for i := 0; i < n; i++ {
		m = sendKey(t, m, keyCtrlB)
		assertSelectionVisible(t, m, "paging up")
	}
	if m.taskSel != tasks[0].Path {
		t.Errorf("ctrl+b past the top selected %q, want the first task", selectedName(m))
	}
}

// ctrl+f / ctrl+b only page the Tasks pane; elsewhere they leave every
// selection alone.
func TestCtrlFOutsideTasksPaneIsNoop(t *testing.T) {
	m := withManyTasks(t, 40)
	m = focusPane(t, m, paneProjects)
	before := m.taskSel
	m = sendKey(t, m, keyCtrlF)
	if m.taskSel != before {
		t.Errorf("ctrl+f with projects focused moved the task selection to %q", selectedName(m))
	}
}

// While the pane is maximized, a page is the zoomed table's height.
func TestTasksPagerUsesZoomedHeight(t *testing.T) {
	m := withManyTasks(t, 40)
	normal := m.tasksPage()
	m = sendKey(t, m, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'z'}})
	zoomed := m.tasksPage()
	if zoomed <= normal {
		t.Errorf("zoomed page %d should be larger than the stacked page %d", zoomed, normal)
	}
	m = sendKey(t, m, keyCtrlF)
	if got, want := m.taskSel, m.selectedProjectTasks()[zoomed].Path; got != want {
		t.Errorf("zoomed ctrl+f selected %q, want row %d", selectedName(m), zoomed)
	}
}

// A click after scrolling selects the row drawn under the pointer, mapped
// through the same window the renderer used.
func TestTasksPaneClickAfterScrolling(t *testing.T) {
	m := withManyTasks(t, 40)
	for i := 0; i < 25; i++ {
		m = sendKey(t, m, keyJ)
	}
	l := m.computeLayout()
	pane := strings.Split(ansi.Strip(m.renderTasks(l.centerW, l.tasksH)), "\n")
	rows := visibleTaskRows(m)
	target := rows[1]
	rowY := -1
	header := false
	for y, line := range pane {
		if !header {
			header = strings.Contains(line, "name ") && strings.Contains(line, "status")
			continue
		}
		if strings.Contains(line, target+" ") {
			rowY = y
			break
		}
	}
	if rowY < 0 {
		t.Fatalf("row %s not found in pane:\n%s", target, strings.Join(pane, "\n"))
	}
	step, _ := m.Update(tea.MouseMsg{Action: tea.MouseActionPress, Button: tea.MouseButtonLeft, X: l.leftW + 5, Y: l.projectsH + rowY})
	m = step.(model)
	if selectedName(m) != target {
		t.Errorf("click on %s's row selected %q", target, selectedName(m))
	}
}

// n/p in the task viewer step through every task in pane order, not just the
// ones on screen, and Enter/y act on whatever is selected.
func TestTaskViewerNPStepsThroughAllTasks(t *testing.T) {
	const n = 40
	m := withManyTasks(t, n)
	tasks := m.selectedProjectTasks()
	m = sendKey(t, m, tea.KeyMsg{Type: tea.KeyEnter})
	if m.mode != modeTaskView || m.taskViewPath != tasks[0].Path {
		t.Fatalf("enter opened %q in mode %v, want the viewer on %q", m.taskViewPath, m.mode, tasks[0].Path)
	}
	keyN := tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'n'}}
	keyP := tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'p'}}
	for i := 1; i < n; i++ {
		m = sendKey(t, m, keyN)
		if m.taskViewPath != tasks[i].Path {
			t.Fatalf("after %d n the viewer shows %q, want %q", i, m.taskViewPath, tasks[i].Path)
		}
	}
	m = sendKey(t, m, keyP)
	if m.taskViewPath != tasks[n-2].Path {
		t.Errorf("p from the last task shows %q, want %q", m.taskViewPath, tasks[n-2].Path)
	}
	m = sendKey(t, m, tea.KeyMsg{Type: tea.KeyEsc})
	assertSelectionVisible(t, m, "after closing the viewer deep in the list")
}

// Tasks appearing or disappearing on refresh keep the selection on the same
// task when it still exists, fall back to the first task when it doesn't,
// and the selected row stays on screen either way.
func TestTasksPaneSelectionSurvivesRefresh(t *testing.T) {
	m := withManyTasks(t, 40)
	for i := 0; i < 30; i++ {
		m = sendKey(t, m, keyJ)
	}
	sel := m.taskSel
	refresh := func(tasks []TaskView) {
		t.Helper()
		step, _ := m.Update(projectsMsg{views: []ProjectView{{Name: "p", Path: "/p", Status: "working", Tasks: tasks}}})
		m = step.(model)
	}

	// Grow: ten new tasks land at the top (most recent first).
	grown := manyTasks(40)
	for i := 0; i < 10; i++ {
		grown = append([]TaskView{{Name: fmt.Sprintf("new-%02d", i), Path: fmt.Sprintf("/p/tasks/new-%02d.yaml", i), Status: task.StatusReady}}, grown...)
	}
	refresh(grown)
	if m.taskSel != sel {
		t.Errorf("growing the list moved the selection from %q to %q", sel, m.taskSel)
	}
	assertSelectionVisible(t, m, "after growing")
	if taskIndex(m.selectedProjectTasks(), m.taskSel) != 40 {
		t.Errorf("selected task should now be row 40, is %d", taskIndex(m.selectedProjectTasks(), m.taskSel))
	}

	// Shrink, keeping the selected task: it stays selected and on screen.
	refresh(manyTasks(40)[25:])
	if m.taskSel != sel {
		t.Errorf("shrinking the list moved the selection from %q to %q", sel, m.taskSel)
	}
	assertSelectionVisible(t, m, "after shrinking")

	// Shrink past it: the selection falls back to the first task.
	short := manyTasks(5)
	refresh(short)
	if m.taskSel != short[0].Path {
		t.Errorf("selected task removed: selection %q, want the first task %q", m.taskSel, short[0].Path)
	}
	assertSelectionVisible(t, m, "after removing the selected task")

	// Paging a list shorter than the pane clamps to its ends.
	m = sendKey(t, m, keyCtrlF)
	if m.taskSel != short[4].Path {
		t.Errorf("ctrl+f in a short list selected %q, want the last task", m.taskSel)
	}

	refresh(nil)
	if m.taskSel != "" {
		t.Errorf("empty list should clear the selection, got %q", m.taskSel)
	}
	m = sendKey(t, m, keyCtrlF)
	m = sendKey(t, m, keyJ)
	if m.taskSel != "" {
		t.Errorf("keys on an empty list selected %q", m.taskSel)
	}
}

func TestTasksFooterListsPageKeys(t *testing.T) {
	m := withManyTasks(t, 40)
	m.width = 400
	if footer := ansi.Strip(m.renderFooter()); !strings.Contains(footer, "^f/^b: page tasks") {
		t.Errorf("Tasks pane footer should list ^f/^b; got %q", footer)
	}
}
