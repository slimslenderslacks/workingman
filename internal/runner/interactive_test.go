package runner

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/gitsign"
	"github.com/slimslenderslacks/work/internal/sbx"
	"github.com/slimslenderslacks/work/internal/terminal"
)

// fakeSbx scripts the sbx commands a `:session` launch runs and records them.
// The launch's in-sandbox steps (sbx.RunSteps) are answered per step.
type fakeSbx struct {
	ls          string // `sbx ls --json` output
	secrets     string // `sbx secret ls --json` output
	resume      bool   // the transcript probe finds an existing conversation
	failSecrets bool   // `sbx secret ls` fails
	noKey       bool   // `ssh-add -L`: the forwarded agent holds no key
	agentKeys   string // `ssh-add -L` output when it holds keys; "" both test keys
	failCA      bool   // the extra CA install fails
	failExec    bool   // the steps exec itself fails
	codex       bool   // the agent probe reports a codex sandbox (else claude)
	mu          sync.Mutex
	cmds        [][]string
}

func (f *fakeSbx) run(_ context.Context, name string, args ...string) ([]byte, error) {
	f.mu.Lock()
	f.cmds = append(f.cmds, append([]string{name}, args...))
	f.mu.Unlock()
	switch {
	case len(args) >= 2 && args[0] == "ls":
		if f.ls == "" {
			return []byte("[]"), nil
		}
		return []byte(f.ls), nil
	case len(args) >= 1 && args[0] == "rm":
		// The removed sandbox is no longer listed.
		f.mu.Lock()
		f.ls = ""
		f.mu.Unlock()
		return nil, nil
	case len(args) >= 2 && args[0] == "secret":
		if f.failSecrets {
			return []byte("boom"), errors.New("exit status 1")
		}
		if f.secrets == "" {
			return []byte(`{"custom_secrets":[]}`), nil
		}
		return []byte(f.secrets), nil
	}
	if f.failExec {
		if _, ok := sbx.FakeSteps(args, func(string, string, string) (string, int) { return "", 0 }); ok {
			return []byte("sandbox is not running"), errors.New("exit status 1")
		}
	}
	if out, ok := sbx.FakeSteps(args, f.step); ok {
		return out, nil
	}
	return nil, nil
}

// step answers one in-sandbox step of sbx.RunSteps.
func (f *fakeSbx) step(name, _, _ string) (string, int) {
	switch name {
	case stepAgent:
		if f.codex {
			return AgentCodex, 0
		}
		return AgentClaude, 0
	case stepTranscript:
		if f.resume {
			return "", 0
		}
		return "", 2
	case stepSSHAgent:
		if f.noKey {
			return "The agent has no identities.", 1
		}
		if f.agentKeys != "" {
			return f.agentKeys, 0
		}
		return testSigningKeyLine + "\n" + testAtkoKeyLine + "\n", 0
	case stepExtraCA:
		if f.failCA {
			return "sudo: a password is required", 1
		}
		return "workingman-extra-ca: installed", 0
	}
	return "", 0
}

// snapshot is a copy of the commands recorded so far.
func (f *fakeSbx) snapshot() [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([][]string{}, f.cmds...)
}

// stepsCmd returns the recorded sbx.RunSteps exec and its step names.
func (f *fakeSbx) stepsCmd() ([]string, []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.cmds {
		var names []string
		if _, ok := sbx.FakeSteps(c[1:], func(n, _, _ string) (string, int) { names = append(names, n); return "", 0 }); ok {
			return c, names
		}
	}
	return nil, nil
}

func (f *fakeSbx) find(sub string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.cmds {
		if len(c) > 1 && c[1] == sub {
			return c
		}
	}
	return nil
}

// newGatewayServer answers POST /gateways and records the request bodies.
func newGatewayServer(t *testing.T) (*httptest.Server, *[]map[string]any) {
	t.Helper()
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/gateways" {
			var b map[string]any
			_ = json.NewDecoder(r.Body).Decode(&b)
			bodies = append(bodies, b)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]string{"id": "gw1", "url": "http://localhost:3333/gateways/gw1"})
			return
		}
		if r.URL.Path == "/healthz" {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusMethodNotAllowed) // GET /gateways/gw1: alive
	}))
	t.Cleanup(srv.Close)
	return srv, &bodies
}

