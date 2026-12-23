package prompts

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
)

// gitTree detects whether a directory layer sits in a git work tree, and the
// commit and dirty state of its files (docs/proposals/agent-extensibility.md
// X.4). The daemon never pulls or commits; it only records what it sees.
type gitTree struct {
	dir string

	mu sync.Mutex
	// resolved is set once the directory existed when it was looked up, so a
	// directory that is not a work tree costs one git call, not one per stat.
	resolved bool
	// gitDir is the absolute git dir of the work tree holding dir; empty when
	// dir is not in a work tree.
	gitDir string
}

// lookup resolves the git dir of g.dir, once the directory exists.
func (g *gitTree) lookup() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.resolved {
		return g.gitDir
	}
	if _, err := os.Stat(g.dir); err != nil {
		return ""
	}
	g.resolved = true
	out, err := g.run("rev-parse", "--is-inside-work-tree", "--absolute-git-dir")
	if err != nil {
		return ""
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) == 2 && lines[0] == "true" {
		g.gitDir = lines[1]
	}
	return g.gitDir
}

// state is the stat key of the work tree: the mtimes of HEAD and the index,
// which a commit, checkout or pull rewrites. Empty outside a work tree.
func (g *gitTree) state() string {
	gd := g.lookup()
	if gd == "" {
		return ""
	}
	var b strings.Builder
	for _, name := range []string{"HEAD", "index"} {
		if fi, err := os.Stat(filepath.Join(gd, name)); err == nil {
			fmt.Fprintf(&b, "%s\x00%d\x00%d\n", name, fi.Size(), fi.ModTime().UnixNano())
		}
	}
	return b.String()
}

// source is the git suffix of file's source: " git:<commit>", plus "+dirty"
// when file differs from HEAD (modified, staged, untracked or ignored). Empty
// outside a work tree or before the first commit.
func (g *gitTree) source(file string) string {
	if g.lookup() == "" {
		return ""
	}
	commit, err := g.run("rev-parse", "--verify", "--quiet", "HEAD")
	if err != nil {
		return ""
	}
	s := " git:" + strings.TrimSpace(commit)
	status, err := g.run("status", "--porcelain", "--ignored", "--untracked-files=all", "--", filepath.FromSlash(file))
	if err != nil || strings.TrimSpace(status) != "" {
		s += "+dirty"
	}
	return s
}

// run runs git in g.dir, without the caller's GIT_DIR and the like, which
// would point it at another repository.
func (g *gitTree) run(args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", g.dir}, args...)...)
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GIT_DIR=") && !strings.HasPrefix(kv, "GIT_WORK_TREE=") &&
			!strings.HasPrefix(kv, "GIT_INDEX_FILE=") && !strings.HasPrefix(kv, "GIT_COMMON_DIR=") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	out, err := cmd.Output()
	return string(out), err
}
