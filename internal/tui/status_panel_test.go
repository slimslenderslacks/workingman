package tui

import (
	"encoding/json"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"

	"github.com/slimslenderslacks/work/internal/project"
	"github.com/slimslenderslacks/work/internal/task"
)

// statusPanelTestModel is a sized, loaded model with one work stream (two
// tasks) and one sandboxed agent, focused on the gallery.
func statusPanelTestModel() model {
	m := newModel(nil, nil, &fakeAttacher{})
	m.width, m.height = 160, 40
	m.loaded = true
	m.sessLoaded = true
	m.projects = []ProjectView{{
		Name: "alpha", Path: "/a/project.yaml", Status: project.Status("blocked"),
		BlockedReason: "needs\nan operator answer",
		Branch:        "alpha-branch",
		Repos:         []project.Repo{{Org: "acme", Name: "api"}, {Org: "acme", Name: "web"}},
		TaskCounts:    map[task.Status]int{task.StatusRunning: 1, task.StatusCommitted: 2},
		Tasks: []TaskView{
			{Name: "scaffold", Path: "/a/tasks/scaffold.yaml", Status: task.StatusCommitted},
			{
				Name: "wire-api", Path: "/a/tasks/wire-api.yaml", Status: task.StatusRunning,
				Attempts: 2, DependsOn: []string{"scaffold"}, Model: "claude-opus-5-5",
				FailureReason: "tests\nfailed",
				Touches:       []string{"api/**", "web/client.go"},
				Summary:       "\nWired the API client.\nSecond line.",
			},
		},
	}}
	m.projSel = "/a/project.yaml"
	m.taskSel = "/a/tasks/wire-api.yaml"
	m.sessions = []SessionView{{
		ID: "s", AgentName: "task", Project: "alpha", TaskName: "wire-api", Status: "running",
		SandboxName: "alpha-wire-api", Harness: "slimslenderslacks/claude-code-acp:0.90.0",
		Model: "claude-opus-5-5", Mounts: []string{"/ws/alpha", "/orch/alpha:ro"},
		MCPs: []string{"github", "gmail"}, MCPDynamic: true,
		Prompt: "a1b2c3d4e5f6", CustomPrompt: true,
	}}
	m.sessSel = "s"
	return m
}

// panelText renders the status panel with styling stripped.
func panelText(m model) string {
	return ansi.Strip(m.renderStatusPanel(m.width))
}

func assertContainsAll(t *testing.T, got string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(got, w) {
			t.Errorf("missing %q; got:\n%s", w, got)
		}
	}
}

func TestStatusPanelShowsSelectedAgent(t *testing.T) {
	m := focusSessionsPane(t, statusPanelTestModel())
	assertContainsAll(t, panelText(m),
		"─ agent: task ",
		"status: ● running",
		"project: alpha",
		"task: wire-api",
		"sandbox: alpha-wire-api",
		"harness: claude-code-acp:0.90.0",
		"model: claude-opus-5-5",
		"prompt: a1b2c3d4e5f6 · custom prompt",
		"mounts: alpha, alpha:ro",
		"mcps: github, gmail",
		"dynamic: on",
	)
}

// Fields that don't apply to a session are left out, not dashed.
func TestStatusPanelAgentOmitsEmptyFields(t *testing.T) {
	m := focusSessionsPane(t, statusPanelTestModel())
	m.sessions = []SessionView{{ID: "s", AgentName: "wolf", Project: "alpha", Status: "running", Interactive: true}}
	got := panelText(m)
	for _, gone := range []string{"sandbox:", "harness:", "prompt:", "mounts:", "mcps:", "dynamic:", "task:", "—  │"} {
		if strings.Contains(got, gone) {
			t.Errorf("panel should leave out %q; got:\n%s", gone, got)
		}
	}
	assertContainsAll(t, got, "─ agent: wolf"+interactiveBadge, "project: alpha")
}