// TestLaunchInteractiveSessionFollowsSbxCreate: a new `:session` sandbox is set
// up the way sbx-create.sh does it — a dynamic gateway with no servers, `sbx
// create` from the acp-kit image and kit with MCP_URL and the claude env, the
// gateway's port allowed — and the tab attaches with `sbx run`, not the ACP
// bridge.
func TestLaunchInteractiveSessionFollowsSbxCreate(t *testing.T) {
	gwSrv, bodies := newGatewayServer(t)
	launcher := &fakeLauncher{}
	fs := &fakeSbx{secrets: `{"custom_secrets":[{"scope":"global","targets":["llm.es.atko.services"]}]}`}
	r := &Runner{
		Launcher:      launcher,
		SbxPath:       "/bin/sbx",
		Kit:           "/kits/acp-kit",
		Image:         "acp:1",
		SessionsRoot:  filepath.Join(t.TempDir(), "sessions"),
		MCPGatewayURL: gwSrv.URL,
		// The task default must not leak into :session.
		MCPGatewayServers: []string{"github"},
		sbxRun:            fs.run,
	}

	target, err := r.LaunchInteractive(context.Background(), InteractiveSpec{
		SandboxName:     "session-widget",
		Workspaces:      []string{"/ws/widget", "/orch/widget"},
		Cwd:             "/ws/widget",
		ClaudeSessionID: "abc",
		Name:            "session-widget",
	})
	if err != nil {
		t.Fatalf("LaunchInteractive: %v", err)
	}
	if target != "session-widget" {
		t.Errorf("target = %q", target)
	}

	if len(*bodies) != 1 {
		t.Fatalf("POST /gateways bodies = %v, want one", *bodies)
	}
	if b := (*bodies)[0]; b["dynamic"] != true || len(b["servers"].([]any)) != 0 {
		t.Errorf("gateway request = %v, want dynamic with no servers", b)
	}

	wantEnv := []string{"-e", "MCP_URL=http://host.docker.internal:3333/gateways/gw1"}
	for _, kv := range sbx.ClaudeEnv {
		wantEnv = append(wantEnv, "-e", kv)
	}
	wantEnv = append(wantEnv, "-e", sbx.GatewayBaseURLEnv)

	create := fs.find("create")
	wantCreate := append([]string{"/bin/sbx", "create", "claude", "--name", "session-widget"}, wantEnv...)
	wantCreate = append(wantCreate, "--kit", "/kits/acp-kit", "-t", "acp:1", "--pull", "missing", "/ws/widget", "/orch/widget")
	if !reflect.DeepEqual(create, wantCreate) {
		t.Errorf("create = %v\nwant     %v", create, wantCreate)
	}
	if pol := fs.find("policy"); pol == nil || !strings.Contains(strings.Join(pol, " "), "session-widget") {
		t.Errorf("no gateway policy applied: %v", fs.cmds)
	}

	wantRun := append([]string{"/bin/sbx", "run", "--name", "session-widget"}, wantEnv...)
	wantRun = append(wantRun, "--", "--session-id", "abc")
	if !reflect.DeepEqual(innerCommand(launcher.last.Command), wantRun) {
		t.Errorf("command = %v\nwant      %v", launcher.last.Command, wantRun)
	}
	if launcher.last.Workspace != "/ws/widget" {
		t.Errorf("tab workspace = %q", launcher.last.Workspace)
	}
	for _, c := range fs.cmds {
		if strings.Contains(strings.Join(c, " "), "claude-acp-client --") || (len(c) > 2 && c[1] == "exec" && c[2] == "-it") {
			t.Errorf("must not go through sbx exec -it / the ACP bridge: %v", c)
		}
	}
}

