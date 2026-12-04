package tui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/slimslenderslacks/work/internal/project"
	"github.com/slimslenderslacks/work/internal/task"
)

// withTaskFixtures returns a model wired up with one project containing two
// real task YAML files on disk, sized big enough to render every pane. The
// projects pane is the default-focused one because most callers want to
// then tab forward to reach the Tasks pane.
//
// Tasks are named "alpha" and "beta" so the alphabetical order taskgraph
// uses to list them matches the natural-language order of the variables —
// avoiding the trap of "first task" meaning two different things.
// withTaskFixtures builds a model holding one project with two ready tasks.
//
// It returns the task paths in the order the Tasks pane renders them, NOT in
// filename order: the pane is sorted most-recent-first (sortTasksByRecency), so
// 01-beta — written second, therefore the newer file — is the first row and
// 00-alpha the second. The tests below are about selection mechanics (default
// selection, j/k movement, mouse hit-testing), so they want "whatever is in row
// 0" rather than a particular task.
func withTaskFixtures(t *testing.T) (m model, firstRowPath, secondRowPath string) {
	t.Helper()
	root := t.TempDir()
	pDir := filepath.Join(root, "proj")
	if err := os.MkdirAll(filepath.Join(pDir, "tasks"), 0o755); err != nil {
		t.Fatal(err)
	}
	projectPath := filepath.Join(pDir, "project.yaml")
	if err := project.SaveAs(projectPath, &project.Project{
		Description: "proj description",
		Branch:      "feat/x",
		Status:      project.StatusWorking,
	}, project.WriterAgent); err != nil {
		t.Fatal(err)
	}
	alphaPath := filepath.Join(pDir, "tasks", "00-alpha.yaml")
	if err := task.Save(alphaPath, &task.Task{
		Name:   "alpha",
		Status: task.StatusReady,
	}); err != nil {
		t.Fatal(err)
	}
	betaPath := filepath.Join(pDir, "tasks", "01-beta.yaml")
	if err := task.Save(betaPath, &task.Task{
		Name:      "beta",
		Status:    task.StatusReady,
		DependsOn: []string{"alpha"},
	}); err != nil {
		t.Fatal(err)
	}
	// Pin beta's mtime ahead of alpha's: on coarse-timestamp filesystems the
	// two writes can land on the same mtime and tie the newest-first sort.
	later := time.Now().Add(time.Second)
	if err := os.Chtimes(betaPath, later, later); err != nil {
		t.Fatal(err)
	}
	// Newest file first: beta was written last, so it heads the pane.
	firstRowPath, secondRowPath = betaPath, alphaPath

	m = newModel(nil, make(<-chan []SessionView), &fakeAttacher{})
	sized, _ := m.Update(tea.WindowSizeMsg{Width: 160, Height: 60})
	m = sized.(model)
	views, err := ScanProjects([]string{root})
	if err != nil {
		t.Fatal(err)
	}
	step, _ := m.Update(projectsMsg{views: views})
	m = step.(model)
	return m, firstRowPath, secondRowPath
}

// focusPane focuses the given pane directly. Pane focus is a pure model
// field with no side effects of its own, so tests that only need a
// particular pane focused as setup can skip simulating the ctrl+h/ctrl+j/
// ctrl+k/ctrl+l navigation keys entirely.
func focusPane(t *testing.T, m model, target pane) model {
	t.Helper()
	m.focus = target
	if target == paneProjects || target == paneTasks {
		m.lastCenterFocus = target
	}
	return m
}

func TestTaskViewCarriesPathFromDisk(t *testing.T) {
	m, firstRowPath, _ := withTaskFixtures(t)
	if len(m.projects) != 1 {
		t.Fatalf("expected 1 project, got %d", len(m.projects))
	}
	tasks := m.projects[0].Tasks
	if len(tasks) != 2 {
		t.Fatalf("expected 2 tasks, got %d", len(tasks))
	}
	if tasks[0].Path != firstRowPath {
		t.Errorf("Tasks[0].Path = %q, want %q", tasks[0].Path, firstRowPath)
	}
}

