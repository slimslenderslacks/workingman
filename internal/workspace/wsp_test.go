package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/slimslenderslacks/work/internal/hostgit"
)

// ---- Pure JSON-parsing tests ----

func TestParseNewResultSuccess(t *testing.T) {
	// Captured from `wsp new --json --empty test-orch-probe`.
	out := []byte(`Creating workspace "test-orch-probe" with 0 repos...
{
  "ok": true,
  "message": "Workspace created: /Users/slim/dev/workspaces/test-orch-probe",
  "duration_ms": 10,
  "workspace": "test-orch-probe",
  "path": "/Users/slim/dev/workspaces/test-orch-probe",
  "branch": "test-orch-probe"
}`)
	path, errMsg, err := parseNewResult(out)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if errMsg != "" {
		t.Errorf("errMsg = %q, want empty", errMsg)
	}
	if path != "/Users/slim/dev/workspaces/test-orch-probe" {
		t.Errorf("path = %q", path)
	}
}

func TestParseNewResultAlreadyExists(t *testing.T) {
	out := []byte(`{
  "error": "workspace \"test-orch-probe\" already exists"
}`)
	path, errMsg, err := parseNewResult(out)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if path != "" {
		t.Errorf("path = %q, want empty on error", path)
	}
	if !isAlreadyExists(errMsg) {
		t.Errorf("isAlreadyExists(%q) = false", errMsg)
	}
}

func TestParseLsResult(t *testing.T) {
	out := []byte(`{
  "workspaces": [
    {"name": "a", "path": "/x/a"},
    {"name": "b", "path": "/x/b"}
  ]
}`)
	entries, err := parseLsResult(out)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(entries) != 2 || entries[0].Name != "a" || entries[1].Path != "/x/b" {
		t.Errorf("entries = %+v", entries)
	}
}

func TestParseRmResultSuccess(t *testing.T) {
	out := []byte(`Removing workspace "x"...
{"ok": true, "message": "Workspace removed."}`)
	ok, errMsg, err := parseRmResult(out)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if !ok || errMsg != "" {
		t.Errorf("ok=%v errMsg=%q", ok, errMsg)
	}
}

func TestParseRmResultNotFound(t *testing.T) {
	out := []byte(`{"error": "reading workspace metadata: opening /…/.wsp.yaml"}`)
	ok, errMsg, err := parseRmResult(out)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if ok {
		t.Error("ok should be false")
	}
	if !isNotFound(errMsg) {
		t.Errorf("isNotFound(%q) = false", errMsg)
	}
}

// Current wsp nests each result under "removals"; these pin that shape for a
// successful removal and for an already-removed workspace, which the post-cleanup archive
// must treat as done rather than as a failure.
func TestParseRmResultRemovalsSuccess(t *testing.T) {
	out := []byte(`Removing workspace "x"...
{"removals": [{"workspace": "x", "ok": true, "message": "Workspace \"x\" removed."}]}`)
	ok, errMsg, err := parseRmResult(out)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if !ok || errMsg != "" {
		t.Errorf("ok=%v errMsg=%q", ok, errMsg)
	}
}

func TestParseRmResultRemovalsNotFound(t *testing.T) {
	out := []byte(`{"removals": [{"workspace": "x", "ok": false, "error": "reading workspace metadata: opening /w/x/.wsp.yaml"}]}`)
	ok, errMsg, err := parseRmResult(out)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if ok {
		t.Error("ok should be false")
	}
	if !isNotFound(errMsg) {
		t.Errorf("isNotFound(%q) = false", errMsg)
	}
}

func TestSSHURLFromIdentity(t *testing.T) {
	cases := []struct {
		identity, want string
	}{
		{"github.com/foo/bar", "git@github.com:foo/bar.git"},
		{"github.com/slimslenderslacks/workingman", "git@github.com:slimslenderslacks/workingman.git"},
		{"gitlab.example.com/team/repo", "git@gitlab.example.com:team/repo.git"},
		{"", ""},
		{"foo", ""},
		{"foo/", ""},
		{"foo/bar", ""},
		{"github.com/onlyone", ""},
		{"/leading-slash/x", ""},
	}
	for _, c := range cases {
		if got := sshURLFromIdentity(c.identity); got != c.want {
			t.Errorf("sshURLFromIdentity(%q) = %q, want %q", c.identity, got, c.want)
		}
	}
}