// Re-opening reuses the sandbox (no create), resumes the conversation, and
// still hands the session MCP_URL.
func TestLaunchInteractiveSessionReusesAndResumes(t *testing.T) {
	gwSrv, _ := newGatewayServer(t)
	launcher := &fakeLauncher{}
	// sbx's WARN lines around the list (concurrent starts) are skipped.
	fs := &fakeSbx{ls: "WARN: docker hub refresh lock held by another process\n" +
		`[{"name":"session-widget","workspaces":["/orch/widget","/ws/widget"]}]` +
		"\nWARN: docker hub refresh lock held by another process: context deadline exceeded\n", resume: true}
	r := &Runner{
		Launcher:      launcher,
		SessionsRoot:  filepath.Join(t.TempDir(), "sessions"),
		MCPGatewayURL: gwSrv.URL,
		sbxRun:        fs.run,
	}
	if _, err := r.LaunchInteractive(context.Background(), InteractiveSpec{
		SandboxName: "session-widget", Workspaces: []string{"/ws/widget", "/orch/widget"},
		Cwd: "/ws/widget", ClaudeSessionID: "abc", Name: "session-widget",
	}); err != nil {
		t.Fatal(err)
	}
	if c := fs.find("create"); c != nil {
		t.Errorf("reused sandbox was recreated: %v", c)
	}
	if c := fs.find("rm"); c != nil {
		t.Errorf("reused sandbox was removed: %v", c)
	}
	cmd := strings.Join(innerCommand(launcher.last.Command), " ")
	if !strings.HasPrefix(cmd, "sbx run --name session-widget -e MCP_URL=http://host.docker.internal:3333/gateways/gw1") ||
		!strings.HasSuffix(cmd, "-- --resume abc") {
		t.Errorf("command = %s", cmd)
	}
	if strings.Contains(cmd, "ANTHROPIC_BASE_URL") {
		t.Errorf("no sbx secret for the LLM gateway, so no ANTHROPIC_BASE_URL: %s", cmd)
	}
}

// TestLaunchInteractiveHostShell covers the `:orch`/`:workspace` path: an empty SandboxName
// runs the command directly on the host — no sandbox ensured, no `sbx exec`
// wrapping — in the given cwd.
func TestLaunchInteractiveHostShell(t *testing.T) {
	launcher := &fakeLauncher{}
	ensured := false
	r := &Runner{
		Launcher: launcher,
		SbxPath:  "/bin/sbx",
		Sandbox:  func(context.Context, SandboxSpec) error { ensured = true; return nil },
	}

	target, err := r.LaunchInteractive(context.Background(), InteractiveSpec{
		Cwd:   "/ws/widget",
		Inner: []string{"bash"},
		Name:  "shell-widget",
	})
	if err != nil {
		t.Fatalf("LaunchInteractive: %v", err)
	}
	if ensured {
		t.Error("host shell must not create a sandbox")
	}
	if want := []string{"bash"}; !reflect.DeepEqual(launcher.last.Command, want) {
		t.Errorf("command = %v, want %v (no sbx wrapping)", launcher.last.Command, want)
	}
	if launcher.last.Workspace != "/ws/widget" {
		t.Errorf("window cwd = %q, want /ws/widget", launcher.last.Workspace)
	}
	if target != "shell-widget" {
		t.Errorf("target = %q, want shell-widget", target)
	}
}

// TestLaunchInteractiveInjectsSigning covers the `:session` fix: with a git
// identity and a signing key set — and a preflight that finds a key in the
// forwarded agent — the wrapped `sbx exec` carries the GIT_AUTHOR_*/COMMITTER_*
// identity env AND the GIT_CONFIG_* signing env, so commits in the window are
// attributed and SSH-signed just like the ACP commit agent.
func TestLaunchInteractiveInjectsSigning(t *testing.T) {
	launcher := &fakeLauncher{}
	fs := &fakeSbx{}
	r := &Runner{
		Launcher: launcher,
		SbxPath:  "/bin/sbx",
		// The forwarded agent holds a key → signing stays on.
		sbxRun: fs.run,
	}

	_, err := r.LaunchInteractive(context.Background(), InteractiveSpec{
		SandboxName: "session-widget",
		Workspaces:  []string{"/ws/widget", "/orch/widget"},
		Cwd:         "/ws/widget",
		Name:        "session-widget",
		GitName:     "Jim Clark",
		GitEmail:    "jim@example.com",
		Signing:     gitsign.Single(testSigningKey),
	})
	if err != nil {
		t.Fatalf("LaunchInteractive: %v", err)
	}

	want := []string{"/bin/sbx", "run", "--name", "session-widget"}
	for _, kv := range sbx.ClaudeEnv {
		want = append(want, "-e", kv)
	}
	want = append(want,
		"-e", "GIT_AUTHOR_NAME=Jim Clark",
		"-e", "GIT_AUTHOR_EMAIL=jim@example.com",
		"-e", "GIT_COMMITTER_NAME=Jim Clark",
		"-e", "GIT_COMMITTER_EMAIL=jim@example.com",
		"-e", "GIT_CONFIG_COUNT=4",
		"-e", "GIT_CONFIG_KEY_0=user.signingkey",
		"-e", "GIT_CONFIG_VALUE_0="+testSigningKey,
		"-e", "GIT_CONFIG_KEY_1=gpg.format",
		"-e", "GIT_CONFIG_VALUE_1=ssh",
		"-e", "GIT_CONFIG_KEY_2=gpg.ssh.program",
		"-e", "GIT_CONFIG_VALUE_2=ssh-keygen",
		"-e", "GIT_CONFIG_KEY_3=commit.gpgsign",
		"-e", "GIT_CONFIG_VALUE_3=true",
	)
	if !reflect.DeepEqual(innerCommand(launcher.last.Command), want) {
		t.Errorf("command = %v\nwant %v", launcher.last.Command, want)
	}
}

