package tui

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

// WorkspaceResolver is implemented by an InteractiveLauncher that can map a
// project to its multi-repo workspace directory, the same resolution the
// daemon's OpenWorkspaceDirTab uses (Daemon.WorkspaceDir). Run's detail pane
// then summarizes the git changes in each repo checkout there. Without one
// (standalone `orch tui`) the pane has no git section.
type WorkspaceResolver interface {
	WorkspaceDir(ctx context.Context, projectPath string) (string, error)
}

// gitDetailFileLimit is the most changed files a repo may have for the
// detail pane to list each of them under its summary line; above it the repo
// gets the summary line only.
const gitDetailFileLimit = 5

// gitPollInterval is how often the model checks whether the selected
// project's git summary needs gathering, and gitRefreshInterval how old a
// cached summary may get before it is gathered again. Gathering runs a
// handful of git commands per repo, so it is kept well off the 1s project
// scan cadence.
const (
	gitPollInterval    = time.Second
	gitRefreshInterval = 15 * time.Second
	gitGatherTimeout   = 20 * time.Second
)

// gitFileChange is one file that differs between a repo's base and its work
// tree. Kind is added/deleted/renamed/copied/modified/type-changed/untracked;
// Note is the subject of the last commit that touched it, or "" when the
// change is uncommitted only.
type gitFileChange struct {
	Path       string
	Kind       string
	Adds, Dels int
	Binary     bool
	Note       string
}

// repoGitSummary is the quick git summary of one repo checkout: commits on
// its branch ahead of Base, the files, insertions and deletions between
// Base's merge-base and the work tree (committed and uncommitted alike), and
// how many paths `git status` reports as uncommitted. Files is filled only
// when FileCount is at most gitDetailFileLimit.
type repoGitSummary struct {
	Name        string
	Branch      string
	Base        string
	Commits     int
	FileCount   int
	Adds, Dels  int
	Uncommitted int
	Files       []gitFileChange
	Err         string
}

func (r repoGitSummary) clean() bool {
	return r.Err == "" && r.Commits == 0 && r.FileCount == 0 && r.Uncommitted == 0
}

// projectGitSummary is the gathered summary for a project's workspace: one
// entry per repo checkout, by directory name. Err is set instead when the
// workspace could not be resolved or read.
type projectGitSummary struct {
	Dir   string
	Repos []repoGitSummary
	Err   string
	At    time.Time
}

// gatherProjectGit summarizes every repo checkout directly under dir. It is
// a var so tests can fake it.
var gatherProjectGit = gatherProjectGitExec

// projectGitState is the detail pane's git-summary cache, keyed by project
// path. Only Update touches it: gitTickMsg starts a gather for the selected
// project when its entry is missing or stale, and projectGitMsg stores the
// result. View only reads cache.
type projectGitState struct {
	resolver WorkspaceResolver
	ctx      context.Context
	cache    map[string]projectGitSummary
	inflight map[string]bool
}

type gitTickMsg struct{}

type projectGitMsg struct {
	path    string
	summary projectGitSummary
}

func gitTick() tea.Cmd {
	return tea.Tick(gitPollInterval, func(time.Time) tea.Msg { return gitTickMsg{} })
}

// handleGitTick re-arms the tick and, when the detail pane is showing a
// project whose summary is missing or stale and none is in flight, starts a
// gather for it.
func (m model) handleGitTick() (model, tea.Cmd) {
	cmds := []tea.Cmd{gitTick()}
	if cmd := m.refreshProjectGit(time.Now()); cmd != nil {
		m.git.inflight[m.projSel] = true
		cmds = append(cmds, cmd)
	}
	return m, tea.Batch(cmds...)
}

// refreshProjectGit returns the command gathering the selected project's
// summary, or nil when none is needed. The caller marks it in flight.
func (m *model) refreshProjectGit(now time.Time) tea.Cmd {
	if m.git.resolver == nil || !m.rightVisible || m.projSel == "" {
		return nil
	}
	if m.git.cache == nil {
		m.git.cache = map[string]projectGitSummary{}
	}
	if m.git.inflight == nil {
		m.git.inflight = map[string]bool{}
	}
	path := m.projSel
	if m.git.inflight[path] {
		return nil
	}
	if s, ok := m.git.cache[path]; ok && now.Sub(s.At) < gitRefreshInterval {
		return nil
	}
	resolver, parent := m.git.resolver, m.git.ctx
	if parent == nil {
		parent = context.Background()
	}
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(parent, gitGatherTimeout)
		defer cancel()
		return projectGitMsg{path: path, summary: gatherProjectGitFor(ctx, resolver, path)}
	}
}

func (m model) handleProjectGit(msg projectGitMsg) model {
	if m.git.cache == nil {
		m.git.cache = map[string]projectGitSummary{}
	}
	if m.git.inflight != nil {
		delete(m.git.inflight, msg.path)
	}
	m.git.cache[msg.path] = msg.summary
	return m
}