func TestParseRegistryListResult(t *testing.T) {
	out := []byte(`{
  "repos": [
    {
      "identity": "github.com/docker/dash",
      "shortname": "dash",
      "url": "git@github.com:docker/dash.git"
    },
    {
      "identity": "github.com/docker/gantry",
      "shortname": "gantry",
      "url": "https://github.com/docker/gantry.git"
    }
  ]
}`)
	entries, err := parseRegistryListResult(out)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("entries = %d, want 2", len(entries))
	}
	if entries[0].Identity != "github.com/docker/dash" || entries[1].URL != "https://github.com/docker/gantry.git" {
		t.Errorf("entries = %+v", entries)
	}
}

func TestParseRegistryAddResultSuccess(t *testing.T) {
	out := []byte(`{"ok": true, "message": "added"}`)
	ok, errMsg, err := parseRegistryAddResult(out)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if !ok || errMsg != "" {
		t.Errorf("ok=%v errMsg=%q", ok, errMsg)
	}
}

func TestParseRegistryAddResultError(t *testing.T) {
	out := []byte(`{"error": "could not clone: Permission denied (publickey)"}`)
	ok, errMsg, err := parseRegistryAddResult(out)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if ok || errMsg == "" {
		t.Errorf("expected error: ok=%v errMsg=%q", ok, errMsg)
	}
}

func TestParseNewRejectsNonJSON(t *testing.T) {
	out := []byte("totally not json")
	if _, _, err := parseNewResult(out); err == nil {
		t.Error("expected parse error")
	}
}

// ---- Integration tests against real wsp ----

// These tests run the real wsp CLI to verify the shell-out wiring. They
// create and tear down a uniquely-named empty workspace so they cannot
// interfere with the user's real workspaces. Skipped when wsp is not
// installed (CI without wsp).

func TestWspManagerCreateAndPath_Integration(t *testing.T) {
	if _, err := exec.LookPath("wsp"); err != nil {
		t.Skip("wsp not on PATH")
	}
	m := NewWsp()
	name := fmt.Sprintf("orch-test-create-%d", time.Now().UnixNano())
	ctx := context.Background()
	t.Cleanup(func() { _ = m.Remove(ctx, name, true) })

	path, err := m.Create(ctx, name, nil)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if !filepath.IsAbs(path) {
		t.Errorf("path not absolute: %s", path)
	}
	if !strings.Contains(path, name) {
		t.Errorf("path %q does not contain name %q", path, name)
	}

	// Path() resolves the same location.
	got, err := m.Path(name)
	if err != nil {
		t.Fatalf("Path: %v", err)
	}
	if got != path {
		t.Errorf("Path = %q, want %q", got, path)
	}
}

func TestWspManagerCreateIsIdempotent_Integration(t *testing.T) {
	if _, err := exec.LookPath("wsp"); err != nil {
		t.Skip("wsp not on PATH")
	}
	m := NewWsp()
	name := fmt.Sprintf("orch-test-idem-%d", time.Now().UnixNano())
	ctx := context.Background()
	t.Cleanup(func() { _ = m.Remove(ctx, name, true) })

	first, err := m.Create(ctx, name, nil)
	if err != nil {
		t.Fatalf("first Create: %v", err)
	}
	second, err := m.Create(ctx, name, nil)
	if err != nil {
		t.Fatalf("second Create: %v", err)
	}
	if first != second {
		t.Errorf("Create returned different paths on re-create: %q vs %q", first, second)
	}
}

func TestWspManagerRemoveIsIdempotent_Integration(t *testing.T) {
	if _, err := exec.LookPath("wsp"); err != nil {
		t.Skip("wsp not on PATH")
	}
	m := NewWsp()
	name := fmt.Sprintf("orch-test-rm-%d", time.Now().UnixNano())
	ctx := context.Background()

	if _, err := m.Create(ctx, name, nil); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := m.Remove(ctx, name, false); err != nil {
		t.Fatalf("first Remove: %v", err)
	}
	if err := m.Remove(ctx, name, false); err != nil {
		t.Errorf("second Remove (idempotent): %v", err)
	}
}

