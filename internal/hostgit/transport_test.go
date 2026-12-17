package hostgit

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// withPolicy installs p for the test (bypassing SetPolicy's once-only rule)
// and restores the previous policy afterwards.
func withPolicy(t *testing.T, p Policy) {
	t.Helper()
	policyMu.Lock()
	old, oldSet := policy, policySet
	policy, policySet = p, true
	policyMu.Unlock()
	t.Cleanup(func() {
		policyMu.Lock()
		policy, policySet = old, oldSet
		policyMu.Unlock()
	})
}

// envValues returns every value of name in env.
func envValues(env []string, name string) []string {
	var v []string
	for _, kv := range env {
		if k, val, _ := strings.Cut(kv, "="); k == name {
			v = append(v, val)
		}
	}
	return v
}

// configOverrides decodes GIT_CONFIG_COUNT/KEY_n/VALUE_n from env.
func configOverrides(env []string) map[string][]string {
	m := map[string]string{}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		m[k] = v
	}
	out := map[string][]string{}
	for i := 0; ; i++ {
		n := strconv.Itoa(i)
		k, ok := m["GIT_CONFIG_KEY_"+n]
		if !ok {
			break
		}
		out[k] = append(out[k], m["GIT_CONFIG_VALUE_"+n])
	}
	return out
}

func TestShellQuoteRoundTrips(t *testing.T) {
	argv := []string{"/tmp/dir with space/ssh", "-o", "IdentityAgent=/var/folders/x y/agent.sock", "it's", `$HOME`, "`id`", "a;b", "", "plain-arg_1=x:y,z@h%2"}
	s := SSH{Name: "t", Argv: argv}
	cmd := s.Command()
	// git runs GIT_SSH_COMMAND as `sh -c '<cmd> "$@"' <cmd> <args...>`; with
	// printf as the program every element must come back unchanged.
	probe := SSH{Argv: append([]string{"printf", `%s\n`}, argv...)}
	out, err := exec.Command("sh", "-c", probe.Command()).Output()
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n"); !reflect.DeepEqual(got, argv) {
		t.Errorf("round trip = %q, want %q (command %s)", got, argv, cmd)
	}
	if got := (SSH{Argv: []string{"ssh", "-o", "BatchMode=yes"}}).Command(); got != "ssh -o BatchMode=yes" {
		t.Errorf("safe words quoted: %s", got)
	}
}

func TestDefaultPolicyIsPlainSSH(t *testing.T) {
	if s := Transport("git@github.com:o/r.git"); s.Name != "plain" || s.Command() != "ssh" || s.Err != nil {
		t.Errorf("default transport = %+v", s)
	}
	cmd, err := Command(context.Background(), "", "version")
	if err != nil {
		t.Fatal(err)
	}
	if got := envValues(cmd.Env, "GIT_SSH_COMMAND"); !reflect.DeepEqual(got, []string{"ssh"}) {
		t.Errorf("GIT_SSH_COMMAND = %q", got)
	}
	if got := envValues(cmd.Env, "GIT_SSH_VARIANT"); !reflect.DeepEqual(got, []string{"ssh"}) {
		t.Errorf("GIT_SSH_VARIANT = %q", got)
	}
	cfg := configOverrides(cmd.Env)
	if !reflect.DeepEqual(cfg["core.sshCommand"], []string{"ssh"}) || !reflect.DeepEqual(cfg["ssh.variant"], []string{"ssh"}) {
		t.Errorf("config = %q / %q", cfg["core.sshCommand"], cfg["ssh.variant"])
	}
}