// TestLaunchInteractiveSigningDegradesWhenAgentEmpty covers the safety valve:
// when the forwarded agent holds no key, forcing commit.gpgsign on would make
// every `git commit` hard-fail, so signing is dropped (no GIT_CONFIG_* env)
// while the git identity is still injected.
func TestLaunchInteractiveSigningDegradesWhenAgentEmpty(t *testing.T) {
	launcher := &fakeLauncher{}
	// `ssh-add -L` exits non-zero when the agent has no identities.
	fs := &fakeSbx{noKey: true}
	r := &Runner{
		Launcher: launcher,
		SbxPath:  "/bin/sbx",
		sbxRun:   fs.run,
	}

	_, err := r.LaunchInteractive(context.Background(), InteractiveSpec{
		SandboxName: "session-widget",
		Workspaces:  []string{"/ws/widget"},
		Cwd:         "/ws/widget",
		Name:        "session-widget",
		GitName:     "Jim Clark",
		GitEmail:    "jim@example.com",
		Signing:     gitsign.Single(testSigningKey),
	})
	if err != nil {
		t.Fatalf("LaunchInteractive: %v", err)
	}

	cmd := innerCommand(launcher.last.Command)
	for _, arg := range cmd {
		if strings.HasPrefix(arg, "GIT_CONFIG_") {
			t.Fatalf("signing env %q injected despite an empty agent; command: %v", arg, cmd)
		}
	}
	// Identity must still be present — only signing degrades.
	if !containsArg(cmd, "GIT_AUTHOR_NAME=Jim Clark") {
		t.Errorf("identity env dropped along with signing; command: %v", cmd)
	}
}

// TestLaunchInteractiveMixedOrgSigning: a session over an atko repo and a
// personal one signs each with its own key, through includes written into
// the sandbox before the tab starts; a key the agent lacks is dropped.
func TestLaunchInteractiveMixedOrgSigning(t *testing.T) {
	launcher := &fakeLauncher{}
	fs := &fakeSbx{agentKeys: testSigningKeyLine + "\n"} // no atko identity
	r := &Runner{Launcher: launcher, SbxPath: "/bin/sbx", sbxRun: fs.run}
	if _, err := r.LaunchInteractive(context.Background(), InteractiveSpec{
		SandboxName: "session-widget",
		Workspaces:  []string{"/ws/widget"},
		Cwd:         "/ws/widget",
		Name:        "session-widget",
		Signing:     testMixedSigning(),
	}); err != nil {
		t.Fatalf("LaunchInteractive: %v", err)
	}
	var install string
	for _, c := range fs.snapshot() {
		if j := strings.Join(c, " "); strings.Contains(j, "workingman/signing") {
			install = j
		}
	}
	if !strings.Contains(install, testSigningKey) || strings.Contains(install, testAtkoKey) {
		t.Errorf("include install exec = %q, want the default key's include only", install)
	}
	env := strings.Join(innerCommand(launcher.last.Command), " ")
	if !strings.Contains(env, "includeIf.gitdir:/ws/workingman/.git.path") || strings.Contains(env, "/ws/svc/.git") || strings.Contains(env, "user.signingkey") {
		t.Errorf("command = %s", env)
	}
}

func containsArg(args []string, want string) bool {
	for _, a := range args {
		if a == want {
			return true
		}
	}
	return false
}

func TestLaunchInteractiveValidates(t *testing.T) {
	r := &Runner{Launcher: &fakeLauncher{}, Sandbox: func(context.Context, SandboxSpec) error { return nil }}
	// A sandboxed session (SandboxName set) needs at least one workspace mount.
	if _, err := r.LaunchInteractive(context.Background(), InteractiveSpec{Name: "w", SandboxName: "s"}); err == nil {
		t.Error("expected an error with no workspaces for a sandboxed session")
	}
	// Every launch needs a command to run.
	if _, err := r.LaunchInteractive(context.Background(), InteractiveSpec{Name: "w", Cwd: "/ws"}); err == nil {
		t.Error("expected an error with no inner command")
	}
	noLauncher := &Runner{Sandbox: func(context.Context, SandboxSpec) error { return nil }}
	if _, err := noLauncher.LaunchInteractive(context.Background(), InteractiveSpec{Name: "w", Cwd: "/ws", Inner: []string{"bash"}}); err == nil {
		t.Error("expected an error with no launcher")
	}
}

