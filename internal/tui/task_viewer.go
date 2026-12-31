package tui

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/slimslenderslacks/work/internal/task"
)

// The task viewer is the full-screen view of one task.yaml, opened with enter
// on the Tasks pane, and the project viewer (project_viewer.go) the same for
// one project.yaml, opened with enter on the Work streams pane. Both are one
// file viewer, parameterised by a fileViewer, so their keys, scrolling, raw
// view, editor and chrome can't drift. esc or enter close it, returning to the
// mode it was opened from (taskViewPrevMode). Its formatted view renders from
// the TaskView or ProjectView the TUI already refreshes, so it follows an agent
// rewriting the file; the raw view (`r`) shows the file itself, re-read on
// every refresh. The viewer's state is the model's taskView* fields, which
// serve whichever viewer is open.

// fileViewer is what the task and project viewers differ in.
type fileViewer struct {
	// noun names the viewed kind ("task", "project") in the hints and the
	// gone message; title heads the view ("Task", "Project").
	noun, title string
	// paths is what n/p step through, in display order; selected is the
	// selection n/p move in the pane the viewer was opened from, and
	// sel sets it.
	paths    func(m model) []string
	selected func(m model) string
	sel      func(m model, path string) model
	// name is the viewed item's display name, and formatted its formatted
	// body; both report false once it has left the snapshot.
	name      func(m model) (string, bool)
	formatted func(m model, width int) ([]string, bool)
}

// fileViewer is the viewer for the open viewer mode.
func (m model) fileViewer() fileViewer {
	if m.mode == modeProjectView {
		return projectFileViewer()
	}
	return taskFileViewer()
}

func taskFileViewer() fileViewer {
	return fileViewer{
		noun:  "task",
		title: "Task",
		paths: func(m model) []string {
			tasks := m.selectedProjectTasks()
			paths := make([]string, len(tasks))
			for i, t := range tasks {
				paths[i] = t.Path
			}
			return paths
		},
		selected: func(m model) string { return m.taskSel },
		sel: func(m model, path string) model {
			m.taskSel = path
			return m
		},
		name: func(m model) (string, bool) {
			t, ok := m.viewedTask()
			return t.Name, ok
		},
		formatted: func(m model, width int) ([]string, bool) {
			t, ok := m.viewedTask()
			if !ok {
				return nil, false
			}
			return taskViewFormatted(t, m.selectedProjectTasks(), width, time.Now()), true
		},
	}
}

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
	return m.openFileViewer(modeTaskView, m.taskSel)
}

// openFileViewer switches to the viewer mode on path, remembering the mode to
// return to. A no-op with nothing selected (path empty).
func (m model) openFileViewer(mode uiMode, path string) model {
	if path == "" {
		return m
	}
	m.taskViewPrevMode = m.mode
	m.mode = mode
	m.pendingKey = ""
	m.statusMsg = ""
	return m.showInViewer(path)
}

// showInViewer points the viewer at path, from the top.
func (m model) showInViewer(path string) model {
	m.taskViewPath = path
	m.taskViewScroll = 0
	m.taskViewMsg, m.taskViewErr = "", ""
	return m.reloadTaskViewRaw()
}

