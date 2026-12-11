package tui

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/lipgloss"
)

type fakeWorkspaceResolver struct {
	dir string
	err error
}

func (f fakeWorkspaceResolver) WorkspaceDir(context.Context, string) (string, error) {
	return f.dir, f.err
}

// TestProjectGitSectionNoChanges: every repo clean shows each as a single dim
// "clean" line, and no file listing.
func TestProjectGitSectionNoChanges(t *testing.T) {
	s := &projectGitSummary{Repos: []repoGitSummary{{Name: "workingman"}, {Name: "hivemind"}}}
	got := plainText(strings.Join(renderProjectGitSection(s, 80), "\n"))
	for _, want := range []string{"Git changes", "workingman  clean", "hivemind  clean"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q; got:\n%s", want, got)
		}
	}
}

// TestProjectGitSectionSeveralRepos: one summary line per changed repo, with
// commits, file totals and uncommitted count, and clean repos after them.
func TestProjectGitSectionSeveralRepos(t *testing.T) {
	s := &projectGitSummary{Repos: []repoGitSummary{
		{Name: "alpha"},
		{Name: "workingman", Commits: 3, FileCount: 7, Adds: 120, Dels: 14, Uncommitted: 2},
		{Name: "hivemind", Commits: 1, FileCount: 1, Adds: 4, Dels: 0,
			Files: []gitFileChange{{Path: "go.mod", Kind: "modified", Adds: 4, Note: "bump deps"}}},
	}}
	lines := renderProjectGitSection(s, 80)
	got := plainText(strings.Join(lines, "\n"))
	for _, want := range []string{
		"workingman  3 commits · 7 files +120 −14 · 2 uncommitted",
		"hivemind  1 commit · 1 file +4 −0",
		"  M go.mod  +4 −0  bump deps",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q; got:\n%s", want, got)
		}
	}
	if idx := strings.Index(got, "alpha  clean"); idx < strings.Index(got, "hivemind") {
		t.Errorf("clean repos should follow changed ones; got:\n%s", got)
	}
}

// TestProjectGitSectionFewFilesVsMany: a repo with at most
// gitDetailFileLimit files lists each one (with an uncommitted-only file
// described by its kind); one with more gets only its summary line.
func TestProjectGitSectionFewFilesVsMany(t *testing.T) {
	few := repoGitSummary{Name: "few", Commits: 1, FileCount: 3, Adds: 10, Dels: 2, Uncommitted: 2, Files: []gitFileChange{
		{Path: "a.go", Kind: "added", Adds: 8, Note: "add a"},
		{Path: "b.go", Kind: "modified", Adds: 2, Dels: 2},
		{Path: "notes.txt", Kind: "untracked"},
	}}
	got := plainText(strings.Join(renderProjectGitSection(&projectGitSummary{Repos: []repoGitSummary{few}}, 80), "\n"))
	for _, want := range []string{"A a.go  +8 −0  add a", "M b.go  +2 −2  modified, uncommitted", "? notes.txt  new, uncommitted"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q; got:\n%s", want, got)
		}
	}

	many := repoGitSummary{Name: "many", Commits: 4, FileCount: 12, Adds: 300, Dels: 40}
	lines := renderProjectGitSection(&projectGitSummary{Repos: []repoGitSummary{many}}, 80)
	if len(lines) != 2 {
		t.Errorf("many-files repo should render the title and one summary line, got %d lines:\n%s", len(lines), strings.Join(lines, "\n"))
	}
}

// TestProjectGitSectionTruncatesToWidth: no line is wider than the pane.
func TestProjectGitSectionTruncatesToWidth(t *testing.T) {
	s := &projectGitSummary{Repos: []repoGitSummary{{
		Name: "a-repo-with-a-long-name", Commits: 12, FileCount: 2, Adds: 1000, Dels: 999, Uncommitted: 3,
		Files: []gitFileChange{{Path: "internal/some/deeply/nested/package/file_name.go", Kind: "modified", Adds: 1, Note: "a long commit subject that goes on"}},
	}, {Name: "broken", Err: "fatal: not a git repository (or any of the parent directories)"}}}
	for _, width := range []int{10, 24, 40} {
		for _, l := range renderProjectGitSection(s, width) {
			if w := lipgloss.Width(l); w > width {
				t.Errorf("width %d: line %q is %d wide", width, plainText(l), w)
			}
		}
		body := renderProjectDetailBody(ProjectView{Name: "p"}, width, renderProjectGitSection(s, width))
		for _, l := range strings.Split(body, "\n") {
			if w := lipgloss.Width(l); w > width {
				t.Errorf("body width %d: line %q is %d wide", width, plainText(l), w)
			}
		}
	}
}

