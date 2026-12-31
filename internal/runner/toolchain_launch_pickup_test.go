package runner

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/slimslenderslacks/work/internal/task"
	"github.com/slimslenderslacks/work/internal/toolchain"
	"github.com/slimslenderslacks/work/internal/workspace"
)

// launchImage is the image a task launch for p resolves, going through the
// same planRepoDirs/withToolchain pair startACP uses.
func launchImage(t *testing.T, r *Runner, p Plan) string {
	t.Helper()
	h := Harness{Name: task.HarnessDefault, Agent: AgentClaude, Image: "static/claude:1"}
	h = r.withToolchain(context.Background(), h, p.Toolchain, planRepoDirs(p, "", ""))
	if h.Image == "static/claude:1" {
		t.Fatal("launch fell back to the static image")
	}
	if got := r.ACPSessionConfig(h, p.Kind, nil, nil, false, "").Harness; got != h.Image {
		t.Fatalf("resolved harness %q, want the resolved image %q", got, h.Image)
	}
	return h.Image
}

func gitIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false"}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// Plan repos built from a project carry an Identity only, as the daemon's
// toWorkspaceRepos does; their directory is the identity's last segment.
func identityRepos(names ...string) []workspace.Repo {
	var out []workspace.Repo
	for _, n := range names {
		out = append(out, workspace.Repo{Identity: "github.com/acme/" + n})
	}
	return out
}

func TestPlanRepoDirsIdentityOnly(t *testing.T) {
	root := t.TempDir()
	a := tcRepo(t, root, "a", "")
	p := Plan{TaskWorktree: root, Repos: identityRepos("a", "gone")}
	if got := planRepoDirs(p, "", ""); len(got) != 1 || got[0] != a {
		t.Fatalf("got %v, want [%s]", got, a)
	}
}

func TestLaunchPicksUpToolchainChange(t *testing.T) {
	fb := &fakeToolchainBuilder{}
	r := tcRunner(fb, true)
	mk := func(files map[string]string) Plan {
		wt := t.TempDir()
		for n, f := range files {
			tcRepo(t, wt, n, f)
		}
		return Plan{TaskWorktree: wt, Repos: identityRepos("a", "b")}
	}

	base := launchImage(t, r, mk(map[string]string{"a": "packages: [go_1_23]\n", "b": ""}))
	if again := launchImage(t, r, mk(map[string]string{"a": "packages: [go_1_23]\n", "b": ""})); again != base {
		t.Fatalf("unchanged file: %q != %q", again, base)
	}
	if got := launchImage(t, r, mk(map[string]string{"a": "packages: [go_1_23, ripgrep]\n", "b": ""})); got == base {
		t.Fatal("a new package in repo a did not change the image")
	}
	if got := launchImage(t, r, mk(map[string]string{"a": "packages: [go_1_23]\n", "b": "packages: [jq]\n"})); got == base {
		t.Fatal("a new package in repo b did not change the image")
	}
	if got := launchImage(t, r, mk(map[string]string{"a": "packages: [go_1_23]\n", "b": "packages: [go_1_23]\n"})); got != base {
		t.Fatalf("a duplicate package across repos changed the image: %q != %q", got, base)
	}
}

// A task worktree is cut from the shared branch when the task starts, so the
// first task after an integrated commit sees its toolchain file and an earlier
// one (still on its old base) does not.
func TestLaunchReadsTaskWorktreeAfterIntegratedCommit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	shared, wts := t.TempDir(), t.TempDir()
	repo := filepath.Join(shared, "a")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	gitIn(t, repo, "init", "-q", "-b", "shared")
	gitIn(t, repo, "commit", "-q", "--allow-empty", "-m", "init")

	worktree := func(name string) Plan {
		root := filepath.Join(wts, name)
		if err := os.MkdirAll(root, 0o755); err != nil {
			t.Fatal(err)
		}
		gitIn(t, repo, "worktree", "add", "-q", "-b", "wm/"+name, filepath.Join(root, "a"), "shared")
		return Plan{TaskWorktree: root, Repos: identityRepos("a")}
	}
	r := tcRunner(&fakeToolchainBuilder{}, true)

	before := worktree("before")
	imgBefore := launchImage(t, r, before)

	// A task integrates: its commit adds a package to the file on the shared branch.
	if err := os.WriteFile(filepath.Join(repo, toolchain.FileName), []byte("packages: [ripgrep]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, repo, "add", toolchain.FileName)
	gitIn(t, repo, "commit", "-q", "-m", "toolchain: add ripgrep")

	if got := launchImage(t, r, before); got != imgBefore {
		t.Fatalf("a worktree cut before the commit changed image: %q != %q", got, imgBefore)
	}
	after := worktree("after")
	imgAfter := launchImage(t, r, after)
	if imgAfter == imgBefore {
		t.Fatal("the task started after the integrated commit resolved the same image")
	}
	if again := launchImage(t, r, worktree("after2")); again != imgAfter {
		t.Fatalf("unchanged file on the shared branch: %q != %q", again, imgAfter)
	}
}