// closeFileViewer returns to the mode the viewer was opened from.
func (m model) closeFileViewer() model {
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

// handleFileViewKey processes a keystroke in the task or project viewer.
func (m model) handleFileViewKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	m.taskViewMsg, m.taskViewErr = "", ""
	fv := m.fileViewer()
	bodyH := m.taskViewBodyHeight()
	maxTop := max(len(m.fileViewLines(fv, m.taskViewWrapWidth()))-bodyH, 0)
	switch msg.String() {
	case "esc", "enter":
		return m.closeFileViewer(), nil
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
		next := movePathSelection(fv.paths(m), fv.selected(m), delta)
		if next == "" {
			break
		}
		m = fv.sel(m, next)
		if next != m.taskViewPath {
			m = m.showInViewer(next)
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

// movePathSelection is moveTaskSelection over plain paths: current shifted
// by delta, clamped to the list, or an end of it when current isn't listed.
func movePathSelection(paths []string, current string, delta int) string {
	if len(paths) == 0 {
		return ""
	}
	idx := slices.Index(paths, current)
	if idx < 0 {
		if delta >= 0 {
			return paths[0]
		}
		return paths[len(paths)-1]
	}
	return paths[min(max(idx+delta, 0), len(paths)-1)]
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

// fileViewLines is the body: the raw file in the raw view, else the formatted
// fields. Both say so when the viewed item has gone.
func (m model) fileViewLines(fv fileViewer, width int) []string {
	formatted, ok := fv.formatted(m, width)
	if !ok {
		return []string{statusErrStyle.Render(truncate(fv.noun+" no longer exists (archived or renamed)", width)),
			dimStyle.Render(truncate(m.taskViewPath, width)),
			"", dimStyle.Render(truncate("n/p: another "+fv.noun+"  •  esc: close", width))}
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
	return formatted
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
	field("live", liveSummary(t.Live))
	field("attempts", fmt.Sprintf("%d/%d", t.Attempts, task.MaxAttempts))
	field("model", requestedResolved(t.RequestedModel, task.ModelDefault, t.ResolvedModel))
	field("harness", requestedResolved(t.RequestedHarness, task.HarnessDefault, t.ResolvedHarness))
	if t.RequestedToolchain != "" {
		field("toolchain", t.RequestedToolchain)
	}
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
	section("Gates", taskViewGates(t.Gates, width, now))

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

// taskViewGates is the task viewer's Gates section: one line per gate, in run
// order, with its result, the prompt version it ran with and when, then a
// failed gate's summary and findings indented beneath it.
func taskViewGates(gates []TaskGate, width int, now time.Time) []string {
	var out []string
	for _, g := range gates {
		line := "  • " + g.Kind + "  " + gateResultStyle(g.Result).Render(g.Result)
		if g.Prompt != "" {
			line += dimStyle.Render("  prompt " + g.Prompt)
		}
		if !g.At.IsZero() {
			line += dimStyle.Render("  " + g.At.Local().Format("2006-01-02 15:04:05") + " (" + formatAge(now.Sub(g.At)) + " ago)")
		}
		out = append(out, truncate(line, width))
		if s := strings.TrimSpace(g.Summary); s != "" {
			out = append(out, acpWrapLines("    "+s, width)...)
		}
		for _, l := range strings.Split(strings.TrimRight(g.Findings, "\n"), "\n") {
			if l == "" {
				continue
			}
			for _, w := range acpWrapLines("    "+l, width) {
				out = append(out, dimStyle.Render(w))
			}
		}
	}
	return out
}

// gateResultStyle colours a gate result in the task status palette: pass as
// committed, running as running, fail as failed, block as blocked.
func gateResultStyle(r string) lipgloss.Style {
	switch task.GateResult(r) {
	case task.GatePass:
		return taskStatusStyle(task.StatusCommitted)
	case task.GateRunning:
		return taskStatusStyle(task.StatusRunning)
	case task.GateFail:
		return taskStatusStyle(task.StatusFailed)
	case task.GateBlock:
		return taskStatusStyle(task.StatusBlocked)
	}
	return taskStatusStyle(task.StatusReady)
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

// renderFileView paints the full-screen task or project viewer. It is what
// View returns while m.mode is modeTaskView or modeProjectView.
func (m model) renderFileView() string {
	width, height := m.width, m.height
	fv := m.fileViewer()
	name := strings.TrimSuffix(filepath.Base(m.taskViewPath), ".yaml")
	if n, ok := fv.name(m); ok {
		name = n
	}
	title := titleStyle.Render(fv.title + " " + name)
	if m.taskViewRaw {
		title += "  " + hintStyle.Render("(raw)")
	}
	if b := m.inboxBadge(); b != "" {
		title += "  " + b
	}
	paths := fv.paths(m)
	if i := slices.Index(paths, m.taskViewPath); i >= 0 {
		title += "  " + hintStyle.Render(fmt.Sprintf("%d/%d", i+1, len(paths)))
	}
	closeHint := hintStyle.Render("esc/enter close")
	gap := max(width-lipgloss.Width(title)-lipgloss.Width(closeHint)-1, 1)
	header := lipgloss.NewStyle().MaxWidth(width).Render(" " + title + strings.Repeat(" ", gap) + closeHint)
	rule := dimStyle.Render(inboxRule("", width))

	bodyH := m.taskViewBodyHeight()
	body := m.fileViewLines(fv, m.taskViewWrapWidth())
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
	hint := "j/k scroll  •  ^f/^b page  •  n/p next/prev " + fv.noun + "  •  " + toggle + "  •  y copy yaml  •  e edit  •  esc/enter close"

	parts := []string{header, rule}
	parts = append(parts, body...)
	parts = append(parts, rule, msgLine, hintStyle.Render(truncate(hint, width)))
	view := lipgloss.JoinVertical(lipgloss.Left, parts...)
	if lines := strings.Split(view, "\n"); len(lines) > height {
		view = strings.Join(lines[:height], "\n")
	}
	return view
}