// TestLaunchInteractivePassesTitle: the tab is titled after the work stream.
func TestLaunchInteractivePassesTitle(t *testing.T) {
	launcher := &fakeLauncher{}
	r := &Runner{Launcher: launcher}
	if _, err := r.LaunchInteractive(context.Background(), InteractiveSpec{
		Cwd:   "/ws/widget",
		Inner: []string{"bash"},
		Name:  "shell-widget",
		Title: "widget",
	}); err != nil {
		t.Fatalf("LaunchInteractive: %v", err)
	}
	if launcher.last.Name != "shell-widget" || launcher.last.Title != "widget" {
		t.Errorf("spec name/title = %q/%q, want shell-widget/widget", launcher.last.Name, launcher.last.Title)
	}
}

// fakeTabOpener is a launcher that reports the session's tab is already open,
// the way terminal.TabLauncher.Open does.
type fakeTabOpener struct {
	fakeLauncher
	opened []agent.Spec
}

func (f *fakeTabOpener) Open(_ context.Context, spec agent.Spec) (*terminal.TabSession, error) {
	f.opened = append(f.opened, spec)
	return nil, &terminal.AlreadyOpenError{Name: spec.Name, Title: spec.Title}
}

// TestLaunchInteractiveReportsAlreadyOpen: when the launcher focused an
// already-open tab instead of opening a new one, LaunchInteractive passes the
// *terminal.AlreadyOpenError through unwrapped (so the TUI can warn) and still
// ensures nothing else was launched.
func TestLaunchInteractiveReportsAlreadyOpen(t *testing.T) {
	opener := &fakeTabOpener{}
	r := &Runner{Launcher: opener}
	_, err := r.LaunchInteractive(context.Background(), InteractiveSpec{
		Cwd:   "/ws/widget",
		Inner: []string{"bash"},
		Name:  "shell-widget",
		Title: "widget",
	})
	var already *terminal.AlreadyOpenError
	if !errors.As(err, &already) || already.Title != "widget" {
		t.Fatalf("err = %v, want an AlreadyOpenError for widget", err)
	}
	if len(opener.opened) != 1 || opener.last.Name != "" {
		t.Errorf("Open calls = %v, Launch spec = %+v; want exactly one Open and no Launch", opener.opened, opener.last)
	}
}

// fakePlacedOpener is a launcher that can place tabs, the way
// terminal.TabLauncher.OpenPlaced does; it records each placement.
type fakePlacedOpener struct {
	fakeTabOpener
	placements []terminal.Placement
}

func (f *fakePlacedOpener) OpenPlaced(_ context.Context, spec agent.Spec, p terminal.Placement) (*terminal.TabSession, error) {
	f.opened = append(f.opened, spec)
	f.placements = append(f.placements, p)
	return nil, nil
}

// InteractiveSpec.Placement reaches a launcher that can place tabs, through
// OpenPlaced rather than Open; empty asks for the terminal's default.
func TestLaunchInteractivePassesPlacement(t *testing.T) {
	opener := &fakePlacedOpener{}
	r := &Runner{Launcher: opener}
	for _, p := range []terminal.Placement{terminal.PlacementPanel, terminal.PlacementDefault} {
		target, err := r.LaunchInteractive(context.Background(), InteractiveSpec{
			Cwd: "/ws/widget", Inner: []string{"bash"}, Name: "shell-widget", Placement: p,
		})
		if err != nil || target != "shell-widget" {
			t.Fatalf("LaunchInteractive(%q) = %q, %v", p, target, err)
		}
	}
	want := []terminal.Placement{terminal.PlacementPanel, terminal.PlacementDefault}
	if !reflect.DeepEqual(opener.placements, want) {
		t.Errorf("placements = %q, want %q", opener.placements, want)
	}
	if len(opener.opened) != 2 || opener.last.Name != "" {
		t.Errorf("OpenPlaced calls = %d, Launch spec = %+v; want two OpenPlaced and no Open/Launch", len(opener.opened), opener.last)
	}
}

