package tui

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/slimslenderslacks/work/internal/task"
)

// The task viewer is the full-screen view of one task.yaml, opened with enter
// on the Tasks pane and closed with esc or enter, which return to the mode it
// was opened from (taskViewPrevMode). Its formatted view renders from the
// TaskView the TUI already refreshes, so it follows an agent rewriting the
// file; the raw view (`r`) shows the file itself, re-read on every refresh.

// taskEditorCommand builds the command `e` runs on a task file. A var so tests
// can see the command without spawning an editor.
var taskEditorCommand = func(path string) *exec.Cmd {
	return editorCommand(path, os.Getenv)
}

// editorCommand is $EDITOR on path, falling back to $PAGER and then `less`.
// The variable is split on spaces so "code -w" works.
func editorCommand(path string, getenv func(string) string) *exec.Cmd {
	argv := []string{"less"}
	for _, env := range []string{"EDITOR", "PAGER"} {
		if f := strings.Fields(getenv(env)); len(f) > 0 {
			argv = f
			break
		}
	}
	return exec.Command(argv[0], append(argv[1:], path)...)
}

// taskEditorDoneMsg is sent when the editor `e` started exits and the TUI
// resumes.
type taskEditorDoneMsg struct{ err error }

// openTaskViewer switches to the viewer on the selected task, remembering the
// mode to return to. A no-op with no task selected.
func (m model) openTaskViewer() model {
	if m.taskSel == "" {
		return m
	}
	m.taskViewPrevMode = m.mode
	m.mode = modeTaskView
	m.pendingKey = ""
	m.statusMsg = ""
	return m.showTaskInViewer(m.taskSel)
}

// showTaskInViewer points the viewer at path, from the top.
func (m model) showTaskInViewer(path string) model {
	m.taskViewPath = path
	m.taskViewScroll = 0
	m.taskViewMsg, m.taskViewErr = "", ""
	return m.reloadTaskViewRaw()
}

// closeTaskViewer returns to the mode the viewer was opened from.
func (m model) closeTaskViewer() model {
	m.mode = m.taskViewPrevMode
	m.taskViewPath = ""
	m.taskViewRawText, m.taskViewRawErr = "", ""
	m.taskViewMsg, m.taskViewErr = "", ""
	return m
}

// reloadTaskViewRaw re-reads the viewed file for the raw view. Only done while
// the raw view is showing; the formatted view needs no disk access.
func (m model) reloadTaskViewRaw() model {
	m.taskViewRawText, m.taskViewRawErr = "", ""
	if !m.taskViewRaw || m.taskViewPath == "" {
		return m
	}
	b, err := os.ReadFile(m.taskViewPath)
	if err != nil {
		m.taskViewRawErr = err.Error()
		return m
	}
	m.taskViewRawText = string(b)
	return m
}

// viewedTask is the TaskView the viewer is on; false once the task has left
// the snapshot (archived, renamed or deleted).
func (m model) viewedTask() (TaskView, bool) {
	for _, t := range m.selectedProjectTasks() {
		if t.Path == m.taskViewPath {
			return t, true
		}
	}
	return TaskView{}, false
}

// handleTaskViewKey processes a keystroke in the task viewer.
func (m model) handleTaskViewKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	m.taskViewMsg, m.taskViewErr = "", ""
	bodyH := m.taskViewBodyHeight()
	maxTop := max(len(m.taskViewLines(m.taskViewWrapWidth()))-bodyH, 0)
	switch msg.String() {
	case "esc", "enter":
		return m.closeTaskViewer(), nil
	case "j":
		m.taskViewScroll = min(m.taskViewScroll+1, maxTop)
	case "k":
		m.taskViewScroll = max(m.taskViewScroll-1, 0)
	case "ctrl+f":
		m.taskViewScroll = min(m.taskViewScroll+acpPageRows(bodyH), maxTop)
	case "ctrl+b":
		m.taskViewScroll = max(m.taskViewScroll-acpPageRows(bodyH), 0)
	case "n", "p":
		delta := 1
		if msg.String() == "p" {
			delta = -1
		}
		next := moveTaskSelection(m.selectedProjectTasks(), m.taskSel, delta)
		if next == "" {
			break
		}
		m.taskSel = next
		if next != m.taskViewPath {
			m = m.showTaskInViewer(next)
		}
	case "r":
		m.taskViewRaw = !m.taskViewRaw
		m.taskViewScroll = 0
		m = m.reloadTaskViewRaw()
	case "y":
		b, err := os.ReadFile(m.taskViewPath)
		if err == nil {
			err = copyToClipboard(string(b))
		}
		if err != nil {
			m.taskViewErr = "copy: " + err.Error()
			break
		}
		m.taskViewMsg = "copied " + filepath.Base(m.taskViewPath) + " to the clipboard"
	case "e":
		if _, err := os.Stat(m.taskViewPath); err != nil {
			m.taskViewErr = "edit: " + err.Error()
			break
		}
		return m, tea.ExecProcess(taskEditorCommand(m.taskViewPath), func(err error) tea.Msg {
			return taskEditorDoneMsg{err: err}
		})
	}
	return m, nil
}

