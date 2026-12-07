package tui

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/charmbracelet/lipgloss"

	"github.com/slimslenderslacks/work/internal/taskgraph"
)

// taskTreeMaxLines caps how many lines the dependency-graph tree above the
// Tasks table may use for a pane of paneHeight total rows: the same chrome
// budget (border + column header) as the table itself, minus room for at
// least one visible data row. There is no fixed ceiling past that — the tree
// shows the whole project's graph and may use the rest of the pane, falling
// back to taskDepTree's "… N more" line only when even that is too little.
// renderTasks and handleCenterClick both call this with the same l.tasksH so
// the rendered tree and the mouse click-router's row math never disagree
// about how many lines the tree consumed — see taskRowAtY.
func taskTreeMaxLines(paneHeight int) int {
	budget := paneHeight - listPaneChromeRows - 1
	if budget <= 0 {
		return 0
	}
	return budget
}

// taskDepTree renders every task of the project as a dependency tree, one
// line per task: the roots (tasks with no dependency among tasks) start each
// branch, and each branch descends through "depends on me" edges the way a
// build order would unfold. A task with no edges at all is a root with no
// children, so it still gets its own line. The task at selPath renders bold
// so it's easy to spot; selPath matching nothing just means nothing is bold.
//
// After the name, dim, each line carries why the edge into it exists
// (edgeReason: the child's recorded depends_on_reasons entry for its parent,
// else what the two share) and, for a ready task scheduling holds back behind
// a task in flight, a "deferred: overlaps …" note (deferredNote).
//
// Line count, not just content, is capped at maxLines — a trailing dim
// "… N more" line replaces whatever didn't fit — because renderTasks and
// handleCenterClick both rely on len() of the result to keep the table's
// row math and the tree in lockstep (see taskTreeMaxLines); width only
// truncates each line's text, so it never affects that count.
func taskDepTree(tasks []TaskView, selPath, integrating string, width, maxLines int) []string {
	if maxLines <= 0 || len(tasks) == 0 {
		return nil
	}

	order := make(map[string]int, len(tasks))
	viewOf := make(map[string]TaskView, len(tasks))
	for i, t := range tasks {
		order[t.Name] = i
		viewOf[t.Name] = t
	}
	dependentsOf := make(map[string][]string, len(tasks))
	var roots []string
	for _, t := range tasks {
		root := true
		for _, dep := range t.DependsOn {
			if _, ok := viewOf[dep]; ok {
				root = false
				dependentsOf[dep] = append(dependentsOf[dep], t.Name)
			}
		}
		if root {
			roots = append(roots, t.Name)
		}
	}
	for name := range dependentsOf {
		children := dependentsOf[name]
		sort.SliceStable(children, func(i, j int) bool { return order[children[i]] < order[children[j]] })
	}

	// A task can have more than one dependency, so a DFS from every root can
	// legitimately render it more than once (once per parent branch) — the
	// same convention dependency-tree tools like `npm ls`/`mvn
	// dependency:tree` use. safetyCap just guards against unbounded output on
	// a pathological graph; it is not the display cap.
	safetyCap := max(len(tasks)*4, maxLines+1)
	var lines []string
	seen := make(map[string]bool, len(tasks))
	var walk func(name, parent, prefix string, isLast bool, path map[string]bool)
	walk = func(name, parent, prefix string, isLast bool, path map[string]bool) {
		if len(lines) >= safetyCap || path[name] {
			return
		}
		seen[name] = true
		branch, childPrefix := "├── ", prefix+"│   "
		if isLast {
			branch, childPrefix = "└── ", prefix+"    "
		}
		t := viewOf[name]
		style := taskViewStyle(t)
		if t.Path == selPath {
			style = style.Bold(true)
		}
		var notes []string
		if parent != "" {
			notes = append(notes, edgeReason(t, viewOf[parent]))
		}
		if d := deferredNote(t); d != "" {
			notes = append(notes, d)
		}
		label := fmt.Sprintf("%s%s%s %s", prefix, branch, taskViewGlyph(t, integrating), name)
		lines = append(lines, renderTreeLine(label, style, notes, width))

		path[name] = true
		defer delete(path, name)

		children := dependentsOf[name]
		for i, child := range children {
			if len(lines) >= safetyCap {
				return
			}
			walk(child, name, childPrefix, i == len(children)-1, path)
		}
	}
	for i, root := range roots {
		if len(lines) >= safetyCap {
			break
		}
		walk(root, "", "", i == len(roots)-1, map[string]bool{})
	}
	// A dependency cycle has no root, so none of its members were reached
	// above; draw each such leftover as a root of its own so the tree still
	// lists every task.
	for _, t := range tasks {
		if len(lines) >= safetyCap {
			break
		}
		if !seen[t.Name] {
			walk(t.Name, "", "", true, map[string]bool{})
		}
	}

	if len(lines) <= maxLines {
		return lines
	}
	shown := lines[:maxLines-1]
	shown = append(shown, dimStyle.Render(truncate(fmt.Sprintf("… %d more", len(lines)-(maxLines-1)), width)))
	return shown
}