// A Banner is printed before the command, which then exec's in its place, so
// the tab's pid is still the command's own.
func TestLaunchInteractiveBanner(t *testing.T) {
	launcher := &fakeLauncher{}
	r := &Runner{Launcher: launcher}
	if _, err := r.LaunchInteractive(context.Background(), InteractiveSpec{
		Inner: []string{"bash"}, Cwd: "/x", Name: "n", Banner: "careful\nnow",
	}); err != nil {
		t.Fatal(err)
	}
	want := []string{"sh", "-c", `printf '%s\n\n' "$0"; exec "$@"`, "careful\nnow", "bash"}
	if !reflect.DeepEqual(launcher.last.Command, want) {
		t.Errorf("command = %q, want %q", launcher.last.Command, want)
	}
	out, err := exec.Command(want[0], append(want[1:4], "echo", "ran")...).Output()
	if err != nil || string(out) != "careful\nnow\n\nran\n" {
		t.Errorf("wrapped output = %q %v", out, err)
	}
}

// A sandbox tab always exits 0 (leaving the sandbox is normal), and an
// ExitNotice is printed after the command ends.
func TestLaunchInteractiveCleanExit(t *testing.T) {
	gwSrv, _ := newGatewayServer(t)
	launcher := &fakeLauncher{}
	fs := &fakeSbx{}
	r := &Runner{Launcher: launcher, SbxPath: "/bin/sbx", SessionsRoot: filepath.Join(t.TempDir(), "sessions"), MCPGatewayURL: gwSrv.URL, BootstrapDir: t.TempDir(), sbxRun: fs.run}
	if _, err := r.LaunchInteractive(context.Background(), InteractiveSpec{
		SandboxName: "ix-w", Workspaces: []string{"/ws"}, Cwd: "/ws", Name: "ix-w",
		Banner: "hi", ExitNotice: "sandbox ix-w remains: sbx rm ix-w",
	}); err != nil {
		t.Fatal(err)
	}
	cmd := launcher.last.Command
	if cmd[0] != "sh" || cmd[1] != "-c" || cmd[2] != bootstrapScript || cmd[3] != "hi" || cmd[4] != "sandbox ix-w remains: sbx rm ix-w" {
		t.Fatalf("command = %q", cmd)
	}
	if got := innerCommand(cmd); len(got) < 4 || got[0] != "/bin/sbx" || got[1] != "run" {
		t.Fatalf("attach command = %q", got)
	}
	// Run the tab's script with a failing command in place of sbx.
	if err := os.WriteFile(filepath.Join(cmd[5], "ready"), []byte("set -- sh -c 'echo attached; exit 7'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := exec.Command(cmd[0], cmd[1:]...)
	c.Stdin = strings.NewReader("\n")
	out, err := c.Output()
	if err != nil {
		t.Errorf("wrapper must exit 0, got %v", err)
	}
	for _, want := range []string{"hi\n\n", "Creating sandbox ix-w", "Attaching to ix-w", "attached\n", "sbx rm ix-w"} {
		if !strings.Contains(string(out), want) {
			t.Errorf("output lacks %q: %q", want, out)
		}
	}
	if _, err := os.Stat(cmd[5]); !os.IsNotExist(err) {
		t.Errorf("handoff dir left behind: %v", err)
	}
}

// Without a notice a sandbox tab still exits 0 and prints nothing extra.
func TestWithCleanExitNoNotice(t *testing.T) {
	cmd := withCleanExit("", "", []string{"sh", "-c", "echo ran; exit 3"})
	c := exec.Command(cmd[0], cmd[1:]...)
	out, err := c.Output()
	if err != nil || string(out) != "ran\n" {
		t.Errorf("out = %q err = %v", out, err)
	}
}

// innerCommand is the command a tab runs: for a sandbox tab the attach
// command its setup handed it, otherwise the command minus the clean-exit
// wrapper.
func innerCommand(cmd []string) []string {
	return TabAttachCommand(cmd)
}

func TestRemoveSandboxRunsSbxRm(t *testing.T) {
	fs := &fakeSbx{}
	r := &Runner{SbxPath: "/bin/sbx", SessionsRoot: filepath.Join(t.TempDir(), "sessions"), sbxRun: fs.run}
	if err := r.RemoveSandbox(context.Background(), "ix-demo"); err != nil {
		t.Fatal(err)
	}
	if c := fs.find("rm"); len(c) != 4 || c[2] != "--force" || c[3] != "ix-demo" {
		t.Errorf("rm command = %v (all: %v)", c, fs.cmds)
	}
}