func gatherProjectGitFor(ctx context.Context, resolver WorkspaceResolver, projectPath string) projectGitSummary {
	dir, err := resolver.WorkspaceDir(ctx, projectPath)
	if err != nil {
		return projectGitSummary{Err: err.Error(), At: time.Now()}
	}
	s := gatherProjectGit(ctx, dir)
	s.Dir = dir
	s.At = time.Now()
	return s
}

// projectGitLines renders the selected project's cached git section, or nil
// when no resolver is wired in.
func (m model) projectGitLines(projectPath string, width int) []string {
	if m.git.resolver == nil {
		return nil
	}
	s, ok := m.git.cache[projectPath]
	if !ok {
		return renderProjectGitSection(nil, width)
	}
	return renderProjectGitSection(&s, width)
}

// renderProjectGitSection draws the "Git changes" section: a dim
// "(loading…)" before the first result, an error line when the workspace or
// git failed, else one line per changed repo ("workingman  3 commits · 5
// files +120 −14 · 2 uncommitted") with, when the repo changed at most
// gitDetailFileLimit files, one indented line per file. Clean repos follow
// as single dim lines.
func renderProjectGitSection(s *projectGitSummary, width int) []string {
	lines := []string{paneTitleStyle.Render(truncate("Git changes", width))}
	switch {
	case s == nil:
		return append(lines, dimStyle.Render(truncate("(loading…)", width)))
	case s.Err != "":
		for _, l := range wrapDisplayWidth("git: "+s.Err, width) {
			lines = append(lines, statusErrStyle.Render(l))
		}
		return lines
	case len(s.Repos) == 0:
		return append(lines, dimStyle.Render(truncate("no repo checkouts in workspace", width)))
	}
	var clean []string
	for _, r := range s.Repos {
		switch {
		case r.Err != "":
			lines = append(lines, statusErrStyle.Render(truncate(r.Name+"  git: "+r.Err, width)))
		case r.clean():
			clean = append(clean, dimStyle.Render(truncate(r.Name+"  clean", width)))
		default:
			lines = append(lines, truncate(r.Name+"  "+repoGitSummaryLine(r), width))
			for _, f := range r.Files {
				lines = append(lines, dimStyle.Render(truncate("  "+gitFileLine(f), width)))
			}
		}
	}
	return append(lines, clean...)
}

func repoGitSummaryLine(r repoGitSummary) string {
	var parts []string
	if r.Commits > 0 {
		parts = append(parts, plural(r.Commits, "commit"))
	}
	if r.FileCount > 0 {
		parts = append(parts, fmt.Sprintf("%s +%d −%d", plural(r.FileCount, "file"), r.Adds, r.Dels))
	}
	if r.Uncommitted > 0 {
		parts = append(parts, fmt.Sprintf("%d uncommitted", r.Uncommitted))
	}
	return strings.Join(parts, " · ")
}

func gitFileLine(f gitFileChange) string {
	line := gitKindLetter(f.Kind) + " " + f.Path
	switch {
	case f.Binary:
		line += "  binary"
	case f.Kind != "untracked":
		line += fmt.Sprintf("  +%d −%d", f.Adds, f.Dels)
	}
	if f.Note != "" {
		return line + "  " + f.Note
	}
	if f.Kind == "untracked" {
		return line + "  new, uncommitted"
	}
	return line + "  " + f.Kind + ", uncommitted"
}

func gitKindLetter(kind string) string {
	switch kind {
	case "added":
		return "A"
	case "deleted":
		return "D"
	case "renamed":
		return "R"
	case "copied":
		return "C"
	case "type-changed":
		return "T"
	case "untracked":
		return "?"
	default:
		return "M"
	}
}

func plural(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

// gatherProjectGitExec is the production gatherProjectGit: every directory
// directly under dir holding a .git entry is a repo checkout. Dot
// directories (.worktrees for task worktrees, .orch) are skipped.
func gatherProjectGitExec(ctx context.Context, dir string) projectGitSummary {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return projectGitSummary{Err: "workspace " + dir + " does not exist yet"}
		}
		return projectGitSummary{Err: err.Error()}
	}
	var s projectGitSummary
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		repoDir := filepath.Join(dir, e.Name())
		if _, err := os.Stat(filepath.Join(repoDir, ".git")); err != nil {
			continue
		}
		r := gatherRepoGit(ctx, repoDir)
		r.Name = e.Name()
		s.Repos = append(s.Repos, r)
	}
	return s
}