// TestCtrlJKCyclesCenterColumnPanes covers the ctrl+j/ctrl+k scope: it cycles
// through the center column's two panes — Projects, Tasks — wrapping at
// either end. It doesn't reach the side columns (Sessions, the detail
// dashboard) — ctrl+h/ctrl+l own those.
func TestCtrlJKCyclesCenterColumnPanes(t *testing.T) {
	m, _, _ := withTaskFixtures(t)
	m = focusPane(t, m, paneProjects)

	ctrlJ := tea.KeyMsg{Type: tea.KeyCtrlJ}
	ctrlK := tea.KeyMsg{Type: tea.KeyCtrlK}

	step, _ := m.Update(ctrlJ)
	m = step.(model)
	if m.focus != paneTasks {
		t.Fatalf("ctrl+j from projects: focus = %v, want paneTasks", m.focus)
	}

	step, _ = m.Update(ctrlJ)
	m = step.(model)
	if m.focus != paneProjects {
		t.Fatalf("ctrl+j from tasks: focus = %v, want paneProjects (wraps)", m.focus)
	}

	// ctrl+k walks the same cycle in reverse.
	step, _ = m.Update(ctrlK)
	m = step.(model)
	if m.focus != paneTasks {
		t.Fatalf("ctrl+k from projects: focus = %v, want paneTasks (wraps back)", m.focus)
	}
	step, _ = m.Update(ctrlK)
	m = step.(model)
	if m.focus != paneProjects {
		t.Fatalf("ctrl+k from tasks: focus = %v, want paneProjects", m.focus)
	}

	// A no-op on the side columns.
	for _, p := range []pane{paneSessions, paneProjectDetail} {
		m = focusPane(t, m, p)
		step, _ := m.Update(ctrlJ)
		m = step.(model)
		if m.focus != p {
			t.Errorf("ctrl+j from %v: focus = %v, want it to stay put", p, m.focus)
		}
	}
}

// TestCtrlHCtrlLStepOneColumnAtATime covers the fixed column-switch keys: they
// must always move focus exactly one column over — ctrl+h to the left, ctrl+l
// to the right — passing through the center column rather than jumping
// straight between the two side columns, and stopping (never wrapping) once
// focus reaches whichever end column is visible. Returning to the center
// column restores whichever of Projects/Tasks was last focused there.
func TestCtrlHCtrlLStepOneColumnAtATime(t *testing.T) {
	m, _, _ := withTaskFixtures(t)
	m.rightVisible = true
	m = focusPane(t, m, paneTasks)

	ctrlH := tea.KeyMsg{Type: tea.KeyCtrlH}
	ctrlL := tea.KeyMsg{Type: tea.KeyCtrlL}

	// ctrl+h from center steps onto the left column.
	step, _ := m.Update(ctrlH)
	m = step.(model)
	if m.focus != paneSessions {
		t.Fatalf("ctrl+h from tasks: focus = %v, want paneSessions", m.focus)
	}
	// Already at the left end: ctrl+h stays put instead of wrapping.
	step, _ = m.Update(ctrlH)
	m = step.(model)
	if m.focus != paneSessions {
		t.Fatalf("ctrl+h at left end: focus = %v, want it to stay paneSessions (no wrap)", m.focus)
	}

	// ctrl+l steps back to center, remembering Tasks...
	step, _ = m.Update(ctrlL)
	m = step.(model)
	if m.focus != paneTasks {
		t.Fatalf("ctrl+l from sessions: focus = %v, want paneTasks (lastCenterFocus)", m.focus)
	}
	// ...and a second ctrl+l is needed to reach the right column — proving the
	// old bug (jumping straight from one side column to the other) is fixed.
	step, _ = m.Update(ctrlL)
	m = step.(model)
	if m.focus != paneProjectDetail {
		t.Fatalf("ctrl+l from tasks: focus = %v, want paneProjectDetail", m.focus)
	}
	// Already at the right end: ctrl+l stays put instead of wrapping.
	step, _ = m.Update(ctrlL)
	m = step.(model)
	if m.focus != paneProjectDetail {
		t.Fatalf("ctrl+l at right end: focus = %v, want it to stay paneProjectDetail (no wrap)", m.focus)
	}

	// ctrl+h steps back to center, remembering Tasks.
	step, _ = m.Update(ctrlH)
	m = step.(model)
	if m.focus != paneTasks {
		t.Fatalf("ctrl+h from detail pane: focus = %v, want paneTasks (lastCenterFocus)", m.focus)
	}

	// Toggled-off side columns make the step towards them a no-op from center.
	m.leftVisible = false
	m.rightVisible = false
	step, _ = m.Update(ctrlH)
	m = step.(model)
	if m.focus != paneTasks {
		t.Errorf("ctrl+h with left column hidden: focus = %v, want it to stay paneTasks", m.focus)
	}
	step, _ = m.Update(ctrlL)
	m = step.(model)
	if m.focus != paneTasks {
		t.Errorf("ctrl+l with right column hidden: focus = %v, want it to stay paneTasks", m.focus)
	}
}

// TestCtrlHFromRightColumnStepsToCenterNotLeft is a regression test for the
// reported bug: ctrl+h from the right (detail) column used to jump straight
// to the left (sessions) column because the old handler only checked
// whether focus was already on the sessions pane. One ctrl+h press must land
// on center; a second is required to reach the left column.
func TestCtrlHFromRightColumnStepsToCenterNotLeft(t *testing.T) {
	m, _, _ := withTaskFixtures(t)
	m.rightVisible = true
	m = focusPane(t, m, paneProjects)
	m = focusPane(t, m, paneProjectDetail) // arrive on the right column with Projects as lastCenterFocus

	ctrlH := tea.KeyMsg{Type: tea.KeyCtrlH}
	step, _ := m.Update(ctrlH)
	m = step.(model)
	if m.focus != paneProjects {
		t.Fatalf("ctrl+h from detail pane: focus = %v, want paneProjects (center) rather than skipping straight to sessions", m.focus)
	}
	step, _ = m.Update(ctrlH)
	m = step.(model)
	if m.focus != paneSessions {
		t.Fatalf("second ctrl+h: focus = %v, want paneSessions", m.focus)
	}
}