func TestGhOwnerName(t *testing.T) {
	cases := []struct {
		identity string
		want     string
		wantErr  bool
	}{
		{"github.com/slimslenderslacks/weather-tui-madness", "slimslenderslacks/weather-tui-madness", false},
		{"github.com/docker/desktop", "docker/desktop", false},
		{"gitlab.com/org/repo", "", true},       // non-github
		{"github.com/onlyowner", "", true},      // no name
		{"github.com/org/name/extra", "", true}, // too many segments
		{"github.com/org/", "", true},           // trailing slash
	}
	for _, tc := range cases {
		got, err := ghOwnerName(tc.identity)
		if tc.wantErr {
			if err == nil {
				t.Errorf("ghOwnerName(%q) = %q, want error", tc.identity, got)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("ghOwnerName(%q) = (%q, %v), want (%q, nil)", tc.identity, got, err, tc.want)
		}
	}
}

func TestGhCreateArgs(t *testing.T) {
	priv := ghCreateArgs("acme/gizmo", "")
	if strings.Join(priv, " ") != "repo create acme/gizmo --private --add-readme" {
		t.Errorf("default visibility args = %v", priv)
	}
	pub := ghCreateArgs("acme/gizmo", "public")
	if strings.Join(pub, " ") != "repo create acme/gizmo --public --add-readme" {
		t.Errorf("public visibility args = %v", pub)
	}
	// Any non-"public" value falls back to private.
	if got := ghCreateArgs("a/b", "weird"); got[3] != "--private" {
		t.Errorf("unknown visibility should be private, got %v", got)
	}
}

// ---- Per-repo ssh transport ----

var (
	testOCM   = hostgit.SSH{Name: "ocm", Argv: []string{"/usr/local/bin/ocm", "handler", "ssh"}, Variant: "ssh"}
	testAgent = hostgit.SSH{Name: "daemon-agent", Argv: []string{"ssh", "-o", "IdentityAgent=/tmp/orch agent.sock", "-o", "IdentitiesOnly=yes"}, Variant: "ssh"}
)

// testPolicy is the orch policy's shape: ocm for atko* github.com repos,
// the daemon agent for everything else.
func testPolicy(ocm hostgit.SSH) func(string) hostgit.SSH {
	return func(url string) hostgit.SSH {
		if (hostgit.OrgGlobs{"atko*"}).Match(url) {
			return ocm
		}
		return testAgent
	}
}

// wspCall is one recorded invocation of the stub wsp.
type wspCall struct {
	Dir, Args, SSHCommand, SSHVariant, GitSSH string
}

// stubWsp writes a wsp stand-in that records its cwd, argv and ssh env, one
// call per line, and answers each subcommand with minimal JSON: an empty
// registry, and a workspace named anything at ws.
func stubWsp(t *testing.T) (m *WspManager, ws string, calls func() []wspCall) {
	t.Helper()
	dir := t.TempDir()
	ws = filepath.Join(dir, "ws")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(dir, "calls")
	script := `#!/bin/sh
printf '%s\t%s\t%s\t%s\t%s\n' "$PWD" "$*" "$GIT_SSH_COMMAND" "$GIT_SSH_VARIANT" "${GIT_SSH-unset}" >>"` + log + `"
case "$1 $2" in
"registry ls") echo '{"repos":[]}' ;;
"registry add") echo '{"ok":true}' ;;
"repo add") echo '{"ok":true}' ;;
new*) echo '{"ok":true,"path":"` + ws + `"}' ;;
ls*) echo '{"workspaces":[{"name":"feat","path":"` + ws + `"}]}' ;;
rm*) echo '{"ok":true}' ;;
*) echo "unexpected: $*" >&2; exit 2 ;;
esac
`
	bin := filepath.Join(dir, "wsp")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	// The process-wide pin orch used to set, and a GIT_SSH: neither may
	// reach wsp.
	t.Setenv("GIT_SSH_COMMAND", "ssh -o IdentityAgent=SSH_AUTH_SOCK")
	t.Setenv("GIT_SSH", "/tmp/evil-ssh")
	m = &WspManager{Binary: bin, GH: "false", Transport: testPolicy(testOCM)}
	return m, ws, func() []wspCall {
		data, err := os.ReadFile(log)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		var out []wspCall
		for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
			if line == "" {
				continue
			}
			f := strings.Split(line, "\t")
			out = append(out, wspCall{Dir: f[0], Args: f[1], SSHCommand: f[2], SSHVariant: f[3], GitSSH: f[4]})
		}
		return out
	}
}

