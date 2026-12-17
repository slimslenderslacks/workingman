package gitsign

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"

	"github.com/slimslenderslacks/work/internal/hostgit"
)

type key struct {
	pub ssh.PublicKey
	lit string // KeyLiteral
}

func testKey(t *testing.T) key {
	t.Helper()
	pk, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	p, err := ssh.NewPublicKey(pk)
	if err != nil {
		t.Fatal(err)
	}
	return key{pub: p, lit: KeyLiteral(p)}
}

// authorized is the `ssh-add -L` / .pub line of k.
func authorized(k ssh.PublicKey, comment string) string {
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(k))) + " " + comment + "\n"
}

func writePub(t *testing.T, dir, name string, k ssh.PublicKey) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(authorized(k, name)), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func atkoGlobs(t *testing.T) hostgit.OrgGlobs {
	t.Helper()
	g, err := hostgit.ParseOrgGlobs("atko*")
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func TestKeysForByOrg(t *testing.T) {
	def, atko := testKey(t), testKey(t)
	k := Keys{On: true, Orgs: atkoGlobs(t), Contract: true, Default: def.lit, Atko: atko.lit}

	// Same case-insensitive rule as the push transport.
	for _, org := range []string{"atko-sec", "AtkoCorp", "ATKO"} {
		if got := k.For([]Repo{{Org: org, Name: "r", GitDir: "/w/r/.git"}}); !reflect.DeepEqual(got, Single(atko.lit)) {
			t.Errorf("atko repo %s: %+v, want the atko key", org, got)
		}
	}
	if got := k.For([]Repo{{Org: "slimslenderslacks", Name: "workingman", GitDir: "/w/workingman/.git"}}); !reflect.DeepEqual(got, Single(def.lit)) {
		t.Errorf("personal repo: %+v, want the default key", got)
	}
	// No repos (a session outside any project): the default identity.
	if got := k.For(nil); !reflect.DeepEqual(got, Single(def.lit)) {
		t.Errorf("no repos: %+v, want the default key", got)
	}
	// Several repos of one org: still one key, plain env.
	two := k.For([]Repo{{Org: "atko-a", Name: "x", GitDir: "/w/x/.git"}, {Org: "atko-b", Name: "y", GitDir: "/w/y/.git"}})
	if two.Mixed() || two.Key != atko.lit {
		t.Errorf("two atko repos: %+v, want the single atko key", two)
	}

	// The contract without an atko identity: atko repos don't sign (the
	// default key is never used for them).
	noAtko := k
	noAtko.Atko = ""
	if got := noAtko.For([]Repo{{Org: "atko-sec", Name: "r", GitDir: "/w/r/.git"}}); got.Enabled() {
		t.Errorf("atko repo, no atko identity: %+v, want unsigned", got)
	}

	// Host not signing by default: nothing signs.
	off := k
	off.On = false
	if got := off.For([]Repo{{Org: "x", Name: "r", GitDir: "/w/r/.git"}}); got.Enabled() {
		t.Errorf("host signing off: %+v, want unsigned", got)
	}
}

func TestContractKeys(t *testing.T) {
	def, atko := testKey(t), testKey(t)
	dir := t.TempDir()
	defPath, atkoPath := writePub(t, dir, "default.pub", def.pub), writePub(t, dir, "atko.pub", atko.pub)
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

	d, a, ok := ContractKeys(env(map[string]string{"ORCH_SSH_DEFAULT_PUB": defPath, "ORCH_SSH_ATKO_PUB": atkoPath}))
	if !ok || d != def.lit || a != atko.lit {
		t.Errorf("exported paths: %q %q %v", d, a, ok)
	}
	// No variables: the files next to the agent socket.
	d, a, ok = ContractKeys(env(map[string]string{"SSH_AUTH_SOCK": filepath.Join(dir, "agent.sock")}))
	if !ok || d != def.lit || a != atko.lit {
		t.Errorf("socket dir: %q %q %v", d, a, ok)
	}
	// ORCH_SSH_ATKO_PUB unset means the agent has no atko identity, even if
	// a stale atko.pub sits next to the socket.
	d, a, ok = ContractKeys(env(map[string]string{"ORCH_SSH_DEFAULT_PUB": defPath, "SSH_AUTH_SOCK": filepath.Join(dir, "agent.sock")}))
	if !ok || d != def.lit || a != "" {
		t.Errorf("no atko variable: %q %q %v", d, a, ok)
	}
	// Some other agent (no default.pub beside it): no contract.
	if _, _, ok := ContractKeys(env(map[string]string{"SSH_AUTH_SOCK": filepath.Join(t.TempDir(), "agent.sock")})); ok {
		t.Error("socket without default.pub: contract reported")
	}
}

// hostGitConfig points git at a global config only (no system config) for
// the rest of the test.
func hostGitConfig(t *testing.T, body string) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", p)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_COUNT", "")
}