// gatherRepoGit summarizes one checkout against its base: the remote's
// default branch (origin/HEAD), else the first of origin/main, origin/master,
// main, master that exists and isn't the checked-out branch itself. With no
// base only uncommitted changes are counted.
func gatherRepoGit(ctx context.Context, dir string) repoGitSummary {
	var r repoGitSummary
	run := func(args ...string) (string, error) { return runGit(ctx, dir, args...) }

	r.Branch, _ = run("symbolic-ref", "-q", "--short", "HEAD")
	status, err := run("status", "--porcelain", "-z", "--untracked-files=all")
	if err != nil {
		r.Err = err.Error()
		return r
	}
	dirty := map[string]bool{}
	var untracked []string
	for _, e := range parsePorcelainZ(status) {
		r.Uncommitted++
		dirty[e.path] = true
		if e.code == "??" {
			untracked = append(untracked, e.path)
		}
	}

	_, headErr := run("rev-parse", "-q", "--verify", "HEAD^{commit}")
	hasHead := headErr == nil
	from := ""
	if hasHead {
		from = "HEAD"
		if r.Base = gitBase(run, r.Branch); r.Base != "" {
			if mb, err := run("merge-base", r.Base, "HEAD"); err == nil && mb != "" {
				from = mb
				if n, err := run("rev-list", "--count", mb+"..HEAD"); err == nil {
					r.Commits, _ = strconv.Atoi(n)
				}
			}
		}
	}

	files := map[string]*gitFileChange{}
	if from != "" {
		numstat, err := run("diff", "-z", "--numstat", "-M", from)
		if err != nil {
			r.Err = err.Error()
			return r
		}
		for _, f := range parseNumstatZ(numstat) {
			f := f
			files[f.Path] = &f
		}
		names, err := run("diff", "-z", "--name-status", "-M", from)
		if err == nil {
			for path, kind := range parseNameStatusZ(names) {
				if f, ok := files[path]; ok {
					f.Kind = kind
				}
			}
		}
	}
	for _, p := range untracked {
		if _, ok := files[p]; !ok {
			files[p] = &gitFileChange{Path: p, Kind: "untracked"}
		}
	}

	r.FileCount = len(files)
	paths := make([]string, 0, len(files))
	for p, f := range files {
		paths = append(paths, p)
		r.Adds += f.Adds
		r.Dels += f.Dels
	}
	if r.FileCount > gitDetailFileLimit {
		return r
	}
	sort.Strings(paths)
	for _, p := range paths {
		f := *files[p]
		if f.Kind == "" {
			f.Kind = "modified"
		}
		if r.Commits > 0 && f.Kind != "untracked" {
			f.Note, _ = run("log", "-1", "--format=%s", from+"..HEAD", "--", p)
		}
		r.Files = append(r.Files, f)
	}
	return r
}

func gitBase(run func(...string) (string, error), branch string) string {
	if ref, err := run("symbolic-ref", "-q", "--short", "refs/remotes/origin/HEAD"); err == nil && ref != "" {
		return ref
	}
	for _, ref := range []string{"origin/main", "origin/master", "main", "master"} {
		if ref == branch {
			continue
		}
		if _, err := run("rev-parse", "-q", "--verify", ref+"^{commit}"); err == nil {
			return ref
		}
	}
	return ""
}

func runGit(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", fmt.Errorf("git %s: %s", args[0], msg)
	}
	return strings.TrimRight(string(out), "\n"), nil
}

type porcelainEntry struct{ code, path string }

// parsePorcelainZ parses `git status --porcelain -z`: "XY path\0", with a
// rename or copy followed by its original path as a separate field.
func parsePorcelainZ(out string) []porcelainEntry {
	var entries []porcelainEntry
	fields := strings.Split(out, "\x00")
	for i := 0; i < len(fields); i++ {
		f := fields[i]
		if len(f) < 4 {
			continue
		}
		e := porcelainEntry{code: f[:2], path: f[3:]}
		if e.code[0] == 'R' || e.code[0] == 'C' {
			i++ // skip the original path
		}
		entries = append(entries, e)
	}
	return entries
}

// parseNumstatZ parses `git diff -z --numstat -M`: "adds\tdels\tpath\0", or
// for a rename "adds\tdels\t\0old\0new\0". Binary files report "-" counts.
func parseNumstatZ(out string) []gitFileChange {
	var files []gitFileChange
	fields := strings.Split(out, "\x00")
	for i := 0; i < len(fields); i++ {
		parts := strings.SplitN(fields[i], "\t", 3)
		if len(parts) != 3 {
			continue
		}
		f := gitFileChange{Path: parts[2]}
		if f.Path == "" && i+2 < len(fields) {
			f.Path = fields[i+2]
			i += 2
		}
		if parts[0] == "-" {
			f.Binary = true
		} else {
			f.Adds, _ = strconv.Atoi(parts[0])
			f.Dels, _ = strconv.Atoi(parts[1])
		}
		files = append(files, f)
	}
	return files
}

// parseNameStatusZ parses `git diff -z --name-status -M` into a kind per
// (new) path: "M\0path\0", or "R100\0old\0new\0" for renames and copies.
func parseNameStatusZ(out string) map[string]string {
	kinds := map[string]string{}
	fields := strings.Split(out, "\x00")
	for i := 0; i < len(fields); i++ {
		code := fields[i]
		if code == "" || i+1 >= len(fields) {
			continue
		}
		path := fields[i+1]
		i++
		if (code[0] == 'R' || code[0] == 'C') && i+1 < len(fields) {
			path = fields[i+1]
			i++
		}
		switch code[0] {
		case 'A':
			kinds[path] = "added"
		case 'D':
			kinds[path] = "deleted"
		case 'R':
			kinds[path] = "renamed"
		case 'C':
			kinds[path] = "copied"
		case 'T':
			kinds[path] = "type-changed"
		default:
			kinds[path] = "modified"
		}
	}
	return kinds
}