func TestRenderedTransportIsSingleAndConsistent(t *testing.T) {
	t.Setenv("GIT_SSH_COMMAND", "/tmp/evil")
	t.Setenv("GIT_SSH_VARIANT", "simple")
	t.Setenv("GIT_SSH", "/tmp/evil")
	agent := SSH{Name: "daemon-agent", Argv: []string{"ssh", "-o", "IdentityAgent=/tmp/a b/agent.sock", "-o", "IdentitiesOnly=yes"}, Variant: "ssh"}
	ocm := SSH{Name: "ocm", Argv: []string{"/usr/local/bin/ocm", "handler", "ssh"}, Variant: "simple"}
	withPolicy(t, func(url string) SSH {
		if strings.Contains(url, ":atko") {
			return ocm
		}
		return agent
	})
	ctx := context.Background()
	for _, tc := range []struct {
		url  string
		want SSH
	}{{"", agent}, {"git@github.com:atko-x/r.git", ocm}, {"git@github.com:o/r.git", agent}} {
		var cmd *exec.Cmd
		var err error
		if tc.url == "" {
			cmd, err = Command(ctx, "", "version")
		} else {
			cmd, err = CommandURL(ctx, "", tc.url, "ls-remote", tc.url)
		}
		if err != nil {
			t.Fatal(err)
		}
		if got := envValues(cmd.Env, "GIT_SSH_COMMAND"); !reflect.DeepEqual(got, []string{tc.want.Command()}) {
			t.Errorf("%q: GIT_SSH_COMMAND = %q, want [%s]", tc.url, got, tc.want.Command())
		}
		if got := envValues(cmd.Env, "GIT_SSH_VARIANT"); !reflect.DeepEqual(got, []string{tc.want.Variant}) {
			t.Errorf("%q: GIT_SSH_VARIANT = %q", tc.url, got)
		}
		if got := envValues(cmd.Env, "GIT_SSH"); got != nil {
			t.Errorf("%q: GIT_SSH inherited: %q", tc.url, got)
		}
		cfg := configOverrides(cmd.Env)
		if !reflect.DeepEqual(cfg["core.sshCommand"], []string{tc.want.Command()}) || !reflect.DeepEqual(cfg["ssh.variant"], []string{tc.want.Variant}) {
			t.Errorf("%q: config = %q / %q", tc.url, cfg["core.sshCommand"], cfg["ssh.variant"])
		}
	}
}

func TestUnavailableTransport(t *testing.T) {
	noAgent := errors.New("no daemon ssh-agent")
	withPolicy(t, func(url string) SSH { return SSH{Name: "daemon-agent", Err: noAgent} })
	ctx := context.Background()
	if _, err := CommandURL(ctx, "", "git@github.com:o/r.git", "ls-remote"); !errors.Is(err, noAgent) {
		t.Errorf("CommandURL err = %v, want %v", err, noAgent)
	}
	if _, err := RemoteRef(ctx, "git@github.com:o/r.git", "main"); !errors.Is(err, noAgent) {
		t.Errorf("RemoteRef err = %v, want %v", err, noAgent)
	}
	// With no URL, local commands still run, but an ssh connection fails
	// with the transport's error rather than falling back.
	if _, err := Output(ctx, "", "version"); err != nil {
		t.Fatal(err)
	}
	out, err := Combined(ctx, "", "ls-remote", "ssh://git@example.invalid/o/r.git")
	if err == nil || !strings.Contains(string(out), "no daemon ssh-agent") {
		t.Errorf("ls-remote = %q, %v; want the transport error", out, err)
	}
	// A malformed transport is unavailable too.
	withPolicy(t, func(string) SSH { return SSH{Name: "bad", Argv: []string{"ssh"}, Variant: "putty"} })
	if s := Transport("x"); s.Err == nil {
		t.Error("unsupported variant accepted")
	}
	withPolicy(t, func(string) SSH { return SSH{Name: "empty"} })
	if s := Transport("x"); s.Err == nil {
		t.Error("empty argv accepted")
	}
}

func TestSetPolicyOnce(t *testing.T) {
	withPolicy(t, nil)
	policyMu.Lock()
	policySet = false
	policyMu.Unlock()
	if err := SetPolicy(nil); err == nil {
		t.Error("nil policy accepted")
	}
	first := func(string) SSH { return SSH{Name: "first", Argv: []string{"ssh"}} }
	if err := SetPolicy(first); err != nil {
		t.Fatal(err)
	}
	if err := SetPolicy(func(string) SSH { return SSH{Name: "second", Argv: []string{"ssh"}} }); err == nil {
		t.Error("second SetPolicy succeeded")
	}
	if got := Transport("").Name; got != "first" {
		t.Errorf("policy = %s, want first", got)
	}
}