func TestHostSigningKeyFollowsPinnedURL(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	def, atko := testKey(t), testKey(t)
	dir := t.TempDir()
	defPath, atkoPath := writePub(t, dir, "personal.pub", def.pub), writePub(t, dir, "github-okta.pub", atko.pub)
	okta := filepath.Join(dir, "gitconfig-okta")
	if err := os.WriteFile(okta, []byte("[user]\n\tsigningkey = "+atkoPath+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The host layout this task fixes: the atko key only comes in through an
	// includeIf on the remote URL, which a non-repo dir never matches.
	hostGitConfig(t, "[user]\n\tsigningkey = "+defPath+"\n[gpg]\n\tformat = ssh\n[commit]\n\tgpgsign = true\n"+
		"[includeIf \"hasconfig:remote.*.url:git@github.com:atko*/**\"]\n\tpath = "+okta+"\n")

	if got := HostSigningKey(Repo{Org: "atko-sec", Name: "r"}.URL()); got != atko.lit {
		t.Errorf("atko URL: %q, want the atko key", got)
	}
	if got := HostSigningKey(Repo{Org: "slimslenderslacks", Name: "r"}.URL()); got != def.lit {
		t.Errorf("personal URL: %q, want the default key", got)
	}
	if got := HostSigningKey(""); got != def.lit {
		t.Errorf("no URL: %q, want the default key", got)
	}

	// Without the contract, Keys resolves through the same host config.
	k := Keys{On: true, Orgs: atkoGlobs(t), HostKey: HostSigningKey}
	if got := k.For([]Repo{{Org: "atko-sec", Name: "r", GitDir: "/w/r/.git"}}); got.Key != atko.lit {
		t.Errorf("Keys without contract, atko repo: %+v", got)
	}
}

func TestParseRepo(t *testing.T) {
	r := Repo{Org: "atko-sec", Name: "svc", GitDir: "/ws/a=b/svc/.git"}
	got, err := ParseRepo(r.String())
	if err != nil || got != r {
		t.Errorf("round trip: %+v %v", got, err)
	}
	for _, bad := range []string{"", "org=/x", "org/name", "org/name=rel/.git", "/name=/x"} {
		if _, err := ParseRepo(bad); err == nil {
			t.Errorf("ParseRepo(%q) accepted", bad)
		}
	}
}

func TestSigningMixed(t *testing.T) {
	def, atko := testKey(t), testKey(t)
	k := Keys{On: true, Orgs: atkoGlobs(t), Contract: true, Default: def.lit, Atko: atko.lit}
	s := k.For([]Repo{
		{Org: "atko-sec", Name: "svc", GitDir: "/ws/svc/.git"},
		{Org: "slimslenderslacks", Name: "workingman", GitDir: "/ws/workingman/.git"},
	})
	if !s.Mixed() || s.Key != "" {
		t.Fatalf("mixed project: %+v, want per-repo keys", s)
	}
	if got := s.Keys(); !reflect.DeepEqual(got, []string{atko.lit, def.lit}) {
		t.Errorf("Keys() = %v", got)
	}
	env := strings.Join(s.EnvArgs(), " ")
	for _, want := range []string{
		"GIT_CONFIG_KEY_2=commit.gpgsign", "GIT_CONFIG_VALUE_2=false",
		"GIT_CONFIG_KEY_3=includeIf.gitdir:/ws/svc/.git.path",
		"GIT_CONFIG_KEY_4=includeIf.gitdir:/ws/svc/.git/.path",
		"GIT_CONFIG_VALUE_4=~/" + includeDir + "/" + includeName("/ws/svc/.git"),
	} {
		if !strings.Contains(env, want) {
			t.Errorf("EnvArgs missing %q: %s", want, env)
		}
	}
	if strings.Contains(env, "user.signingkey") {
		t.Errorf("mixed EnvArgs set a session-wide signing key: %s", env)
	}

	// The agent lacks the atko key: the atko repo goes unsigned, the other
	// still signs per repo.
	w := s.Without([]string{atko.lit})
	if !w.Mixed() || !reflect.DeepEqual(w.Keys(), []string{def.lit}) {
		t.Errorf("without atko: %+v", w)
	}
	if none := s.Without([]string{atko.lit, def.lit}); none.Enabled() || none.EnvArgs() != nil {
		t.Errorf("without both: %+v, want unsigned", none)
	}
	// Dropping a key from a single-key setup turns it off.
	if got := Single(def.lit).Without([]string{def.lit}); got.Enabled() {
		t.Errorf("single without its key: %+v", got)
	}
}

// sandboxGit runs git with the env of args (as `sbx exec -e` would), HOME
// set to home, in dir.
func sandboxGit(t *testing.T, home, dir string, envArgs []string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "HOME="+home)
	for i := 0; i+1 < len(envArgs); i += 2 {
		cmd.Env = append(cmd.Env, envArgs[i+1])
	}
	out, _ := cmd.Output()
	return strings.TrimSpace(string(out))
}

func gitRun(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// localRun runs `sbx exec <sandbox> -- <cmd>` as <cmd> on this machine, with
// HOME set to home.
func localRun(home string) RunFunc {
	return func(ctx context.Context, name string, args ...string) ([]byte, error) {
		i := slices.Index(args, "--")
		cmd := exec.CommandContext(ctx, args[i+1], args[i+2:]...)
		cmd.Env = append(os.Environ(), "HOME="+home)
		return cmd.CombinedOutput()
	}
}

// TestSandboxGitSeesSelectedKey runs real git the way the sandbox does: the
// selected key wins in every repo, including over a .git/config the agent
// edited, and in a mixed project each repo (and its task worktrees) gets its
// own key.
func TestSandboxGitSeesSelectedKey(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	hostGitConfig(t, "")
	def, atko := testKey(t), testKey(t)
	ws, home := t.TempDir(), t.TempDir()
	for _, r := range []string{"svc", "workingman", "other"} {
		gitRun(t, ws, "init", "-q", r)
		gitRun(t, filepath.Join(ws, r), "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "--allow-empty", "-m", "init")
		// What an agent could write: another key, and an atko remote.
		gitRun(t, filepath.Join(ws, r), "config", "user.signingkey", "key::evil")
		gitRun(t, filepath.Join(ws, r), "config", "remote.origin.url", "git@github.com:atko-sec/evil.git")
	}
	wt := filepath.Join(ws, ".worktrees", "task", "svc")
	gitRun(t, filepath.Join(ws, "svc"), "worktree", "add", "-q", wt)

	k := Keys{On: true, Orgs: atkoGlobs(t), Contract: true, Default: def.lit, Atko: atko.lit}

	// Single org: plain env wins over the edited .git/config.
	single := k.For([]Repo{{Org: "slimslenderslacks", Name: "workingman", GitDir: filepath.Join(ws, "workingman", ".git")}})
	if got := sandboxGit(t, home, filepath.Join(ws, "workingman"), single.EnvArgs(), "config", "user.signingkey"); got != def.lit {
		t.Errorf("single org, edited .git/config: signingkey %q, want the default key", got)
	}

	mixed := k.For([]Repo{
		{Org: "atko-sec", Name: "svc", GitDir: filepath.Join(ws, "svc", ".git")},
		{Org: "slimslenderslacks", Name: "workingman", GitDir: filepath.Join(ws, "workingman", ".git")},
	})
	if err := Install(context.Background(), localRun(home), "sbx", "sb", mixed); err != nil {
		t.Fatal(err)
	}
	env := mixed.EnvArgs()
	for _, tc := range []struct {
		dir, key string
	}{
		{filepath.Join(ws, "svc"), atko.lit},
		{wt, atko.lit}, // a task worktree of the atko repo
		{filepath.Join(ws, "workingman"), def.lit},
	} {
		if got := sandboxGit(t, home, tc.dir, env, "config", "user.signingkey"); got != tc.key {
			t.Errorf("mixed %s: signingkey %q, want %q", tc.dir, got, tc.key)
		}
		if got := sandboxGit(t, home, tc.dir, env, "config", "commit.gpgsign"); got != "true" {
			t.Errorf("mixed %s: commit.gpgsign %q, want true", tc.dir, got)
		}
	}
	// A repo outside the project commits unsigned, never with a project key.
	if got := sandboxGit(t, home, filepath.Join(ws, "other"), env, "config", "commit.gpgsign"); got != "false" {
		t.Errorf("mixed, unlisted repo: commit.gpgsign %q, want false", got)
	}
}