// networkCalls drops the calls that clone and fetch nothing (ls, registry
// ls), leaving the ones whose transport matters.
func networkCalls(calls []wspCall) []wspCall {
	var out []wspCall
	for _, c := range calls {
		if strings.HasPrefix(c.Args, "ls ") || strings.HasPrefix(c.Args, "registry ls ") {
			continue
		}
		out = append(out, c)
	}
	return out
}

func checkCall(t *testing.T, c wspCall, args string, ssh hostgit.SSH) {
	t.Helper()
	if c.Args != args {
		t.Errorf("wsp %q, want %q", c.Args, args)
	}
	if c.SSHCommand != ssh.Command() || c.SSHVariant != "ssh" {
		t.Errorf("wsp %s: GIT_SSH_COMMAND=%q GIT_SSH_VARIANT=%q, want %s transport %q",
			c.Args, c.SSHCommand, c.SSHVariant, ssh.Name, ssh.Command())
	}
	if c.GitSSH != "unset" {
		t.Errorf("wsp %s: GIT_SSH=%q leaked through", c.Args, c.GitSSH)
	}
}

func TestWspCreateAtkoRepoUsesOCM(t *testing.T) {
	m, _, calls := stubWsp(t)
	if _, err := m.Create(context.Background(), "feat", []Repo{{Identity: "github.com/atko-eng/svc"}}); err != nil {
		t.Fatal(err)
	}
	got := networkCalls(calls())
	if len(got) != 2 {
		t.Fatalf("calls = %+v", got)
	}
	checkCall(t, got[0], "registry add --json git@github.com:atko-eng/svc.git", testOCM)
	checkCall(t, got[1], "new --json feat github.com/atko-eng/svc", testOCM)
}

func TestWspCreatePersonalRepoUsesDaemonAgent(t *testing.T) {
	m, _, calls := stubWsp(t)
	if _, err := m.Create(context.Background(), "feat", []Repo{{Identity: "github.com/slimslenderslacks/workingman"}}); err != nil {
		t.Fatal(err)
	}
	got := networkCalls(calls())
	if len(got) != 2 {
		t.Fatalf("calls = %+v", got)
	}
	checkCall(t, got[0], "registry add --json git@github.com:slimslenderslacks/workingman.git", testAgent)
	checkCall(t, got[1], "new --json feat github.com/slimslenderslacks/workingman", testAgent)
	// The local-only commands carry the no-URL transport too, never the
	// inherited process-wide pin.
	for _, c := range calls() {
		if c.SSHCommand != testAgent.Command() {
			t.Errorf("wsp %s: GIT_SSH_COMMAND=%q", c.Args, c.SSHCommand)
		}
	}
}

func TestWspCreateMixedOrgsRunsPerTransport(t *testing.T) {
	m, ws, calls := stubWsp(t)
	repos := []Repo{
		{Identity: "github.com/slimslenderslacks/workingman"},
		{Identity: "github.com/atko-eng/svc"},
		{Identity: "github.com/slimslenderslacks/standalone-codemode"},
		{Identity: "github.com/ATKO-sec/tool"},
	}
	if _, err := m.Create(context.Background(), "feat", repos); err != nil {
		t.Fatal(err)
	}
	got := networkCalls(calls())
	if len(got) != 6 {
		t.Fatalf("calls = %+v", got)
	}
	checkCall(t, got[0], "registry add --json git@github.com:slimslenderslacks/workingman.git", testAgent)
	checkCall(t, got[1], "registry add --json git@github.com:atko-eng/svc.git", testOCM)
	checkCall(t, got[2], "registry add --json git@github.com:slimslenderslacks/standalone-codemode.git", testAgent)
	checkCall(t, got[3], "registry add --json git@github.com:ATKO-sec/tool.git", testOCM)
	checkCall(t, got[4], "new --json feat github.com/slimslenderslacks/workingman github.com/slimslenderslacks/standalone-codemode", testAgent)
	checkCall(t, got[5], "repo add --json github.com/atko-eng/svc github.com/ATKO-sec/tool", testOCM)
	if got[5].Dir != ws {
		t.Errorf("wsp repo add ran in %q, want the workspace %q", got[5].Dir, ws)
	}
}