// handleTaskEditorDone reports an editor failure and picks up any edit in the
// raw view.
func (m model) handleTaskEditorDone(msg taskEditorDoneMsg) model {
	if msg.err != nil {
		m.taskViewErr = "editor: " + msg.err.Error()
	}
	return m.reloadTaskViewRaw()
}

// --- rendering ----------------------------------------------------------------

// taskViewChromeRows is the title, two rules, the message line and the hint.
const taskViewChromeRows = 5

// taskViewBodyHeight is the body's row budget. Like the inbox the view stays
// one row short of the terminal.
func (m model) taskViewBodyHeight() int {
	return max(m.height-taskViewChromeRows-1, 1)
}

func (m model) taskViewWrapWidth() int { return max(m.width-1, 1) }

// taskViewLines is the body: the raw file in the raw view, else the formatted
// fields. Both say so when the task has gone.
func (m model) taskViewLines(width int) []string {
	t, ok := m.viewedTask()
	if !ok {
		return []string{statusErrStyle.Render(truncate("task no longer exists (archived or renamed)", width)),
			dimStyle.Render(truncate(m.taskViewPath, width)),
			"", dimStyle.Render(truncate("n/p: another task  •  esc: close", width))}
	}
	if m.taskViewRaw {
		if m.taskViewRawErr != "" {
			return []string{statusErrStyle.Render(truncate("read: "+m.taskViewRawErr, width))}
		}
		var lines []string
		for _, l := range strings.Split(strings.TrimRight(m.taskViewRawText, "\n"), "\n") {
			lines = append(lines, acpWrapLines(l, width)...)
		}
		return lines
	}
	return taskViewFormatted(t, m.selectedProjectTasks(), width, time.Now())
}

// taskViewFormatted is the formatted view of t: a header block of short
// fields, a titled section per non-empty long text field, then the list
// fields. tasks is the project's task list, for the dependencies' states.
func taskViewFormatted(t TaskView, tasks []TaskView, width int, now time.Time) []string {
	var lines []string
	field := func(label, value string) {
		if value == "" {
			return
		}
		lines = append(lines, truncate(dimStyle.Render(fmt.Sprintf("%-13s", label))+value, width))
	}
	field("name", cardNameStyle.Render(t.Name))
	field("status", taskStatusStyle(t.Status).Render(string(t.Status)))
	field("attempts", fmt.Sprintf("%d/%d", t.Attempts, task.MaxAttempts))
	field("model", requestedResolved(t.RequestedModel, task.ModelDefault, t.ResolvedModel))
	field("harness", requestedResolved(t.RequestedHarness, task.HarnessDefault, t.ResolvedHarness))
	field("depends on", taskViewDeps(t, tasks))
	field("worktree", t.Worktree)
	field("task branch", t.TaskBranch)
	if !t.CompletedAt.IsZero() {
		field("completed at", t.CompletedAt.Local().Format("2006-01-02 15:04:05")+dimStyle.Render("  ("+formatAge(now.Sub(t.CompletedAt))+" ago)"))
	}
	field("file", dimStyle.Render(t.Path))

	section := func(title string, body []string) {
		if len(body) == 0 {
			return
		}
		lines = append(lines, "", paneTitleStyle.Render(title))
		lines = append(lines, body...)
	}
	text := func(s string) []string {
		s = strings.TrimSpace(s)
		if s == "" {
			return nil
		}
		var out []string
		for _, l := range strings.Split(s, "\n") {
			out = append(out, acpWrapLines(l, width)...)
		}
		return out
	}
	section("Description", text(t.Description))
	section("Failure reason", text(t.FailureReason))
	section("Blocked reason", text(t.BlockedReason))
	section("Summary", text(t.Summary))

	list := func(items []string) []string {
		out := make([]string, len(items))
		for i, it := range items {
			out[i] = truncate("  • "+it, width)
		}
		return out
	}
	var commits, policies []string
	for _, c := range t.Commits {
		commits = append(commits, c.Repo+"  "+c.Hash)
	}
	for _, r := range t.Policies {
		policies = append(policies, fmt.Sprintf("%s %s %s", r.Action, r.Kind, r.Resource))
	}
	section("Commits", list(commits))
	section("Created files", list(t.CreatedFiles))
	section("Static MCPs", list(t.StaticMCPs))
	section("Policies", list(policies))
	touches := list(t.Touches)
	if t.Touches != nil && len(t.Touches) == 0 {
		touches = []string{dimStyle.Render("  (declared: touches nothing)")}
	}
	section("Touches", touches)
	return lines
}