// renderTreeLine renders one tree line: label (branch, glyph and name) in
// style, then each note dim after a " · " separator, the whole thing
// truncated to width display columns. Truncation is done per segment on the
// plain text so the ellipsis never lands inside an escape sequence.
func renderTreeLine(label string, style lipgloss.Style, notes []string, width int) string {
	plain := truncate(label, width)
	out := style.Render(plain)
	left := width - lipgloss.Width(plain)
	for _, n := range notes {
		if left <= 0 || n == "" {
			break
		}
		seg := truncate(" · "+n, left)
		out += dimStyle.Render(seg)
		left -= lipgloss.Width(seg)
	}
	return out
}

// edgeReason says why child depends on parent: child's recorded
// depends_on_reasons entry for parent when there is one, otherwise what the
// two declare in common (sharedHints), otherwise just "builds on".
func edgeReason(child, parent TaskView) string {
	if r := strings.TrimSpace(child.DependsOnReasons[parent.Name]); r != "" {
		return r
	}
	if shared := sharedHints(child, parent); len(shared) > 0 {
		return "shares " + strings.Join(shared, ", ")
	}
	return "builds on"
}

// sharedHints lists the independence hints two tasks have in common: each
// shared areas tag as "area:<tag>" and each touches glob both declare. When
// they declare no glob in common, the first pair of globs that could still
// match a common path (taskgraph.GlobsOverlap) stands in as "<a> & <b>", the
// same form taskgraph.OverlapReason uses. Empty when they share nothing —
// including when either declares no hints at all, which says nothing about
// what the dependency is for.
func sharedHints(a, b TaskView) []string {
	var out []string
	for _, x := range a.Areas {
		if slices.Contains(b.Areas, x) && !slices.Contains(out, "area:"+x) {
			out = append(out, "area:"+x)
		}
	}
	for _, x := range a.Touches {
		if slices.Contains(b.Touches, x) && !slices.Contains(out, x) {
			out = append(out, x)
		}
	}
	if len(out) > 0 {
		return out
	}
	for _, x := range a.Touches {
		for _, y := range b.Touches {
			if taskgraph.GlobsOverlap(x, y) {
				return []string{x + " & " + y}
			}
		}
	}
	return nil
}

// deferredNote is the tree's note for a ready task scheduling holds back
// for overlap rather than a dependency (TaskView.DeferredBehind), e.g.
// "deferred: overlaps readme-quick-start-rewrite (internal/tui/**)". Empty
// for every other task.
func deferredNote(t TaskView) string {
	if len(t.DeferredBehind) == 0 {
		return ""
	}
	parts := make([]string, len(t.DeferredBehind))
	for i, o := range t.DeferredBehind {
		parts[i] = o.Behind
		if o.Reason != "" {
			parts[i] += " (" + o.Reason + ")"
		}
	}
	return "deferred: overlaps " + strings.Join(parts, ", ")
}
