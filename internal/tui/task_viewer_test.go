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

	"github.com/slimslenderslacks/work/internal/task"
)

func viewerKey(s string) tea.KeyMsg {
	switch s {
	case "enter":
		return tea.KeyMsg{Type: tea.KeyEnter}
	case "esc":
		return tea.KeyMsg{Type: tea.KeyEsc}
	}
	return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(s)}
}

func pressKeys(t *testing.T, m model, keys ...string) model {
	t.Helper()
	for _, k := range keys {
		next, _ := m.Update(viewerKey(k))
		m = next.(model)
	}
	return m
}

// openViewerOnFixtures is withTaskFixtures with the Tasks pane focused and the
// viewer opened on its first row.
func openViewerOnFixtures(t *testing.T) (m model, first, second string) {
	t.Helper()
	m, first, second = withTaskFixtures(t)
	m = focusPane(t, m, paneTasks)
	m = pressKeys(t, m, "enter")
	if m.mode != modeTaskView {
		t.Fatalf("enter on the Tasks pane: mode = %v, want modeTaskView", m.mode)
	}
	if m.taskViewPath != first {
		t.Fatalf("viewer on %q, want the selected task %q", m.taskViewPath, first)
	}
	return m, first, second
}

func TestTaskViewerOpensAndClosesBackToPreviousMode(t *testing.T) {
	for _, closeKey := range []string{"esc", "enter"} {
		t.Run(closeKey, func(t *testing.T) {
			m, _, _ := openViewerOnFixtures(t)
			if m.taskViewPrevMode != modeNormal {
				t.Fatalf("prev mode = %v, want modeNormal", m.taskViewPrevMode)
			}
			if v := ansi.Strip(m.View()); !strings.Contains(v, "Task beta") || !strings.Contains(v, "esc/enter close") {
				t.Errorf("viewer header missing title or close hint:\n%s", v)
			}
			m = pressKeys(t, m, closeKey)
			if m.mode != modeNormal {
				t.Errorf("after %s: mode = %v, want modeNormal", closeKey, m.mode)
			}
			if m.focus != paneTasks {
				t.Errorf("after %s: focus = %v, want the Tasks pane back", closeKey, m.focus)
			}
		})
	}
}

func TestEnterOnTasksPaneWithNoTaskDoesNothing(t *testing.T) {
	m := newModel(nil, make(<-chan []SessionView), &fakeAttacher{})
	m = focusPane(t, m, paneTasks)
	m = pressKeys(t, m, "enter")
	if m.mode != modeNormal {
		t.Errorf("mode = %v, want modeNormal with no task selected", m.mode)
	}
}

func TestTaskViewerNextPrevMovesTasksSelectionAndClamps(t *testing.T) {
	m, first, second := openViewerOnFixtures(t)
	m = pressKeys(t, m, "n")
	if m.taskViewPath != second || m.taskSel != second {
		t.Fatalf("after n: viewer %q / taskSel %q, want both %q", m.taskViewPath, m.taskSel, second)
	}
	if m.mode != modeTaskView {
		t.Fatalf("n left the viewer")
	}
	m = pressKeys(t, m, "n")
	if m.taskViewPath != second {
		t.Errorf("n past the last task: viewer %q, want it clamped at %q", m.taskViewPath, second)
	}
	m = pressKeys(t, m, "p", "p")
	if m.taskViewPath != first || m.taskSel != first {
		t.Errorf("p past the first task: viewer %q / taskSel %q, want %q", m.taskViewPath, m.taskSel, first)
	}
	m = pressKeys(t, m, "esc")
	if m.taskSel != first {
		t.Errorf("Tasks pane selection after closing = %q, want %q", m.taskSel, first)
	}
}