// requestedResolved shows a requested value (def when unset) and, once known
// and different, what it resolved to.
func requestedResolved(requested, def, resolved string) string {
	if requested == "" {
		requested = def
	}
	if resolved == "" || resolved == requested {
		return requested
	}
	return requested + " → " + resolved
}

// taskViewDeps lists t's dependencies, each with its status, marking the ones
// still pending (not committed).
func taskViewDeps(t TaskView, tasks []TaskView) string {
	if len(t.DependsOn) == 0 {
		return ""
	}
	status := map[string]task.Status{}
	for _, o := range tasks {
		status[o.Name] = o.Status
	}
	parts := make([]string, 0, len(t.DependsOn))
	pending := 0
	for _, d := range t.DependsOn {
		s, ok := status[d]
		switch {
		case !ok:
			parts = append(parts, d+statusErrStyle.Render(" (missing)"))
			pending++
		case s == task.StatusCommitted:
			parts = append(parts, d+dimStyle.Render(" ✓"))
		default:
			parts = append(parts, d+" "+taskStatusStyle(s).Render("("+string(s)+")"))
			pending++
		}
	}
	out := strings.Join(parts, ", ")
	if pending > 0 {
		out += dimStyle.Render(fmt.Sprintf("  — %d pending", pending))
	}
	return out
}

// renderTaskView paints the full-screen task viewer. It is what View returns
// while m.mode is modeTaskView.
func (m model) renderTaskView() string {
	width, height := m.width, m.height
	name := strings.TrimSuffix(filepath.Base(m.taskViewPath), ".yaml")
	if t, ok := m.viewedTask(); ok {
		name = t.Name
	}
	title := titleStyle.Render("Task " + name)
	if m.taskViewRaw {
		title += "  " + hintStyle.Render("(raw)")
	}
	if b := m.inboxBadge(); b != "" {
		title += "  " + b
	}
	tasks := m.selectedProjectTasks()
	if i := taskIndex(tasks, m.taskViewPath); i >= 0 {
		title += "  " + hintStyle.Render(fmt.Sprintf("%d/%d", i+1, len(tasks)))
	}
	closeHint := hintStyle.Render("esc/enter close")
	gap := max(width-lipgloss.Width(title)-lipgloss.Width(closeHint)-1, 1)
	header := lipgloss.NewStyle().MaxWidth(width).Render(" " + title + strings.Repeat(" ", gap) + closeHint)
	rule := dimStyle.Render(inboxRule("", width))

	bodyH := m.taskViewBodyHeight()
	body := m.taskViewLines(m.taskViewWrapWidth())
	maxTop := max(len(body)-bodyH, 0)
	top := min(m.taskViewScroll, maxTop)
	body = body[top:min(top+bodyH, len(body))]
	for len(body) < bodyH {
		body = append(body, "")
	}

	msgLine := ""
	switch {
	case m.taskViewErr != "":
		msgLine = statusErrStyle.Render(truncate(m.taskViewErr, width))
	case m.taskViewMsg != "":
		msgLine = hintStyle.Render(truncate(m.taskViewMsg, width))
	}
	toggle := "r raw file"
	if m.taskViewRaw {
		toggle = "r formatted"
	}
	hint := "j/k scroll  •  ^f/^b page  •  n/p next/prev task  •  " + toggle + "  •  y copy yaml  •  e edit  •  esc/enter close"

	parts := []string{header, rule}
	parts = append(parts, body...)
	parts = append(parts, rule, msgLine, hintStyle.Render(truncate(hint, width)))
	view := lipgloss.JoinVertical(lipgloss.Left, parts...)
	if lines := strings.Split(view, "\n"); len(lines) > height {
		view = strings.Join(lines[:height], "\n")
	}
	return view
}