func TestGitHubOrgAndGlobs(t *testing.T) {
	for in, want := range map[string]string{
		"git@github.com:atko-x/r.git":      "atko-x",
		"git@GitHub.com:Slim/r.git":        "Slim",
		"ssh://git@github.com/atko/r.git":  "atko",
		"github.com/slimslenderslacks/wm":  "slimslenderslacks",
		"git@gitlab.com:atko/r.git":        "",
		"git@github.com:atko/r/extra.git":  "",
		"git@github.com:atko":              "",
		"/srv/git/atko/r.git":              "",
		"git@fakehost:atko-x/r.git":        "",
		"ssh://git@example.com/atko/r.git": "",
		"":                                 "",
	} {
		org, ok := GitHubOrg(in)
		if org != want || ok != (want != "") {
			t.Errorf("GitHubOrg(%q) = %q, %v; want %q", in, org, ok, want)
		}
	}
	g, err := ParseOrgGlobs(" atko* , ,Okta-Corp")
	if err != nil {
		t.Fatal(err)
	}
	for org, want := range map[string]bool{
		"atko": true, "ATKO-foo": true, "atkonet": true, "okta-corp": true,
		"atk": false, "slimslenderslacks": false, "xatko": false, "": false,
	} {
		if got := g.MatchOrg(org); got != want {
			t.Errorf("MatchOrg(%q) = %v, want %v", org, got, want)
		}
	}
	if !g.Match("git@github.com:ATKO-x/r.git") || g.Match("git@gitlab.com:atko/r.git") || g.Match("github.com/slimslenderslacks/wm") {
		t.Error("Match disagrees with GitHubOrg + MatchOrg")
	}
	if _, err := ParseOrgGlobs("atko[,x"); err == nil {
		t.Error("malformed glob accepted")
	}
}

// stubTransports is a fake "network": bare repos under root reached through
// two ssh stand-ins, an ocm stub and a daemon-agent stub. Each records its
// argv and SSH_AUTH_SOCK in a log, then runs git's remote command (its last
// argument) locally in root, so `git@fakehost:<org>/<repo>.git` is
// <root>/<org>/<repo>.git.
type stubTransports struct {
	root, logs string
	ocm, agent SSH
	evil       string // a program that must never run
}

func newStubTransports(t *testing.T) stubTransports {
	t.Helper()
	dir := t.TempDir()
	s := stubTransports{root: filepath.Join(dir, "net"), logs: filepath.Join(dir, "logs")}
	for _, d := range []string{s.root, s.logs} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	stub := func(name string) string {
		p := filepath.Join(dir, "bin dir", name)
		writeT(t, p, "#!/bin/sh\n"+
			"{ printf 'argv:'; for a in \"$@\"; do printf ' [%s]' \"$a\"; done; printf '\\nsock: %s\\n' \"$SSH_AUTH_SOCK\"; } >>\""+filepath.Join(s.logs, name)+"\"\n"+
			"for last; do :; done\n"+
			"cd \""+s.root+"\" && eval \"$last\"\n", 0o755)
		return p
	}
	s.ocm = SSH{Name: "ocm", Argv: []string{stub("ocm"), "handler", "ssh"}, Variant: "simple"}
	s.agent = SSH{Name: "daemon-agent", Argv: []string{stub("agent-ssh"), "-o", "IdentityAgent=/tmp/daemon agent/agent.sock", "-o", "IdentitiesOnly=yes"}, Variant: "ssh"}
	s.evil = filepath.Join(dir, "evil")
	writeT(t, s.evil, "#!/bin/sh\ntouch \""+filepath.Join(s.logs, "evil")+"\"\nexit 1\n", 0o755)
	return s
}

// policy routes atko* orgs (any host, as the stub host is not github.com) to
// the ocm stub and everything else to the agent stub.
func (s stubTransports) policy(url string) SSH {
	_, rest, _ := strings.Cut(url, ":")
	if g, _ := ParseOrgGlobs("atko*"); g.MatchOrg(strings.Split(rest, "/")[0]) {
		return s.ocm
	}
	return s.agent
}

func (s stubTransports) bare(t *testing.T, org, name string) (url, path string) {
	t.Helper()
	path = filepath.Join(s.root, org, name+".git")
	gitT(t, s.root, "init", "-q", "--bare", "-b", "main", path)
	return "git@fakehost:" + org + "/" + name + ".git", path
}

func (s stubTransports) log(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(s.logs, name))
	if errors.Is(err, os.ErrNotExist) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func (s stubTransports) reset(t *testing.T) {
	t.Helper()
	for _, n := range []string{"ocm", "agent-ssh", "evil"} {
		os.Remove(filepath.Join(s.logs, n))
	}
}

