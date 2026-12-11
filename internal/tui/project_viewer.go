package tui

import (
	"fmt"
	"strings"
	"time"

	"github.com/charmbracelet/lipgloss"
)

// The project viewer is the task viewer (task_viewer.go) on a project.yaml:
// enter on the Work streams pane opens it on the selected project's
// ~/orch/<project>/project.yaml, with the same keys and behaviour. Only what
// it lists, steps through and renders differs, in projectFileViewer.

// openProjectViewer switches to the viewer on the selected work stream,
// remembering the mode to return to. A no-op with no work stream selected.
func (m model) openProjectViewer() model {
	return m.openFileViewer(modeProjectView, m.projSel)
}

func projectFileViewer() fileViewer {
	return fileViewer{
		noun:  "work stream",
		title: "Work stream",
		paths: func(m model) []string {
			views := m.visibleProjects()
			paths := make([]string, len(views))
			for i, v := range views {
				paths[i] = v.Path
			}
			return paths
		},
		selected: func(m model) string { return m.projSel },
		// n/p move the Work streams selection the way j/k there do.
		sel: func(m model, path string) model {
			m.projSel = path
			m.taskSel = reconcileTaskSelection(m.selectedProjectTasks(), m.taskSel)
			m.sessSel = reconcileSelection(m.sessions, m.sessSel)
			return m
		},
		name: func(m model) (string, bool) {
			v, ok := m.viewedProject()
			return v.Name, ok
		},
		formatted: func(m model, width int) ([]string, bool) {
			v, ok := m.viewedProject()
			if !ok {
				return nil, false
			}
			return projectViewFormatted(v, width, time.Now()), true
		},
	}
}

// viewedProject is the ProjectView the viewer is on; false once the project
// has left the snapshot (archived, renamed or deleted).
func (m model) viewedProject() (ProjectView, bool) {
	for _, v := range m.projects {
		if v.Path == m.taskViewPath {
			return v, true
		}
	}
	return ProjectView{}, false
}

// projectViewFormatted is the formatted view of v, laid out like
// taskViewFormatted: a header block of short fields, a titled section per
// non-empty long text field, then the task list.
func projectViewFormatted(v ProjectView, width int, now time.Time) []string {
	var lines []string
	field := func(label, value string) {
		if value == "" {
			return
		}
		lines = append(lines, truncate(dimStyle.Render(fmt.Sprintf("%-13s", label))+value, width))
	}
	stamp := func(t time.Time) string {
		if t.IsZero() {
			return ""
		}
		return t.Local().Format("2006-01-02 15:04:05") + dimStyle.Render("  ("+formatAge(now.Sub(t))+" ago)")
	}
	field("name", cardNameStyle.Render(v.Name))
	if v.LoadErr == "" {
		st := lipgloss.NewStyle()
		if s, ok := projectStatusStyles[string(v.Status)]; ok {
			st = s
		}
		field("status", st.Render(string(v.Status)))
		field("branch", v.Branch)
		field("repos", strings.Join(repoNames(v.Repos), ", "))
		field("new repos", strings.Join(repoNames(v.NewRepos), ", "))
		field("tasks", taskCountsLabel(v.TaskCounts))
		field("running", strings.Join(runningTaskNames(v.Tasks), ", "))
		field("integrating", v.Integrating)
		field("queue", strings.Join(v.CommitQueue, ", "))
		if v.MaxParallel > 0 {
			field("max parallel", fmt.Sprint(v.MaxParallel))
		}
		field("cron", v.Cron)
		field("pull requests", prShortLinks(v.PullRequests))
		var flags []string
		if v.Archive {
			flags = append(flags, "archiving")
		}
		if v.Hidden {
			flags = append(flags, "hidden")
		}
		if v.WatchingPR {
			flags = append(flags, "watching PR review")
		}
		field("flags", strings.Join(flags, ", "))
		field("created at", stamp(v.CreatedAt))
	}
	field("updated at", stamp(v.LastUpdate))
	field("file", dimStyle.Render(v.Path))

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
	if v.LoadErr != "" {
		var parse []string
		for _, l := range text(v.LoadErr) {
			parse = append(parse, statusErrStyle.Render(l))
		}
		section("Parse error", parse)
		return lines
	}
	section("Description", text(v.Description))
	section("Blocked reason", text(v.BlockedReason))
	section("Parallelism", text(v.Parallelism))
	lines = append(lines, "")
	lines = append(lines, renderProjectDetailTasks(v, width)...)
	return lines
}