// TestProjectGitSectionLoadingAndError covers the placeholder before the
// first result and the error line when the workspace can't be read.
func TestProjectGitSectionLoadingAndError(t *testing.T) {
	if got := plainText(strings.Join(renderProjectGitSection(nil, 80), "\n")); !strings.Contains(got, "(loading…)") {
		t.Errorf("want loading placeholder; got:\n%s", got)
	}
	got := plainText(strings.Join(renderProjectGitSection(&projectGitSummary{Err: "workspace /x does not exist yet"}, 80), "\n"))
	if !strings.Contains(got, "git: workspace /x does not exist yet") {
		t.Errorf("want error line; got:\n%s", got)
	}
}

// TestProjectDetailBodyGitBeforeTasks: the git section sits before the task
// graph, so the task graph is still what a short pane cuts first.
func TestProjectDetailBodyGitBeforeTasks(t *testing.T) {
	git := renderProjectGitSection(&projectGitSummary{Repos: []repoGitSummary{{Name: "r"}}}, 80)
	body := plainText(renderProjectDetailBody(ProjectView{Name: "p"}, 80, git))
	gi, ti := strings.Index(body, "Git changes"), strings.Index(body, "Tasks (0)")
	if gi < 0 || ti < 0 || gi > ti {
		t.Errorf("want Git changes before Tasks; got:\n%s", body)
	}
	if strings.Contains(plainText(renderProjectDetailBody(ProjectView{Name: "p"}, 80, nil)), "Git changes") {
		t.Error("nil git lines should leave the section out")
	}
}

// TestProjectGitRefreshCaches drives the model: a tick with the detail pane
// visible starts one gather, the result is cached and rendered, and a second
// tick inside gitRefreshInterval starts nothing.
func TestProjectGitRefreshCaches(t *testing.T) {
	calls := 0
	orig := gatherProjectGit
	gatherProjectGit = func(_ context.Context, dir string) projectGitSummary {
		calls++
		return projectGitSummary{Repos: []repoGitSummary{{Name: "r", Commits: 2}}}
	}
	t.Cleanup(func() { gatherProjectGit = orig })

	m := model{projSel: "/p/project.yaml", rightVisible: true}
	m.git.resolver = fakeWorkspaceResolver{dir: "/ws"}
	if got := plainText(strings.Join(m.projectGitLines(m.projSel, 80), "\n")); !strings.Contains(got, "(loading…)") {
		t.Fatalf("want loading before first result; got:\n%s", got)
	}
	cmd := m.refreshProjectGit(time.Now())
	if cmd == nil {
		t.Fatal("want a gather command")
	}
	m = m.handleProjectGit(cmd().(projectGitMsg))
	if calls != 1 {
		t.Fatalf("gather calls = %d, want 1", calls)
	}
	if got := plainText(strings.Join(m.projectGitLines(m.projSel, 80), "\n")); !strings.Contains(got, "r  2 commits") {
		t.Errorf("want cached summary rendered; got:\n%s", got)
	}
	if m.refreshProjectGit(time.Now()) != nil {
		t.Error("fresh cache should not be gathered again")
	}
	if m.refreshProjectGit(time.Now().Add(gitRefreshInterval+time.Second)) == nil {
		t.Error("stale cache should be gathered again")
	}

	m.rightVisible = false
	m.git.cache = nil
	if m.refreshProjectGit(time.Now()) != nil {
		t.Error("hidden detail pane should not gather")
	}
}

func TestGatherProjectGitForResolverError(t *testing.T) {
	s := gatherProjectGitFor(context.Background(), fakeWorkspaceResolver{err: errors.New("no branch")}, "/p")
	if s.Err != "no branch" {
		t.Errorf("Err = %q, want resolver error", s.Err)
	}
}