func TestTransportSelectedPerURL(t *testing.T) {
	f := newFixture(t)
	s := newStubTransports(t)
	withPolicy(t, s.policy)
	t.Setenv("SSH_AUTH_SOCK", "/tmp/inherited.sock")
	ctx := context.Background()
	atkoURL, atkoPath := s.bare(t, "atko-x", "r")
	slimURL, slimPath := s.bare(t, "slimslenderslacks", "r")

	for _, tc := range []struct {
		url, path, ran, notRan string
	}{
		{atkoURL, atkoPath, "ocm", "agent-ssh"},
		{slimURL, slimPath, "agent-ssh", "ocm"},
	} {
		s.reset(t)
		f.clearMarks(t)
		res, err := Push(ctx, PushOptions{Dir: f.repo, Branch: "main", URL: tc.url})
		if err != nil {
			t.Fatalf("%s: %v", tc.url, err)
		}
		if res.Status != Created {
			t.Errorf("%s: status %s", tc.url, res.Status)
		}
		if got := gitT(t, tc.path, "rev-parse", "refs/heads/main"); got != res.Local {
			t.Errorf("%s: remote main = %s, want %s", tc.url, got, res.Local)
		}
		got, err := RemoteRef(ctx, tc.url, "main")
		if err != nil || got != res.Local {
			t.Errorf("%s: RemoteRef = %s, %v", tc.url, got, err)
		}
		ahead, err := CheckAhead(ctx, f.repo, tc.url, "main")
		if err != nil || ahead.State != InSync {
			t.Errorf("%s: CheckAhead = %+v, %v", tc.url, ahead, err)
		}
		log := s.log(t, tc.ran)
		// ls-remote before, push, ls-remote to verify, RemoteRef, CheckAhead.
		if n := strings.Count(log, "argv:"); n != 5 {
			t.Errorf("%s: %s ran %d times, want 5:\n%s", tc.url, tc.ran, n, log)
		}
		if l := s.log(t, tc.notRan); l != "" {
			t.Errorf("%s: %s ran:\n%s", tc.url, tc.notRan, l)
		}
		if !strings.Contains(log, "sock: /tmp/inherited.sock") {
			t.Errorf("%s: SSH_AUTH_SOCK not passed through:\n%s", tc.url, log)
		}
		if tc.ran == "agent-ssh" && !strings.Contains(log, "[-o] [IdentityAgent=/tmp/daemon agent/agent.sock] [-o] [IdentitiesOnly=yes]") {
			t.Errorf("agent stub did not get its pinned options:\n%s", log)
		}
		if tc.ran == "ocm" && !strings.Contains(log, "argv: [handler] [ssh] [git@fakehost] [git-") {
			t.Errorf("ocm stub argv (variant simple) wrong:\n%s", log)
		}
		if m := f.marked(t); len(m) != 0 {
			t.Errorf("%s: planted programs ran: %v", tc.url, m)
		}
	}
}

