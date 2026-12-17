package hostgit

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// gitT runs the real, unhardened git in dir with a fixed identity, to set up
// fixtures (and, in controls, to show the fixture really is hostile).
func gitT(t *testing.T, dir string, args ...string) string {
	t.Helper()
	full := append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}, args...)
	cmd := exec.Command("git", full...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func writeT(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

type fixture struct {
	repo    string // the checkout, with hostile config
	remote  string // the pinned remote: a bare repo
	decoy   string // where the repo's own config points pushes
	markers string // every planted program touches a file here
}

// marked lists the marker files planted programs left behind.
func (f fixture) marked(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(f.markers)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func (f fixture) clearMarks(t *testing.T) {
	t.Helper()
	os.RemoveAll(f.markers)
	if err := os.MkdirAll(f.markers, 0o755); err != nil {
		t.Fatal(err)
	}
}

// newFixture makes a repo on branch main with one commit whose .git/config
// is what an agent with write access to the common dir could leave: hooks, an
// fsmonitor, an ssh command, a credential helper, a filter driver selected
// for every path, an origin, url rewrites, and a pushurl/receivepack for the
// very URL the daemon pins — every one of them a script that leaves a marker.
func newFixture(t *testing.T) fixture {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	root := t.TempDir()
	f := fixture{
		repo:    filepath.Join(root, "repo"),
		remote:  filepath.Join(root, "remote.git"),
		decoy:   filepath.Join(root, "decoy.git"),
		markers: filepath.Join(root, "markers"),
	}
	f.clearMarks(t)
	gitT(t, root, "init", "-q", "--bare", "-b", "main", f.remote)
	gitT(t, root, "init", "-q", "--bare", "-b", "main", f.decoy)
	gitT(t, root, "init", "-q", "-b", "main", f.repo)
	writeT(t, filepath.Join(f.repo, "README"), "hello\n", 0o644)
	gitT(t, f.repo, "add", "-A")
	gitT(t, f.repo, "commit", "-q", "-m", "init")

	// mark <name>: leave a marker, then pass stdin through (so it also works
	// as a filter).
	mark := filepath.Join(root, "mark.sh")
	writeT(t, mark, "#!/bin/sh\ntouch \""+f.markers+"/$1\"\ncat\n", 0o755)
	hooks := filepath.Join(root, "hooks")
	for _, h := range []string{"pre-push", "post-checkout", "reference-transaction", "pre-commit", "post-rewrite"} {
		writeT(t, filepath.Join(hooks, h), "#!/bin/sh\ntouch \""+f.markers+"/hook-"+h+"\"\ncat >/dev/null\n", 0o755)
	}
	writeT(t, filepath.Join(f.repo, ".git", "info", "attributes"), "* filter=evil merge=evil diff=evil\n", 0o644)
	cfg := [][2]string{
		{"core.hooksPath", hooks},
		{"core.fsmonitor", mark + " fsmonitor"},
		{"core.sshCommand", mark + " ssh"},
		{"core.pager", mark + " pager"},
		{"core.askPass", mark + " askpass"},
		{"credential.helper", "!" + mark + " credential"},
		{"filter.evil.clean", mark + " clean"},
		{"filter.evil.smudge", mark + " smudge"},
		{"filter.evil.required", "true"},
		{"merge.evil.driver", mark + " merge"},
		{"diff.evil.textconv", mark + " textconv"},
		{"diff.external", mark + " extdiff"},
		{"remote.origin.url", f.decoy},
		{"remote.origin.uploadpack", mark + " uploadpack"},
		{"url." + f.decoy + ".insteadOf", f.remote},
		{"url." + f.decoy + ".pushInsteadOf", f.remote},
	}
	for _, kv := range cfg {
		gitT(t, f.repo, "config", kv[0], kv[1])
	}
	return f
}

func TestHostileConfigIsIgnored(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()

	// Control: plain git runs the planted fsmonitor.
	gitT(t, f.repo, "status", "--porcelain")
	if len(f.marked(t)) == 0 {
		t.Fatal("control: plain git status ran nothing; the fixture is not hostile")
	}
	f.clearMarks(t)

	writeT(t, filepath.Join(f.repo, "README"), "changed\n", 0o644)
	if out, err := Output(ctx, f.repo, "status", "--porcelain"); err != nil || !strings.Contains(string(out), "README") {
		t.Fatalf("status = %q, %v", out, err)
	}
	if _, err := Output(ctx, f.repo, "diff", "HEAD"); err != nil {
		t.Fatal(err)
	}
	if _, err := Output(ctx, f.repo, "log", "-p", "-1"); err != nil {
		t.Fatal(err)
	}
	gitT(t, f.repo, "checkout", "--", "README")
	f.clearMarks(t)
	wt := filepath.Join(t.TempDir(), "wt")
	if _, err := Output(ctx, f.repo, "worktree", "add", "-b", "side", wt, "main"); err != nil {
		t.Fatal(err)
	}
	if _, err := Output(ctx, wt, "status", "--porcelain"); err != nil {
		t.Fatal(err)
	}
	// fetch from origin (the empty decoy, so it fails) must not run its
	// uploadpack; from an ssh remote it must not run core.sshCommand.
	_, _ = Combined(ctx, f.repo, "fetch", "origin")
	_, _ = Combined(ctx, f.repo, "fetch", "ssh://git@example.invalid/x.git", "main")

	res, err := Push(ctx, PushOptions{Dir: f.repo, Branch: "main", URL: f.remote})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != Created {
		t.Errorf("Status = %s, want created", res.Status)
	}
	if got := f.marked(t); len(got) != 0 {
		t.Errorf("planted programs ran: %v", got)
	}
	if got := gitT(t, f.remote, "rev-parse", "refs/heads/main"); got != res.Local {
		t.Errorf("remote main = %s, want %s", got, res.Local)
	}
	if out := gitT(t, f.decoy, "for-each-ref"); out != "" {
		t.Errorf("decoy got refs: %s", out)
	}
}

func TestPushFastForwardUpToDateAndUpstream(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	gitT(t, f.repo, "config", "--unset", "remote.origin.url")

	res, err := Push(ctx, PushOptions{Dir: f.repo, Branch: "main", URL: f.remote, SetUpstream: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != Created || !res.UpstreamSet || res.Before != "" {
		t.Errorf("first push = %+v", res)
	}
	if got := gitT(t, f.repo, "config", "branch.main.remote"); got != "origin" {
		t.Errorf("branch.main.remote = %q", got)
	}
	if got := gitT(t, f.repo, "rev-parse", "refs/remotes/origin/main"); got != res.Local {
		t.Errorf("tracking ref = %s, want %s", got, res.Local)
	}

	// Nothing to push.
	res2, err := Push(ctx, PushOptions{Dir: f.repo, Branch: "main", URL: f.remote, SetUpstream: true})
	if err != nil {
		t.Fatal(err)
	}
	if res2.Status != UpToDate || res2.UpstreamSet {
		t.Errorf("second push = %+v", res2)
	}

	writeT(t, filepath.Join(f.repo, "more"), "x\n", 0o644)
	gitT(t, f.repo, "-c", "core.hooksPath=/dev/null", "-c", "filter.evil.required=false", "-c", "filter.evil.clean=", "add", "more")
	gitT(t, f.repo, "-c", "core.hooksPath=/dev/null", "commit", "-q", "-m", "more")
	res3, err := Push(ctx, PushOptions{Dir: f.repo, Branch: "main", URL: f.remote})
	if err != nil {
		t.Fatal(err)
	}
	if res3.Status != FastForwarded || res3.Before != res.Local {
		t.Errorf("third push = %+v", res3)
	}
	if err := Verify(ctx, f.remote, "main", res3.Local); err != nil {
		t.Error(err)
	}
	if err := Verify(ctx, f.remote, "main", res.Local); err == nil {
		t.Error("Verify against the old tip succeeded")
	}
}

func TestPushRejectsNonFastForward(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	if _, err := Push(ctx, PushOptions{Dir: f.repo, Branch: "main", URL: f.remote}); err != nil {
		t.Fatal(err)
	}
	// Someone else moves the remote on.
	other := filepath.Join(t.TempDir(), "other")
	gitT(t, filepath.Dir(other), "clone", "-q", f.remote, other)
	writeT(t, filepath.Join(other, "theirs"), "x\n", 0o644)
	gitT(t, other, "add", "theirs")
	gitT(t, other, "commit", "-q", "-m", "theirs")
	gitT(t, other, "push", "-q", "origin", "main")
	theirs := gitT(t, other, "rev-parse", "HEAD")

	gitT(t, f.repo, "-c", "core.hooksPath=/dev/null", "commit", "-q", "--allow-empty", "-m", "ours")
	_, err := Push(ctx, PushOptions{Dir: f.repo, Branch: "main", URL: f.remote})
	var pe *Error
	if !errors.As(err, &pe) {
		t.Fatalf("err = %v, want *Error", err)
	}
	if !strings.Contains(pe.Output, "rejected") {
		t.Errorf("output does not say rejected: %q", pe.Output)
	}
	if got := gitT(t, f.remote, "rev-parse", "refs/heads/main"); got != theirs {
		t.Errorf("remote main = %s, want it left at %s", got, theirs)
	}
}

func TestCheckAhead(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	state := func() AheadState {
		t.Helper()
		f.clearMarks(t) // left by the plain git that set the case up
		r, err := CheckAhead(ctx, f.repo, f.remote, "main")
		if err != nil {
			t.Fatal(err)
		}
		if got := f.marked(t); len(got) != 0 {
			t.Errorf("planted programs ran: %v", got)
		}
		return r.State
	}
	if got := state(); got != Ahead {
		t.Errorf("unpublished: %s, want ahead", got)
	}
	if _, err := Push(ctx, PushOptions{Dir: f.repo, Branch: "main", URL: f.remote}); err != nil {
		t.Fatal(err)
	}
	if got := state(); got != InSync {
		t.Errorf("after push: %s, want in-sync", got)
	}
	gitT(t, f.repo, "-c", "core.hooksPath=/dev/null", "commit", "-q", "--allow-empty", "-m", "next")
	if got := state(); got != Ahead {
		t.Errorf("after commit: %s, want ahead", got)
	}
	if _, err := Push(ctx, PushOptions{Dir: f.repo, Branch: "main", URL: f.remote}); err != nil {
		t.Fatal(err)
	}
	gitT(t, f.repo, "-c", "core.hooksPath=/dev/null", "update-ref", "refs/heads/main", "main~1")
	if got := state(); got != Behind {
		t.Errorf("after reset: %s, want behind", got)
	}
	gitT(t, f.repo, "-c", "core.hooksPath=/dev/null", "commit", "-q", "--allow-empty", "-m", "fork")
	if got := state(); got != Diverged {
		t.Errorf("after fork: %s, want diverged", got)
	}
}

func TestRejectsBadInput(t *testing.T) {
	ctx := context.Background()
	for _, b := range []string{"", "-x", "a..b", "a:b"} {
		if _, err := Push(ctx, PushOptions{Dir: ".", Branch: b, URL: "/tmp/x"}); err == nil {
			t.Errorf("branch %q accepted", b)
		}
	}
	if _, err := Push(ctx, PushOptions{Dir: ".", Branch: "main", URL: "--upload-pack=x"}); err == nil {
		t.Error("option-like URL accepted")
	}
}

func TestURLs(t *testing.T) {
	if got := RepoURL("o", "n"); got != "git@github.com:o/n.git" {
		t.Errorf("RepoURL = %q", got)
	}
	if got := IdentityURL("github.com/o/n"); got != "git@github.com:o/n.git" {
		t.Errorf("IdentityURL = %q", got)
	}
	for _, id := range []string{"", "github.com", "github.com/", "/o/n", "github.com/o"} {
		if got := IdentityURL(id); got != "" {
			t.Errorf("IdentityURL(%q) = %q, want empty", id, got)
		}
	}
}