func TestGatherProjectGitMissingWorkspace(t *testing.T) {
	s := gatherProjectGitExec(context.Background(), filepath.Join(t.TempDir(), "nope"))
	if !strings.Contains(s.Err, "does not exist") {
		t.Errorf("Err = %q, want does-not-exist", s.Err)
	}
}

// TestGatherProjectGitExec runs the real helper against a temp workspace: a
// repo with a main branch, a feature branch two commits ahead plus an
// uncommitted edit and an untracked file, a clean repo, and a .worktrees dir
// that must be skipped.
func TestGatherProjectGitExec(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	ws := t.TempDir()
	changed := filepath.Join(ws, "changed")
	gitT(t, "", "init", "-q", "-b", "main", changed)
	writeFile(t, changed, "keep.txt", "one\ntwo\n")
	writeFile(t, changed, "old.txt", "bye\n")
	gitT(t, changed, "add", ".")
	gitT(t, changed, "commit", "-q", "-m", "initial")
	gitT(t, changed, "checkout", "-q", "-b", "feature")
	writeFile(t, changed, "new.go", "package x\n\nfunc X() {}\n")
	gitT(t, changed, "add", ".")
	gitT(t, changed, "commit", "-q", "-m", "add new.go")
	gitT(t, changed, "rm", "-q", "old.txt")
	gitT(t, changed, "commit", "-q", "-m", "drop old.txt")
	writeFile(t, changed, "keep.txt", "one\nTWO\nthree\n")
	writeFile(t, changed, "scratch.txt", "tmp\n")

	clean := filepath.Join(ws, "clean")
	gitT(t, "", "init", "-q", "-b", "main", clean)
	writeFile(t, clean, "a.txt", "a\n")
	gitT(t, clean, "add", ".")
	gitT(t, clean, "commit", "-q", "-m", "initial")

	if err := os.MkdirAll(filepath.Join(ws, ".worktrees", "task", ".git"), 0o755); err != nil {
		t.Fatal(err)
	}

	s := gatherProjectGitExec(context.Background(), ws)
	if s.Err != "" {
		t.Fatalf("Err = %q", s.Err)
	}
	if len(s.Repos) != 2 {
		t.Fatalf("repos = %+v, want changed and clean only", s.Repos)
	}
	c, k := s.Repos[0], s.Repos[1]
	if c.Name != "changed" || k.Name != "clean" {
		t.Fatalf("repo order = %s, %s", c.Name, k.Name)
	}
	if !k.clean() {
		t.Errorf("clean repo = %+v, want clean", k)
	}
	if c.Err != "" || c.Base != "main" || c.Branch != "feature" || c.Commits != 2 {
		t.Errorf("changed repo = %+v, want base main, branch feature, 2 commits", c)
	}
	if c.Uncommitted != 2 {
		t.Errorf("Uncommitted = %d, want 2 (keep.txt, scratch.txt)", c.Uncommitted)
	}
	if c.FileCount != 4 {
		t.Errorf("FileCount = %d, want 4; files %+v", c.FileCount, c.Files)
	}
	byPath := map[string]gitFileChange{}
	for _, f := range c.Files {
		byPath[f.Path] = f
	}
	want := map[string]gitFileChange{
		"new.go":      {Kind: "added", Adds: 3, Note: "add new.go"},
		"old.txt":     {Kind: "deleted", Dels: 1, Note: "drop old.txt"},
		"keep.txt":    {Kind: "modified", Adds: 2, Dels: 1},
		"scratch.txt": {Kind: "untracked"},
	}
	for p, w := range want {
		f, ok := byPath[p]
		if !ok {
			t.Errorf("missing file %s; files %+v", p, c.Files)
			continue
		}
		if f.Kind != w.Kind || f.Adds != w.Adds || f.Dels != w.Dels || f.Note != w.Note {
			t.Errorf("%s = %+v, want %+v", p, f, w)
		}
	}
	if c.Adds != 5 || c.Dels != 2 {
		t.Errorf("totals +%d −%d, want +5 −2", c.Adds, c.Dels)
	}
}

func gitT(t *testing.T, dir string, args ...string) {
	t.Helper()
	if dir != "" {
		args = append([]string{"-C", dir}, args...)
	}
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func writeFile(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
