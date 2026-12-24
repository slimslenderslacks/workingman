package tui

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"

	"github.com/slimslenderslacks/work/internal/task"
)

// The status panel is the short, full-width strip between the three columns
// and the footer. It shows the details of whatever the focused pane has
// selected — an agent, a work stream or a task — laid out across the whole
// terminal width, so the narrow left column only needs to carry each agent's
// name and status.
//
// It is borderless to save rows: a single rule line naming the selected item,
// then up to statusPanelContentRows lines of `key: value` pairs separated by
// dim bars, wrapping onto the next line only when the first is full. Its
// height is fixed (not sized to the content) so moving the selection never
// resizes the columns above it.
const (
	statusPanelContentRows = 2
	statusPanelHeight      = 1 + statusPanelContentRows
)

// statusPanelMinBodyHeight is how tall the body must still be with the panel
// taken out for the panel to be shown: one full row of project cards. Below
// that the panel is dropped and the columns keep the rows.
const statusPanelMinBodyHeight = projectsMinHeight

// statusPanelSep separates the panel's fields.
var statusPanelSep = dimStyle.Render(" │ ")

// statusField is one `key: value` pair of the status panel. style, when set,
// colours the value (a status); the key is always dim.
type statusField struct {
	key, value string
	style      *lipgloss.Style
}

// statusPanelRows is how many rows the status panel takes in a terminal of
// the given height: statusPanelHeight, or 0 when the body above it would
// drop below statusPanelMinBodyHeight.
func statusPanelRows(height int) int {
	const footerH = 1
	if height-footerH-statusPanelHeight < statusPanelMinBodyHeight {
		return 0
	}
	return statusPanelHeight
}

// renderStatusPanel draws the panel at the given width: exactly
// statusPanelHeight lines, none wider than width.
func (m model) renderStatusPanel(width int) string {
	kind, title, fields, placeholder := m.statusPanelContent()
	lines := []string{statusPanelRule(kind, title, width)}
	if placeholder != "" {
		lines = append(lines, dimStyle.Render(truncate(placeholder, width)))
	} else {
		lines = append(lines, layoutStatusFields(fields, width, statusPanelContentRows)...)
	}
	for len(lines) < statusPanelHeight {
		lines = append(lines, "")
	}
	return strings.Join(lines, "\n")
}

// statusPanelRule is the panel's top line: a dim rule across the full width
// with the kind of item ("agent", "work stream", "task") and its name set
// into it.
func statusPanelRule(kind, title string, width int) string {
	head := dimStyle.Render("─ " + kind)
	if title != "" {
		head += dimStyle.Render(": ") + cardNameStyle.Render(title)
	}
	head += " "
	if fill := width - lipgloss.Width(head); fill > 0 {
		head += dimStyle.Render(strings.Repeat("─", fill))
	}
	return ansi.Truncate(head, width, "…")
}

// statusPanelContent picks what the panel shows from the focused pane: the
// selected agent on the sessions pane, the selected task on the Tasks pane,
// and the selected work stream on the gallery and the detail column. When
// that pane has nothing selected, placeholder is the dim text to show
// instead.
func (m model) statusPanelContent() (kind, title string, fields []statusField, placeholder string) {
	now := time.Now()
	switch m.focus {
	case paneSessions:
		i := sessionIndex(m.sessions, m.sessSel)
		if i < 0 {
			return "agent", "", nil, "(no agent selected)"
		}
		s := m.sessions[i]
		return "agent", sessionAgentLabel(s), sessionStatusFields(s, now), ""
	case paneTasks:
		t, ok := m.selectedTask()
		if !ok {
			return "task", "", nil, "(no task selected)"
		}
		return "task", t.Name, taskStatusFields(t, m.selectedProjectTasks()), ""
	default: // paneProjects, paneProjectDetail
		v, ok := m.selectedProject()
		if !ok {
			return "work stream", "", nil, "(no work stream selected)"
		}
		return "work stream", v.Name, projectStatusFields(v, now), ""
	}
}

// sessionStatusFields is an agent's summary: everything the left column's
// boxes used to stack on their own lines. Fields that don't apply to the
// session (no sandbox, no MCPs, ...) are left out rather than dashed, since
// the panel's width is better spent on the ones that do.
func sessionStatusFields(s SessionView, now time.Time) []statusField {
	st := sessionStatusStyle(s.Status)
	fields := []statusField{
		{key: "status", value: sessionStatusText(s) + " · " + sessionAge(s.StartedAt, now), style: &st},
		{key: "project", value: s.Project},
		{key: "task", value: s.TaskName},
		{key: "sandbox", value: s.SandboxName},
		{key: "harness", value: sessionHarnessLabel(s.Harness)},
		{key: "model", value: s.Model},
		{key: "prompt", value: sessionPromptLabel(s)},
		{key: "mounts", value: sessionMountsLabel(s.Mounts)},
		{key: "mcps", value: strings.Join(s.MCPs, ", ")},
	}
	if d := sessionDynamicLabel(s); d != "—" {
		fields = append(fields, statusField{key: "dynamic", value: d})
	}
	return fields
}