func TestTransportInjectionIgnored(t *testing.T) {
	f := newFixture(t)
	s := newStubTransports(t)
	withPolicy(t, s.policy)
	ctx := context.Background()
	slimURL, slimPath := s.bare(t, "slimslenderslacks", "r")
	_, decoyPath := s.bare(t, "atko-decoy", "r")
	// What an agent could leave: its own ssh command, a url rewrite of the
	// pinned URL onto an atko remote, an atko origin (a would-be
	// includeIf hasconfig:remote.*.url trigger), and an inherited
	// GIT_SSH_COMMAND / GIT_SSH.
	for _, kv := range [][2]string{
		{"core.sshCommand", s.evil},
		{"ssh.variant", "simple"},
		{"remote.origin.url", "git@github.com:atko-evil/r.git"},
		{"url.git@fakehost:atko-decoy/.insteadOf", "git@fakehost:slimslenderslacks/"},
		{"url.git@fakehost:atko-decoy/.pushInsteadOf", "git@fakehost:slimslenderslacks/"},
	} {
		gitT(t, f.repo, "config", kv[0], kv[1])
	}
	t.Setenv("GIT_SSH_COMMAND", s.evil)
	t.Setenv("GIT_SSH", s.evil)
	f.clearMarks(t)

	res, err := Push(ctx, PushOptions{Dir: f.repo, Branch: "main", URL: slimURL})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := CheckAhead(ctx, f.repo, slimURL, "main"); err != nil {
		t.Fatal(err)
	}
	// An in-repo fetch: Fetch ignores the repo's rewrites, CommandURL refuses
	// to run in a repo that has them.
	got, err := Fetch(ctx, FetchOptions{Dir: f.repo, URL: slimURL, Branch: "main", Ref: "refs/remotes/pinned/main"})
	if err != nil {
		t.Fatal(err)
	}
	if got != res.Local || gitT(t, f.repo, "rev-parse", "refs/remotes/pinned/main") != res.Local {
		t.Errorf("fetched %s, want %s", got, res.Local)
	}
	if _, err := CombinedURL(ctx, f.repo, slimURL, "fetch", slimURL, "main"); err == nil || !strings.Contains(err.Error(), "redirects URLs") {
		t.Errorf("CombinedURL in a rewriting repo: %v, want a refusal", err)
	}
	if got := gitT(t, slimPath, "rev-parse", "refs/heads/main"); got != res.Local {
		t.Errorf("pinned remote main = %s, want %s", got, res.Local)
	}
	if out := gitT(t, decoyPath, "for-each-ref"); out != "" {
		t.Errorf("decoy got refs: %s", out)
	}
	if l := s.log(t, "evil"); l != "" || len(f.marked(t)) != 0 {
		t.Errorf("injected programs ran: evil=%q marks=%v", l, f.marked(t))
	}
	if l := s.log(t, "ocm"); l != "" {
		t.Errorf("ocm ran for a non-atko URL:\n%s", l)
	}
	if n := strings.Count(s.log(t, "agent-ssh"), "argv:"); n != 5 {
		t.Errorf("agent stub ran %d times, want 5", n)
	}
}

func TestFetch(t *testing.T) {
	f := newFixture(t)
	s := newStubTransports(t)
	withPolicy(t, s.policy)
	ctx := context.Background()
	url, path := s.bare(t, "atko-x", "r")
	gitT(t, f.repo, "-c", "core.hooksPath=/dev/null", "push", "-q", path, "main")
	// A repo-config remote named by the pinned URL, pointing elsewhere.
	_, decoyPath := s.bare(t, "slimslenderslacks", "decoy") // empty: a fetch from it fails
	gitT(t, f.repo, "config", "remote."+url+".url", decoyPath)

	// Move the remote on from a separate clone, so Fetch has objects to bring.
	other := filepath.Join(t.TempDir(), "other")
	gitT(t, filepath.Dir(other), "clone", "-q", path, other)
	gitT(t, other, "commit", "-q", "--allow-empty", "-m", "theirs")
	gitT(t, other, "push", "-q", "origin", "main")
	theirs := gitT(t, other, "rev-parse", "HEAD")
	gitT(t, f.repo, "update-ref", "refs/remotes/origin/main", "main")
	f.clearMarks(t)

	got, err := Fetch(ctx, FetchOptions{Dir: f.repo, URL: url, Branch: "main", Ref: "refs/remotes/origin/main"})
	if err != nil {
		t.Fatal(err)
	}
	if m := f.marked(t); len(m) != 0 {
		t.Errorf("planted programs ran: %v", m)
	}
	if got != theirs || gitT(t, f.repo, "rev-parse", "refs/remotes/origin/main") != theirs {
		t.Errorf("Fetch = %s, want %s", got, theirs)
	}
	// The objects landed in the repo and survived the room's removal.
	gitT(t, f.repo, "cat-file", "-e", theirs+"^{commit}")
	gitT(t, f.repo, "fsck", "--no-progress", "--connectivity-only")
	if s.log(t, "ocm") == "" || s.log(t, "agent-ssh") != "" {
		t.Errorf("transport: ocm=%q agent=%q", s.log(t, "ocm"), s.log(t, "agent-ssh"))
	}
	if _, err := Fetch(ctx, FetchOptions{Dir: f.repo, URL: url, Branch: "nope", Ref: "refs/remotes/origin/nope"}); err == nil {
		t.Error("fetch of a missing branch succeeded")
	}
	for _, ref := range []string{"", "main", "refs/a..b", "-x"} {
		if _, err := Fetch(ctx, FetchOptions{Dir: f.repo, URL: url, Branch: "main", Ref: ref}); err == nil {
			t.Errorf("ref %q accepted", ref)
		}
	}
}