func TestTaskViewerRawToggle(t *testing.T) {
	m, first, _ := openViewerOnFixtures(t)
	raw, err := os.ReadFile(first)
	if err != nil {
		t.Fatal(err)
	}
	if v := ansi.Strip(m.View()); !strings.Contains(v, "attempts") || strings.Contains(v, "depends_on:") {
		t.Fatalf("formatted view should show labels, not YAML keys:\n%s", v)
	}
	m = pressKeys(t, m, "r")
	if !m.taskViewRaw || m.taskViewRawText != string(raw) {
		t.Fatalf("r should switch to the raw file; raw=%v text=%q", m.taskViewRaw, m.taskViewRawText)
	}
	if v := ansi.Strip(m.View()); !strings.Contains(v, "depends_on:") || !strings.Contains(v, "(raw)") {
		t.Errorf("raw view should show the file's YAML:\n%s", v)
	}

	// The raw view re-reads the file when a refresh arrives.
	if err := os.WriteFile(first, append(raw, []byte("# edited\n")...), 0o644); err != nil {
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

func TestTaskViewFormattedOmitsEmptyFields(t *testing.T) {
	bare := TaskView{Name: "bare", Status: task.StatusReady, Path: "/x/bare.yaml"}
	got := ansi.Strip(strings.Join(taskViewFormatted(bare, []TaskView{bare}, 100, time.Now()), "\n"))
	for _, absent := range []string{"Description", "Failure reason", "Blocked reason", "Summary", "Commits", "Created files", "Static MCPs", "Policies", "Touches", "depends on", "worktree", "task branch", "completed at"} {
		if strings.Contains(got, absent) {
			t.Errorf("empty field %q should be omitted:\n%s", absent, got)
		}
	}
	if !strings.Contains(got, "default") || !strings.Contains(got, task.HarnessDefault) {
		t.Errorf("model/harness should fall back to the defaults:\n%s", got)
	}

	full := bare
	full.Description = "do the thing"
	full.FailureReason = "it broke"
	full.Summary = "did it"
	full.RequestedModel, full.ResolvedModel = "default", "claude-opus-5-5"
	full.DependsOn = []string{"done-dep", "open-dep"}
	full.TaskBranch = "wm/b/bare"
	full.Commits = []task.Commit{{Repo: "work", Hash: "abc123"}}
	full.Touches = []string{"work/internal/**"}
	tasks := []TaskView{full, {Name: "done-dep", Status: task.StatusCommitted}, {Name: "open-dep", Status: task.StatusRunning}}
	got = ansi.Strip(strings.Join(taskViewFormatted(full, tasks, 100, time.Now()), "\n"))
	for _, want := range []string{"Description", "do the thing", "Failure reason", "it broke", "Summary", "did it",
		"default → claude-opus-5-5", "done-dep ✓", "open-dep (running)", "1 pending", "wm/b/bare", "abc123", "work/internal/**"} {
		if !strings.Contains(got, want) {
			t.Errorf("formatted view missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "Blocked reason") {
		t.Errorf("empty blocked_reason should still be omitted:\n%s", got)
	}
}

func TestTaskViewerTaskDisappearsWhileOpen(t *testing.T) {
	m, first, _ := openViewerOnFixtures(t)
	views := slices.Clone(m.projects)
	views[0].Tasks = slices.DeleteFunc(slices.Clone(views[0].Tasks), func(t TaskView) bool { return t.Path == first })
	next, _ := m.Update(projectsMsg{views: views})
	m = next.(model)
	if m.mode != modeTaskView {
		t.Fatalf("mode = %v; the viewer should stay open and say the task is gone", m.mode)
	}
	if v := ansi.Strip(m.View()); !strings.Contains(v, "task no longer exists") {
		t.Errorf("view should say the task no longer exists:\n%s", v)
	}
	// Keys still work, and n moves on to a task that does exist.
	m = pressKeys(t, m, "j", "r", "r", "n")
	if _, ok := m.viewedTask(); !ok {
		t.Errorf("n should move to an existing task; viewer on %q", m.taskViewPath)
	}
	if m = pressKeys(t, m, "esc"); m.mode != modeNormal {
		t.Errorf("esc should still close the viewer")
	}
}

func TestTaskViewerYCopiesRawYAML(t *testing.T) {
	var buf bytes.Buffer
	prev := clipboardOut
	clipboardOut = &buf
	t.Cleanup(func() { clipboardOut = prev })
	t.Setenv("TMUX", "")
	t.Setenv("STY", "")

	m, first, _ := openViewerOnFixtures(t)
	raw, err := os.ReadFile(first)
	if err != nil {
		t.Fatal(err)
	}
	m = pressKeys(t, m, "y")
	if !strings.Contains(buf.String(), base64.StdEncoding.EncodeToString(raw)) {
		t.Errorf("clipboard sequence %q does not carry the file contents", buf.String())
	}
	if m.taskViewErr != "" || !strings.Contains(m.taskViewMsg, "copied") {
		t.Errorf("msg = %q, err = %q", m.taskViewMsg, m.taskViewErr)
	}
}

func TestTaskViewerEOpensEditorThroughInjectableCommand(t *testing.T) {
	var gotPath string
	prev := taskEditorCommand
	taskEditorCommand = func(path string) *exec.Cmd {
		gotPath = path
		return exec.Command("true")
	}
	t.Cleanup(func() { taskEditorCommand = prev })

	m, first, _ := openViewerOnFixtures(t)
	next, cmd := m.Update(viewerKey("e"))
	m = next.(model)
	if cmd == nil {
		t.Fatal("e should return an exec command")
	}
	if gotPath != first {
		t.Errorf("editor command built for %q, want %q", gotPath, first)
	}
	next, _ = m.Update(taskEditorDoneMsg{err: os.ErrPermission})
	m = next.(model)
	if m.mode != modeTaskView || !strings.Contains(m.taskViewErr, "editor") {
		t.Errorf("after the editor fails: mode %v, err %q", m.mode, m.taskViewErr)
	}
}

func TestEditorCommandFallbackOrder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.yaml")
	cases := []struct {
		env  map[string]string
		want []string
	}{
		{map[string]string{"EDITOR": "vim", "PAGER": "more"}, []string{"vim", path}},
		{map[string]string{"EDITOR": "code -w"}, []string{"code", "-w", path}},
		{map[string]string{"EDITOR": "  ", "PAGER": "more"}, []string{"more", path}},
		{map[string]string{}, []string{"less", path}},
	}
	for _, c := range cases {
		cmd := editorCommand(path, func(k string) string { return c.env[k] })
		if !slices.Equal(cmd.Args, c.want) {
			t.Errorf("env %v: args = %v, want %v", c.env, cmd.Args, c.want)
		}
	}
}

func TestTasksPaneFooterAdvertisesEnter(t *testing.T) {
	m, _, _ := withTaskFixtures(t)
	m = focusPane(t, m, paneTasks)
	if f := ansi.Strip(m.renderFooter()); !strings.Contains(f, "enter: view task") {
		t.Errorf("Tasks pane footer should advertise enter: %s", f)
	}
}

func TestTaskViewEqualSeesViewerFields(t *testing.T) {
	base := TaskView{Name: "a"}
	for name, mod := range map[string]func(*TaskView){
		"description":    func(v *TaskView) { v.Description = "x" },
		"failure_reason": func(v *TaskView) { v.FailureReason = "x" },
		"blocked_reason": func(v *TaskView) { v.BlockedReason = "x" },
		"summary":        func(v *TaskView) { v.Summary = "x" },
		"task_branch":    func(v *TaskView) { v.TaskBranch = "x" },
		"resolved_model": func(v *TaskView) { v.ResolvedModel = "x" },
		"harness":        func(v *TaskView) { v.RequestedHarness = "x" },
		"created_files":  func(v *TaskView) { v.CreatedFiles = []string{"x"} },
		"touches empty":  func(v *TaskView) { v.Touches = []string{} },
		"touches":        func(v *TaskView) { v.Touches = []string{"x"} },
	} {
		changed := base
		mod(&changed)
		if taskViewEqual(base, changed) {
			t.Errorf("taskViewEqual should notice a change to %s", name)
		}
	}
}

func TestScanFillsViewerFields(t *testing.T) {
	_, first, _ := withTaskFixtures(t)
	touches := []string{"work/**"}
	if err := task.Save(first, &task.Task{
		Name: "beta", Status: task.StatusFailed, Description: "desc", FailureReason: "boom",
		Summary: "sum", TaskBranch: "wm/x/beta", CreatedFiles: []string{"notes.md"}, Touches: &touches,
		Model: "opus", ResolvedModel: "claude-opus-5-5", Harness: "h", ResolvedHarness: "img",
	}); err != nil {
		t.Fatal(err)
	}
	views, err := ScanProjects([]string{filepath.Dir(filepath.Dir(filepath.Dir(first)))})
	if err != nil {
		t.Fatal(err)
	}
	i := taskIndex(views[0].Tasks, first)
	if i < 0 {
		t.Fatal("task not scanned")
	}
	v := views[0].Tasks[i]
	if v.Description != "desc" || v.FailureReason != "boom" || v.Summary != "sum" || v.TaskBranch != "wm/x/beta" ||
		!slices.Equal(v.CreatedFiles, []string{"notes.md"}) || !slices.Equal(v.Touches, touches) ||
		v.RequestedModel != "opus" || v.ResolvedModel != "claude-opus-5-5" || v.RequestedHarness != "h" || v.ResolvedHarness != "img" {
		t.Errorf("scan did not fill the viewer fields: %+v", v)
	}
}
