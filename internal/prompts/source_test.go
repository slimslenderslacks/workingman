package prompts

import (
	"errors"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/slimslenderslacks/work/internal/agent"
)

func asFileError(err error, fe **fileError) bool { return errors.As(err, fe) }

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	g := &gitTree{dir: dir}
	out, err := g.run(append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}, args...)...)
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			t.Fatalf("git %v: %v\n%s", args, err, ee.Stderr)
		}
		t.Fatalf("git %v: %v", args, err)
	}
	return strings.TrimSpace(out)
}

// A prompt dir in a git work tree records the commit, and +dirty while a
// file differs from HEAD; a commit that leaves the files alone still
// refreshes the source.
func TestGitSource(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	repo := t.TempDir()
	git(t, repo, "init", "-q")
	// The prompt dir is a subdirectory of the work tree.
	dir := filepath.Join(repo, "prompts")
	WriteTestFiles(t, dir, map[string]string{"task.tmpl": `v1 {{.TaskPath}}{{template "escalation" .}}`, "escalation.tmpl": `{{define "escalation"}}e{{end}}`})
	s, err := NewStoreWithOptions(Options{Logf: t.Logf}, DirLayer(dir), EmbeddedLayer())
	if err != nil {
		t.Fatal(err)
	}
	d := WorktreeData()
	taskFile := filepath.Join(dir, "task.tmpl")

	// No commit yet: just the path.
	if got := sourceOf(mustRender(t, s, agent.TaskAgent, d), "task.tmpl"); got != taskFile {
		t.Errorf("before the first commit: %q", got)
	}

	git(t, repo, "add", ".")
	git(t, repo, "commit", "-q", "-m", "one")
	head := git(t, repo, "rev-parse", "HEAD")
	r := mustRender(t, s, agent.TaskAgent, d)
	if got := sourceOf(r, "task.tmpl"); got != taskFile+" git:"+head {
		t.Errorf("committed: %q, want %q", got, taskFile+" git:"+head)
	}
	if got := sourceOf(r, "escalation.tmpl"); got != filepath.Join(dir, "escalation.tmpl")+" git:"+head {
		t.Errorf("escalation: %q", got)
	}

	writeLater(t, dir, "task.tmpl", `v2 {{.TaskPath}}{{template "escalation" .}}`, 1)
	r = mustRender(t, s, agent.TaskAgent, d)
	if got := sourceOf(r, "task.tmpl"); got != taskFile+" git:"+head+"+dirty" {
		t.Errorf("modified: %q", got)
	}
	if got := sourceOf(r, "escalation.tmpl"); strings.HasSuffix(got, "+dirty") {
		t.Errorf("untouched file marked dirty: %q", got)
	}

	git(t, repo, "commit", "-q", "-am", "two")
	head2 := git(t, repo, "rev-parse", "HEAD")
	if got := sourceOf(mustRender(t, s, agent.TaskAgent, d), "task.tmpl"); got != taskFile+" git:"+head2 {
		t.Errorf("after committing the edit: %q, want %q", got, taskFile+" git:"+head2)
	}

	// An untracked file is dirty too.
	writeLater(t, dir, "partials/new.tmpl", `{{define "new"}}n{{end}}`, 2)
	if got := sourceOf(mustRender(t, s, agent.TaskAgent, d), "partials/new.tmpl"); got != filepath.Join(dir, "partials", "new.tmpl")+" git:"+head2+"+dirty" {
		t.Errorf("untracked: %q", got)
	}
}

// A dir outside any work tree records just the path.
func TestNonGitSource(t *testing.T) {
	s, dir := NewTestStore(t, map[string]string{"task.tmpl": "{{.TaskPath}}"})
	if got := sourceOf(mustRender(t, s, agent.TaskAgent, WorktreeData()), "task.tmpl"); got != filepath.Join(dir, "task.tmpl") {
		t.Errorf("source %q", got)
	}
}