func TestStatusPanelShowsSelectedProject(t *testing.T) {
	for _, p := range []pane{paneProjects, paneProjectDetail} {
		m := statusPanelTestModel()
		m.focus = p
		assertContainsAll(t, panelText(m),
			"─ work stream: alpha ",
			"status: blocked",
			"blocked: needs an operator answer",
			"branch: alpha-branch",
			"repos: acme/api, acme/web",
			"tasks: 1 running, 2 committed",
			"running: wire-api",
		)
	}
}

func TestStatusPanelShowsProjectLoadError(t *testing.T) {
	m := statusPanelTestModel()
	m.projects = []ProjectView{{Name: "alpha", Path: "/a/project.yaml", LoadErr: "yaml: line 3: bad"}}
	assertContainsAll(t, panelText(m), "─ work stream: alpha", "parse error: yaml: line 3: bad")
}

func TestStatusPanelShowsSelectedTask(t *testing.T) {
	m := statusPanelTestModel()
	m.focus = paneTasks
	got := panelText(m)
	assertContainsAll(t, got,
		"─ task: wire-api ",
		"status: running",
		"attempts: 2",
		"depends on: scaffold ✓",
		"failure: tests failed",
		"model: claude-opus-5-5",
		"touches: api/**, web/client.go",
		"summary: Wired the API client.",
	)
	if strings.Contains(got, "Second line") {
		t.Errorf("only the summary's first line belongs in the panel; got:\n%s", got)
	}
}

// Before a task has a summary, its description's first line stands in.
func TestStatusPanelTaskFallsBackToDescription(t *testing.T) {
	m := statusPanelTestModel()
	m.focus = paneTasks
	m.projects[0].Tasks[1].Summary = ""
	m.projects[0].Tasks[1].Description = "Wire the API.\nMore detail."
	assertContainsAll(t, panelText(m), "description: Wire the API.")
}

func TestStatusPanelPlaceholderWhenNothingSelected(t *testing.T) {
	cases := []struct {
		focus pane
		want  string
	}{
		{paneSessions, "(no agent selected)"},
		{paneProjects, "(no work stream selected)"},
		{paneTasks, "(no task selected)"},
	}
	for _, c := range cases {
		m := newModel(nil, nil, nil)
		m.width, m.height = 100, 30
		m.focus = c.focus
		if got := panelText(m); !strings.Contains(got, c.want) {
			t.Errorf("focus %v: panel missing placeholder %q; got:\n%s", c.focus, c.want, got)
		}
	}
}

// The panel is exactly statusPanelHeight lines, none wider than the
// terminal, however long the selection's values are.
func TestStatusPanelFitsWidth(t *testing.T) {
	long := strings.Repeat("very-long-value-", 30)
	for _, width := range []int{minTerminalWidth, 40, 80, 200} {
		for _, p := range []pane{paneSessions, paneProjects, paneTasks} {
			m := statusPanelTestModel()
			m.width = width
			m.focus = p
			m.sessions[0].SandboxName = long
			m.projects[0].BlockedReason = long
			m.projects[0].Tasks[1].FailureReason = long
			out := m.renderStatusPanel(width)
			if got := lipgloss.Height(out); got != statusPanelHeight {
				t.Errorf("width %d focus %v: panel height = %d, want %d", width, p, got, statusPanelHeight)
			}
			for _, line := range strings.Split(out, "\n") {
				if w := lipgloss.Width(line); w > width {
					t.Errorf("width %d focus %v: line %q is %d wide", width, p, ansi.Strip(line), w)
				}
			}
			if rule := strings.Split(out, "\n")[0]; lipgloss.Width(rule) != width {
				t.Errorf("width %d: rule is %d wide, want the full width", width, lipgloss.Width(rule))
			}
		}
	}
}