// projectStatusFields is a work stream's summary: its status (and why it is
// blocked), branch and repos, task counts and what is running right now.
func projectStatusFields(v ProjectView, now time.Time) []statusField {
	if v.LoadErr != "" {
		return []statusField{{key: "parse error", value: oneLine(v.LoadErr), style: &statusErrStyle}}
	}
	st := lipgloss.NewStyle()
	if s, ok := projectStatusStyles[string(v.Status)]; ok {
		st = s
	}
	fields := []statusField{
		{key: "status", value: string(v.Status), style: &st},
		{key: "blocked", value: oneLine(v.BlockedReason)},
		{key: "branch", value: v.Branch},
		{key: "repos", value: strings.Join(repoNames(v.Repos), ", ")},
		{key: "new repos", value: strings.Join(repoNames(v.NewRepos), ", ")},
		{key: "tasks", value: taskCountsLabel(v.TaskCounts)},
		{key: "running", value: strings.Join(runningTaskNames(v.Tasks), ", ")},
		{key: "integrating", value: v.Integrating},
		{key: "queue", value: strings.Join(v.CommitQueue, ", ")},
		{key: "cron", value: v.Cron},
	}
	if !v.CreatedAt.IsZero() {
		fields = append(fields, statusField{key: "created", value: sessionAge(v.CreatedAt, now) + " ago"})
	}
	return fields
}

// projectStatusStyles colours a work stream's status the way renderStatus
// does, as a style so the value can be truncated before it is coloured.
var projectStatusStyles = map[string]lipgloss.Style{
	"ready":   statusReady,
	"working": statusWorking,
	"blocked": statusBlocked,
	"idle":    statusDone,
	"stopped": statusStopped,
	"merged":  statusMerged,
}

// taskCountsLabel spells out a work stream's task counts by status, in the
// order a task moves through them, leaving out the empty ones.
func taskCountsLabel(counts map[task.Status]int) string {
	var parts []string
	for _, s := range []task.Status{task.StatusReady, task.StatusRunning, task.StatusSuccess, task.StatusBlocked, task.StatusFailed, task.StatusCommitted} {
		if n := counts[s]; n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n, s))
		}
	}
	if len(parts) == 0 {
		return "none"
	}
	return strings.Join(parts, ", ")
}

// runningTaskNames names the tasks whose agent is running.
func runningTaskNames(tasks []TaskView) []string {
	var names []string
	for _, t := range tasks {
		if t.Status == task.StatusRunning {
			names = append(names, t.Name)
		}
	}
	return names
}

// taskStatusFields is a task's summary: status and attempts, what it waits
// on, why it failed or is blocked, what it touches, and the first line of its
// summary (or, before it has one, its description) — the long text last, so
// it is what gets cut when the panel is full.
func taskStatusFields(t TaskView, tasks []TaskView) []statusField {
	st := taskStatusStyle(t.Status)
	fields := []statusField{
		{key: "status", value: string(t.Status), style: &st},
		{key: "attempts", value: strconv.Itoa(t.Attempts)},
		{key: "depends on", value: taskViewDeps(t, tasks)},
		{key: "failure", value: oneLine(t.FailureReason), style: &statusErrStyle},
		{key: "blocked", value: oneLine(t.BlockedReason)},
		{key: "model", value: t.Model},
		{key: "touches", value: strings.Join(t.Touches, ", ")},
	}
	if s := firstLine(t.Summary); s != "" {
		fields = append(fields, statusField{key: "summary", value: s})
	} else {
		fields = append(fields, statusField{key: "description", value: firstLine(t.Description)})
	}
	return fields
}

// oneLine collapses s's whitespace, newlines included, to single spaces.
func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// firstLine is s's first non-blank line, trimmed.
func firstLine(s string) string {
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			return l
		}
	}
	return ""
}

// layoutStatusFields packs fields (empty values skipped) onto at most
// maxLines lines of width columns, in order, separated by statusPanelSep. A
// field that doesn't fit on the current line starts the next; once the last
// line is reached everything left is appended to it and the line is cut with
// "…". No line is wider than width.
func layoutStatusFields(fields []statusField, width, maxLines int) []string {
	if width <= 0 || maxLines <= 0 {
		return nil
	}
	sepW := lipgloss.Width(statusPanelSep)
	var lines []string
	cur, curW := "", 0
	for _, f := range fields {
		if f.value == "" {
			continue
		}
		seg := renderStatusField(f, width)
		w := lipgloss.Width(seg)
		switch {
		case cur == "":
			cur, curW = seg, w
		case curW+sepW+w <= width || len(lines)+1 >= maxLines:
			cur += statusPanelSep + seg
			curW += sepW + w
		default:
			lines = append(lines, cur)
			cur, curW = seg, w
		}
	}
	if cur != "" {
		lines = append(lines, cur)
	}
	for i, l := range lines {
		lines[i] = ansi.Truncate(l, width, "…")
	}
	return lines
}

// renderStatusField renders one `key: value` pair, cutting the value so the
// pair alone is never wider than width. The cut is ANSI-aware: some values
// (a task's dependencies) carry their own colouring.
func renderStatusField(f statusField, width int) string {
	key := f.key + ": "
	value := ansi.Truncate(f.value, max(width-lipgloss.Width(key), 0), "…")
	if f.style != nil {
		value = f.style.Render(value)
	}
	return dimStyle.Render(key) + value
}
