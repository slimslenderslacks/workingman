package tui

import (
	"bytes"
	"encoding/base64"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"

	"github.com/slimslenderslacks/work/internal/project"
	"github.com/slimslenderslacks/work/internal/task"
)

// openProjectViewerOnFixtures is withTaskFixtures with the Work streams pane
// focused and the project viewer opened on its project.
func openProjectViewerOnFixtures(t *testing.T) (m model, projectPath string) {
	t.Helper()
	m, _, _ = withTaskFixtures(t)
	m = focusPane(t, m, paneProjects)
	projectPath = m.projSel
	if projectPath == "" {
		t.Fatal("precondition: a work stream is selected")
	}
	m = pressKeys(t, m, "enter")
	if m.mode != modeProjectView {
		t.Fatalf("enter on the Work streams pane: mode = %v, want modeProjectView", m.mode)
	}
	if m.taskViewPath != projectPath {
		t.Fatalf("viewer on %q, want the selected project %q", m.taskViewPath, projectPath)
	}
	return m, projectPath
}

// withSecondProject adds another project beside withTaskFixtures' one and
// rescans, returning the model and both project paths in gallery order.
func withSecondProject(t *testing.T, m model, first string) (model, []string) {
	t.Helper()
	root := filepath.Dir(filepath.Dir(first))
	other := filepath.Join(root, "zeta", "project.yaml")
	if err := os.MkdirAll(filepath.Dir(other), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := project.SaveAs(other, &project.Project{Description: "zeta", Status: project.StatusReady}, project.WriterAgent); err != nil {
		t.Fatal(err)
	}
	views, err := ScanProjects([]string{root})
	if err != nil {
		t.Fatal(err)
	}
	next, _ := m.Update(projectsMsg{views: views})
	m = next.(model)
	var paths []string
	for _, v := range m.visibleProjects() {
		paths = append(paths, v.Path)
	}
	if len(paths) != 2 {
		t.Fatalf("want 2 projects, got %v", paths)
	}
	return m, paths
}

func TestProjectViewerOpensAndClosesBackToPreviousMode(t *testing.T) {
	for _, closeKey := range []string{"esc", "enter"} {
		t.Run(closeKey, func(t *testing.T) {
			m, _ := openProjectViewerOnFixtures(t)
			if m.taskViewPrevMode != modeNormal {
				t.Fatalf("prev mode = %v, want modeNormal", m.taskViewPrevMode)
			}
			if v := ansi.Strip(m.View()); !strings.Contains(v, "Work stream proj") || !strings.Contains(v, "esc/enter close") {
				t.Errorf("viewer header missing title or close hint:\n%s", v)
			}
			m = pressKeys(t, m, closeKey)
			if m.mode != modeNormal {
				t.Errorf("after %s: mode = %v, want modeNormal", closeKey, m.mode)
			}
			if m.focus != paneProjects {
				t.Errorf("after %s: focus = %v, want the Work streams pane back", closeKey, m.focus)
			}
			if m.taskViewPath != "" {
				t.Errorf("after %s: viewer path %q not cleared", closeKey, m.taskViewPath)
			}
		})
	}
}

func TestEnterOnProjectsPaneWithNoProjectDoesNothing(t *testing.T) {
	m := newModel(nil, make(<-chan []SessionView), &fakeAttacher{})
	m = focusPane(t, m, paneProjects)
	m = pressKeys(t, m, "enter")
	if m.mode != modeNormal {
		t.Errorf("mode = %v, want modeNormal with no work stream selected", m.mode)
	}
}

func TestProjectViewerSharesTaskViewerControls(t *testing.T) {
	m, _ := openProjectViewerOnFixtures(t)
	v := ansi.Strip(m.View())
	for _, want := range []string{"j/k scroll", "^f/^b page", "n/p next/prev work stream", "r raw file", "y copy yaml", "e edit", "esc/enter close"} {
		if !strings.Contains(v, want) {
			t.Errorf("viewer hint missing %q:\n%s", want, v)
		}
	}
	// Mouse events are suspended, as in the task viewer.
	next, cmd := m.Update(tea.MouseMsg{Action: tea.MouseActionPress, Button: tea.MouseButtonLeft, X: 5, Y: 5})
	if got := next.(model); got.mode != modeProjectView || cmd != nil {
		t.Errorf("a click in the viewer: mode %v, cmd %v; want it ignored", got.mode, cmd)
	}
}

func TestProjectViewerRawToggle(t *testing.T) {
	m, path := openProjectViewerOnFixtures(t)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if v := ansi.Strip(m.View()); !strings.Contains(v, "Description") || !strings.Contains(v, "proj description") || strings.Contains(v, "description:") {
		t.Fatalf("formatted view should show labels, not YAML keys:\n%s", v)
	}
	m = pressKeys(t, m, "r")
	if !m.taskViewRaw || m.taskViewRawText != string(raw) {
		t.Fatalf("r should switch to the raw file; raw=%v text=%q", m.taskViewRaw, m.taskViewRawText)
	}
	if v := ansi.Strip(m.View()); !strings.Contains(v, "description:") || !strings.Contains(v, "(raw)") {
		t.Errorf("raw view should show the file's YAML:\n%s", v)
	}

	// The raw view re-reads the file when a refresh arrives.
	if err := os.WriteFile(path, append(raw, []byte("# edited\n")...), 0o644); err != nil {
		t.Fatal(err)
	}
	next, _ := m.Update(projectsMsg{views: m.projects})
	m = next.(model)
	if !strings.Contains(m.taskViewRawText, "# edited") {
		t.Errorf("raw view was not re-read on refresh: %q", m.taskViewRawText)
	}

	m = pressKeys(t, m, "r")
	if m.taskViewRaw {
		t.Errorf("second r should return to the formatted view")
	}
}

// The formatted view renders from the refreshed ProjectView, so it follows an
// agent rewriting project.yaml.
func TestProjectViewerFormattedFollowsRefresh(t *testing.T) {
	m, _ := openProjectViewerOnFixtures(t)
	views := slices.Clone(m.projects)
	views[0].Status = project.StatusBlocked
	views[0].BlockedReason = "needs a token"
	next, _ := m.Update(projectsMsg{views: views})
	m = next.(model)
	v := ansi.Strip(m.View())
	if !strings.Contains(v, "blocked") || !strings.Contains(v, "Blocked reason") || !strings.Contains(v, "needs a token") {
		t.Errorf("formatted view did not follow the refresh:\n%s", v)
	}
}

func TestProjectViewFormatted(t *testing.T) {
	bare := ProjectView{Name: "bare", Path: "/x/bare/project.yaml", Status: project.StatusReady}
	got := ansi.Strip(strings.Join(projectViewFormatted(bare, 120, time.Now()), "\n"))
	for _, absent := range []string{"Description", "Blocked reason", "Parallelism", "branch", "repos", "running", "integrating", "queue", "cron", "pull requests", "flags", "created at", "updated at"} {
		if strings.Contains(got, absent) {
			t.Errorf("empty field %q should be omitted:\n%s", absent, got)
		}
	}
	if !strings.Contains(got, "no tasks yet") {
		t.Errorf("an empty task list should say so:\n%s", got)
	}

	full := bare
	full.Description = "build the thing"
	full.Status = project.StatusBlocked
	full.BlockedReason = "stuck on review"
	full.Branch = "feat/thing"
	full.Repos = []project.Repo{{Org: "acme", Name: "work"}}
	full.TaskCounts = map[task.Status]int{task.StatusRunning: 1, task.StatusCommitted: 1}
	full.Tasks = []TaskView{{Name: "done-task", Status: task.StatusCommitted}, {Name: "live-task", Status: task.StatusRunning}}
	full.CreatedAt = time.Now().Add(-time.Hour)
	full.LastUpdate = time.Now()
	full.Hidden = true
	got = ansi.Strip(strings.Join(projectViewFormatted(full, 120, time.Now()), "\n"))
	for _, want := range []string{"blocked", "Blocked reason", "stuck on review", "Description", "build the thing", "feat/thing",
		"acme/work", "1 running, 1 committed", "Tasks (2)", "done-task", "live-task", "created at", "updated at", "hidden", "/x/bare/project.yaml"} {
		if !strings.Contains(got, want) {
			t.Errorf("formatted view missing %q:\n%s", want, got)
		}
	}

	broken := ProjectView{Name: "broken", Path: "/x/broken/project.yaml", LoadErr: "yaml: line 3: bad"}
	got = ansi.Strip(strings.Join(projectViewFormatted(broken, 120, time.Now()), "\n"))
	if !strings.Contains(got, "Parse error") || !strings.Contains(got, "line 3: bad") || strings.Contains(got, "Tasks (") {
		t.Errorf("a project that fails to load should show its parse error:\n%s", got)
	}
}

func TestProjectViewerNextPrevMovesProjectSelectionAndClamps(t *testing.T) {
	m, first := openProjectViewerOnFixtures(t)
	m, paths := withSecondProject(t, m, first)
	if m.mode != modeProjectView || m.taskViewPath != first {
		t.Fatalf("refresh moved the viewer: mode %v, path %q", m.mode, m.taskViewPath)
	}
	start := slices.Index(paths, first)
	other := paths[1-start]
	key, back := "n", "p"
	if start == 1 {
		key, back = "p", "n"
	}
	m = pressKeys(t, m, key)
	if m.taskViewPath != other || m.projSel != other {
		t.Fatalf("after %s: viewer %q / projSel %q, want both %q", key, m.taskViewPath, m.projSel, other)
	}
	m = pressKeys(t, m, key)
	if m.taskViewPath != other {
		t.Errorf("%s past the end: viewer %q, want it clamped at %q", key, m.taskViewPath, other)
	}
	m = pressKeys(t, m, back, back)
	if m.taskViewPath != first || m.projSel != first {
		t.Errorf("%s back: viewer %q / projSel %q, want %q", back, m.taskViewPath, m.projSel, first)
	}
	m = pressKeys(t, m, "esc")
	if m.projSel != first {
		t.Errorf("Work streams selection after closing = %q, want %q", m.projSel, first)
	}
}

func TestProjectViewerProjectDisappearsWhileOpen(t *testing.T) {
	m, first := openProjectViewerOnFixtures(t)
	m, _ = withSecondProject(t, m, first)
	views := slices.DeleteFunc(slices.Clone(m.projects), func(v ProjectView) bool { return v.Path == first })
	next, _ := m.Update(projectsMsg{views: views})
	m = next.(model)
	if m.mode != modeProjectView {
		t.Fatalf("mode = %v; the viewer should stay open and say the project is gone", m.mode)
	}
	if v := ansi.Strip(m.View()); !strings.Contains(v, "work stream no longer exists") {
		t.Errorf("view should say the work stream no longer exists:\n%s", v)
	}
	m = pressKeys(t, m, "j", "r", "r", "n")
	if _, ok := m.viewedProject(); !ok {
		t.Errorf("n should move to an existing work stream; viewer on %q", m.taskViewPath)
	}
	if m = pressKeys(t, m, "esc"); m.mode != modeNormal {
		t.Errorf("esc should still close the viewer")
	}
}

func TestProjectViewerYCopiesRawYAML(t *testing.T) {
	var buf bytes.Buffer
	prev := clipboardOut
	clipboardOut = &buf
	t.Cleanup(func() { clipboardOut = prev })
	t.Setenv("TMUX", "")
	t.Setenv("STY", "")

	m, path := openProjectViewerOnFixtures(t)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	m = pressKeys(t, m, "y")
	if !strings.Contains(buf.String(), base64.StdEncoding.EncodeToString(raw)) {
		t.Errorf("clipboard sequence %q does not carry the file contents", buf.String())
	}
	if m.taskViewErr != "" || !strings.Contains(m.taskViewMsg, "copied project.yaml") {
		t.Errorf("msg = %q, err = %q", m.taskViewMsg, m.taskViewErr)
	}
}

func TestProjectViewerEOpensEditorThroughInjectableCommand(t *testing.T) {
	var gotPath string
	prev := taskEditorCommand
	taskEditorCommand = func(path string) *exec.Cmd {
		gotPath = path
		return exec.Command("true")
	}
	t.Cleanup(func() { taskEditorCommand = prev })

	m, path := openProjectViewerOnFixtures(t)
	next, cmd := m.Update(viewerKey("e"))
	m = next.(model)
	if cmd == nil {
		t.Fatal("e should return an exec command")
	}
	if gotPath != path {
		t.Errorf("editor command built for %q, want %q", gotPath, path)
	}
	next, _ = m.Update(taskEditorDoneMsg{err: os.ErrPermission})
	m = next.(model)
	if m.mode != modeProjectView || !strings.Contains(m.taskViewErr, "editor") {
		t.Errorf("after the editor fails: mode %v, err %q", m.mode, m.taskViewErr)
	}
}

func TestProjectViewerHidesStatusPanel(t *testing.T) {
	m, _, _ := withTaskFixtures(t)
	m = focusPane(t, m, paneProjects)
	const sig = "─ work stream: proj"
	if !strings.Contains(ansi.Strip(m.View()), sig) {
		t.Fatalf("precondition: the normal view shows the status panel:\n%s", ansi.Strip(m.View()))
	}
	m = pressKeys(t, m, "enter")
	if out := ansi.Strip(m.View()); strings.Contains(out, sig) {
		t.Errorf("project viewer shows the status panel:\n%s", out)
	}
}

func TestProjectsPaneFooterAdvertisesEnter(t *testing.T) {
	m, _, _ := withTaskFixtures(t)
	m = focusPane(t, m, paneProjects)
	if f := ansi.Strip(m.renderFooter()); !strings.Contains(f, "enter: view work stream") {
		t.Errorf("Work streams pane footer should advertise enter: %s", f)
	}
}