func TestTaskSelectionDefaultsToFirstTask(t *testing.T) {
	m, firstRowPath, _ := withTaskFixtures(t)
	if m.taskSel != firstRowPath {
		t.Errorf("taskSel after load = %q, want %q (first task)", m.taskSel, firstRowPath)
	}
}

func TestRightArrowOnTasksPaneAdvancesSelection(t *testing.T) {
	m, firstRowPath, secondRowPath := withTaskFixtures(t)
	m = focusPane(t, m, paneTasks)

	step, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'j'}})
	m = step.(model)
	if m.taskSel != secondRowPath {
		t.Errorf("after right on tasks pane, taskSel = %q, want %q", m.taskSel, secondRowPath)
	}

	// Left returns to the first task.
	step, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'k'}})
	m = step.(model)
	if m.taskSel != firstRowPath {
		t.Errorf("after left, taskSel = %q, want %q", m.taskSel, firstRowPath)
	}
}

func TestArrowsLeaveProjectSelectionAloneWhenTasksFocused(t *testing.T) {
	m, _, _ := withTaskFixtures(t)
	projBefore := m.projSel
	m = focusPane(t, m, paneTasks)

	step, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'j'}})
	m = step.(model)

	if m.projSel != projBefore {
		t.Errorf("right on Tasks pane changed projSel: was %q, now %q", projBefore, m.projSel)
	}
}

// TestDetailPaneShowsSelectedProjectsTaskGraph is the integration-level
// companion to project_detail_test.go's unit tests: with the right column
// shown, it renders the selected project's name and its task graph,
// end-to-end through Update/View rather than calling the render helpers
// directly.
func TestDetailPaneShowsSelectedProjectsTaskGraph(t *testing.T) {
	m, _, _ := withTaskFixtures(t)
	m.rightVisible = true

	view := m.View()
	for _, want := range []string{"proj", "alpha", "beta", "← alpha"} {
		if !strings.Contains(view, want) {
			t.Errorf("detail pane missing %q; got:\n%s", want, view)
		}
	}
}

func TestMouseClickOnTaskRowSelectsIt(t *testing.T) {
	m, firstRowPath, secondRowPath := withTaskFixtures(t)
	l := m.computeLayout()
	// Tasks is now stacked in the center column below Projects, starting at
	// y = l.projectsH. Inside its own band: row 0 top border, then the
	// dependency-graph tree (see taskDepTree) — beta heads the pane and is
	// selected by default, and it depends on alpha, a 2-member graph, so
	// that's rows 1-2 — then row 3 column header, row 4 the first task row,
	// row 5 the second.
	clickX := l.leftW + 5
	clickY := l.projectsH + 5
	step, _ := m.Update(tea.MouseMsg{
		Action: tea.MouseActionPress,
		Button: tea.MouseButtonLeft,
		X:      clickX,
		Y:      clickY,
	})
	m = step.(model)
	if m.focus != paneTasks {
		t.Errorf("click in tasks region should focus paneTasks, got %v", m.focus)
	}
	if m.taskSel != secondRowPath {
		t.Errorf("click on second task row should select it; taskSel = %q, want %q (first row was %q)",
			m.taskSel, secondRowPath, firstRowPath)
	}
}

// TestInitialFocusIsProjects pins the startup focus: the TUI always opens on
// the Projects (work streams) pane, never the sessions/agent pane, and the
// first projects/sessions snapshots and the initial window size don't move
// it elsewhere.
func TestInitialFocusIsProjects(t *testing.T) {
	m := newModel(make(<-chan []ProjectView), make(<-chan []SessionView), &fakeAttacher{})
	if m.focus != paneProjects {
		t.Fatalf("newModel focus = %v, want paneProjects", m.focus)
	}
	if m.lastCenterFocus != paneProjects {
		t.Fatalf("newModel lastCenterFocus = %v, want paneProjects", m.lastCenterFocus)
	}

	for _, msg := range []tea.Msg{
		tea.WindowSizeMsg{Width: 120, Height: 40},
		sessionsMsg{views: []SessionView{{ID: "a", AgentName: "task"}, {ID: "b", AgentName: "project"}}},
		projectsMsg{views: []ProjectView{{Name: "alpha", Path: "/a", Status: "working"}}},
		sessionsMsg{views: []SessionView{{ID: "b", AgentName: "project"}}},
	} {
		step, _ := m.Update(msg)
		m = step.(model)
		if m.focus != paneProjects {
			t.Fatalf("after %T, focus = %v, want paneProjects", msg, m.focus)
		}
	}
}