func TestLayoutStatusFieldsWrapsThenTruncates(t *testing.T) {
	fields := []statusField{
		{key: "a", value: "1111"},
		{key: "skip", value: ""},
		{key: "b", value: "2222"},
		{key: "c", value: "3333"},
		{key: "d", value: "4444"},
	}
	// "a: 1111 │ b: 2222" is 17 columns, so c wraps to line 2 and d, with
	// no line left, is cut off the end of it.
	lines := layoutStatusFields(fields, 18, 2)
	if len(lines) != 2 {
		t.Fatalf("lines = %q, want 2", lines)
	}
	if got := ansi.Strip(lines[0]); got != "a: 1111 │ b: 2222" {
		t.Errorf("line 0 = %q", got)
	}
	if got := ansi.Strip(lines[1]); got != "c: 3333 │ d: 4444" {
		t.Errorf("line 1 = %q", got)
	}
	lines = layoutStatusFields(fields, 12, 2)
	if got := ansi.Strip(lines[1]); got != "b: 2222 │ c…" {
		t.Errorf("last line should end in an ellipsis; got %q", got)
	}
	for _, l := range lines {
		if lipgloss.Width(l) > 12 {
			t.Errorf("line %q wider than 12", ansi.Strip(l))
		}
	}
	if got := layoutStatusFields(fields, 200, 2); len(got) != 1 || strings.Contains(ansi.Strip(got[0]), "skip") {
		t.Errorf("wide layout = %q, want one line without the empty field", got)
	}
}

// The columns, the panel and the footer add up to the terminal height, and
// the panel is only dropped when the body would get shorter than one row of
// work-stream cards.
func TestLayoutReservesStatusPanelRows(t *testing.T) {
	for h := minTerminalHeight; h <= 60; h++ {
		m := statusPanelTestModel()
		m.height = h
		l := m.computeLayout()
		if got := l.bodyH + l.statusH + 1; got != h {
			t.Errorf("height %d: bodyH %d + statusH %d + footer = %d", h, l.bodyH, l.statusH, got)
		}
		wantPanel := h-1-statusPanelHeight >= statusPanelMinBodyHeight
		if (l.statusH > 0) != wantPanel {
			t.Errorf("height %d: statusH = %d, want panel=%v", h, l.statusH, wantPanel)
		}
		if l.tasksH > 0 && l.projectsH+l.tasksH != l.bodyH {
			t.Errorf("height %d: center column %d+%d != bodyH %d", h, l.projectsH, l.tasksH, l.bodyH)
		}
		if l.sessionsH > 0 && l.sessionsH != l.bodyH {
			t.Errorf("height %d: sessionsH %d != bodyH %d", h, l.sessionsH, l.bodyH)
		}
	}
}

// The rendered view fills the terminal exactly, panel included, in the
// normal and the zoomed layouts, and never overflows its width.
func TestViewWithStatusPanelFitsTerminal(t *testing.T) {
	for _, zoomed := range []bool{false, true} {
		for _, size := range [][2]int{{80, 24}, {160, 40}, {200, 14}, {100, 13}} {
			m := statusPanelTestModel()
			m.width, m.height = size[0], size[1]
			m.zoomed = zoomed
			out := m.View()
			if got := lipgloss.Height(out); got != m.height {
				t.Errorf("zoomed=%v %dx%d: view height = %d", zoomed, size[0], size[1], got)
			}
			for _, line := range strings.Split(out, "\n") {
				if w := lipgloss.Width(line); w > m.width {
					t.Errorf("zoomed=%v %dx%d: line %d wide: %q", zoomed, size[0], size[1], w, ansi.Strip(line))
				}
			}
			hasPanel := strings.Contains(ansi.Strip(out), "─ work stream: alpha")
			if want := statusPanelRows(m.height) > 0; hasPanel != want {
				t.Errorf("zoomed=%v %dx%d: panel shown = %v, want %v", zoomed, size[0], size[1], hasPanel, want)
			}
		}
	}
}

// Zoomed, the Tasks pane is the body above the panel, so paging uses the
// height it's really drawn at.
func TestZoomedTasksHeightLeavesRoomForPanel(t *testing.T) {
	m := statusPanelTestModel()
	m.focus = paneTasks
	m.zoomed = true
	if got, want := m.tasksPaneHeight(), m.height-1-statusPanelHeight; got != want {
		t.Errorf("tasksPaneHeight = %d, want %d", got, want)
	}
}