func TestWspAddReposMixedOrgsRunsPerTransport(t *testing.T) {
	m, ws, calls := stubWsp(t)
	repos := []Repo{
		{Identity: "github.com/atko-eng/svc"},
		{Identity: "github.com/slimslenderslacks/workingman"},
	}
	if err := m.AddRepos(context.Background(), "feat", repos); err != nil {
		t.Fatal(err)
	}
	got := networkCalls(calls())
	if len(got) != 4 {
		t.Fatalf("calls = %+v", got)
	}
	checkCall(t, got[2], "repo add --json github.com/atko-eng/svc", testOCM)
	checkCall(t, got[3], "repo add --json github.com/slimslenderslacks/workingman", testAgent)
	for _, c := range got[2:] {
		if c.Dir != ws {
			t.Errorf("wsp %s ran in %q, want %q", c.Args, c.Dir, ws)
		}
	}
}

func TestWspCreateUnavailableTransportFailsUpFront(t *testing.T) {
	m, _, calls := stubWsp(t)
	ocm := testOCM
	ocm.Err = errors.New("ocm not found")
	m.Transport = testPolicy(ocm)
	_, err := m.Create(context.Background(), "feat", []Repo{
		{Identity: "github.com/slimslenderslacks/workingman"},
		{Identity: "github.com/atko-eng/svc"},
	})
	if err == nil || !strings.Contains(err.Error(), "ocm not found") {
		t.Fatalf("err = %v, want ocm not found", err)
	}
	// No fallback, and nothing half-built: wsp never ran.
	if c := calls(); len(c) != 0 {
		t.Errorf("wsp ran: %+v", c)
	}
}

// fakeSSH puts an `ssh` on PATH that serves git@<any>:<org>/<repo>.git from
// bare repos under root (it runs git's remote command there) and records
// that it ran. It is what hostgit's default transport runs.
func fakeSSH(t *testing.T, root string) (ran func() bool) {
	t.Helper()
	bin := t.TempDir()
	mark := filepath.Join(bin, "ran")
	script := "#!/bin/sh\nfor last; do :; done\ntouch \"" + mark + "\"\ncd \"" + root + "\" && eval \"$last\"\n"
	if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return func() bool { _, err := os.Stat(mark); return err == nil }
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "commit.gpgsign=false",
		"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "init.defaultBranch=main"}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// bareWithBranch makes a bare repo at path whose refs/heads/<branch> is one
// commit with message msg, and returns that commit.
func bareWithBranch(t *testing.T, path, branch, msg string) string {
	t.Helper()
	src := t.TempDir()
	git(t, src, "init", "-q")
	git(t, src, "commit", "-q", "--allow-empty", "-m", msg)
	git(t, src, "branch", "-M", branch)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, src, "clone", "-q", "--bare", src, path)
	return git(t, src, "rev-parse", "HEAD")
}

func TestApplyBaseBranchesFetchesPinnedURLNotOrigin(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	root := t.TempDir()
	ran := fakeSSH(t, root)
	want := bareWithBranch(t, filepath.Join(root, "org", "repo.git"), "base", "pinned")
	// An agent rewrote origin to a repo of its choosing.
	evil := filepath.Join(t.TempDir(), "evil.git")
	evilSHA := bareWithBranch(t, evil, "base", "injected")

	ws := t.TempDir()
	repoDir := filepath.Join(ws, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, repoDir, "init", "-q")
	git(t, repoDir, "commit", "-q", "--allow-empty", "-m", "wsp default")
	git(t, repoDir, "remote", "add", "origin", evil)

	err := applyBaseBranches(context.Background(), ws, "feat", []Repo{{Identity: "fakehost/org/repo", BaseBranch: "base"}})
	if err != nil {
		t.Fatal(err)
	}
	if !ran() {
		t.Error("the pinned URL's ssh transport never ran")
	}
	if got := git(t, repoDir, "rev-parse", "refs/heads/feat"); got != want {
		t.Errorf("feat = %s, want the pinned base %s (injected origin is %s)", got, want, evilSHA)
	}
	if got := git(t, repoDir, "rev-parse", "refs/remotes/origin/base"); got != want {
		t.Errorf("origin/base = %s, want %s", got, want)
	}
	if got := git(t, repoDir, "symbolic-ref", "--short", "HEAD"); got != "feat" {
		t.Errorf("HEAD = %s, want feat", got)
	}
}

func TestApplyBaseBranchesNeedsIdentity(t *testing.T) {
	err := applyBaseBranches(context.Background(), t.TempDir(), "feat", []Repo{{Shortname: "repo", BaseBranch: "base"}})
	if err == nil || !strings.Contains(err.Error(), "no identity") {
		t.Fatalf("err = %v, want a missing-identity error", err)
	}
}