// Full-screen modes and modals take the whole window: no panel.
func TestStatusPanelHiddenInFullScreenModes(t *testing.T) {
	const sig = "─ work stream: alpha"
	cases := map[string]func(m model) model{
		"command picker": func(m model) model { m.mode = modeCommandPicker; return m },
		"inbox":          func(m model) model { m.mode = modeInbox; return m },
		"task viewer": func(m model) model {
			m.mode = modeTaskView
			m.taskViewPath = "/a/tasks/wire-api.yaml"
			return m
		},
		"acp view": func(m model) model { m.showACP = true; return m },
	}
	if !strings.Contains(ansi.Strip(statusPanelTestModel().View()), sig) {
		t.Fatal("precondition: the normal view shows the panel")
	}
	for name, set := range cases {
		if out := ansi.Strip(set(statusPanelTestModel()).View()); strings.Contains(out, sig) {
			t.Errorf("%s: view shows the status panel:\n%s", name, out)
		}
	}
}

// The panel follows focus: moving the selection in the focused pane changes
// what it shows.
func TestStatusPanelFollowsSelection(t *testing.T) {
	m := statusPanelTestModel()
	m.focus = paneTasks
	m = pressKey(m, "k")
	if got := panelText(m); !strings.Contains(got, "─ task: scaffold") {
		t.Errorf("after k, panel should show scaffold; got:\n%s", got)
	}
}

// With the panel taking rows from the column, mouse clicks on the session
// boxes still land on the box drawn there, and clicks on the panel itself do
// nothing.
func TestMouseHitTestingWithStatusPanel(t *testing.T) {
	att := &fakeAttacher{}
	m := statusPanelTestModel()
	m.attacher = att
	m.width, m.height = 120, 24
	for i := 0; i < 8; i++ {
		id := string(rune('a' + i))
		m.sessions = append(m.sessions, SessionView{ID: id, AgentName: "task", TabName: "tab-" + id})
	}
	l := m.computeLayout()
	if l.statusH == 0 || l.leftW == 0 {
		t.Fatalf("precondition: want panel and sessions column, got %+v", l)
	}
	// Every visible box fits in the shortened column.
	if n := sessionBoxMaxRows(l.sessionsH); paneChromeRows+n*sessionBoxHeight > l.sessionsH || n < 1 {
		t.Fatalf("%d boxes do not fit a %d-row column", n, l.sessionsH)
	}

	click := func(m model, x, y int) (model, tea.Cmd) {
		next, cmd := m.Update(tea.MouseMsg{X: x, Y: y, Action: tea.MouseActionPress, Button: tea.MouseButtonLeft})
		return next.(model), cmd
	}

	// Box 1 (second visible box, no scrolling with the first selected).
	got, cmd := click(m, 3, 1+sessionBoxHeight)
	_ = runCmd(t, cmd)
	if got.sessSel != m.sessions[1].ID {
		t.Errorf("click on box 1 selected %q, want %q", got.sessSel, m.sessions[1].ID)
	}

	// The panel's rows and the footer: no focus change, no attach.
	att.targets = nil
	for y := l.bodyH; y < m.height; y++ {
		for _, x := range []int{3, l.leftW + 3} {
			got, cmd := click(m, x, y)
			_ = runCmd(t, cmd)
			if got.focus != m.focus || got.sessSel != m.sessSel {
				t.Errorf("click at (%d,%d) on the panel/footer changed focus/selection", x, y)
			}
		}
	}
	if len(att.targets) != 0 {
		t.Errorf("clicks on the panel attached %v", att.targets)
	}
}

// A session on the embedded defaults shows its version without the mark,
// and the API's session view carries both into the pane.
func TestSessionPromptLabel(t *testing.T) {
	if got := sessionPromptLabel(SessionView{Prompt: "a1b2c3d4e5f6"}); got != "a1b2c3d4e5f6" {
		t.Errorf("embedded label = %q", got)
	}
	var w wireSession
	if err := json.Unmarshal([]byte(`{"id":"x","kind":"workingman","prompt_version":"a1b2c3d4e5f6","prompt_custom":true}`), &w); err != nil {
		t.Fatal(err)
	}
	if v := sessionViewOf(&w); v.Prompt != "a1b2c3d4e5f6" || !v.CustomPrompt {
		t.Errorf("view = %+v", v)
	}
}
