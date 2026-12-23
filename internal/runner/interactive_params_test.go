package runner

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/slimslenderslacks/work/internal/task"
)

func paramsRunner(t *testing.T, fs *fakeSbx, gwURL string, mod func(*Runner)) (*Runner, *fakeLauncher) {
	t.Helper()
	launcher := &fakeLauncher{}
	r := &Runner{
		Launcher:          launcher,
		SbxPath:           "/bin/sbx",
		Kit:               "/kits/acp-kit",
		Image:             "acp:1",
		SessionsRoot:      filepath.Join(t.TempDir(), "sessions"),
		MCPGatewayURL:     gwURL,
		SessionMCPServers: []string{"default-srv"},
		sbxRun:            fs.run,
	}
	if mod != nil {
		mod(r)
	}
	return r, launcher
}

func boolPtr(b bool) *bool { return &b }

// Custom StaticMCPs and DynamicMCPs reach the gateway request; the zero spec
// keeps the `:session` defaults (SessionMCPServers, dynamic).
func TestLaunchInteractiveGatewayParams(t *testing.T) {
	cases := []struct {
		name        string
		mod         func(*InteractiveSpec)
		static      func(*Runner)
		wantServers []string
		wantDynamic bool
	}{
		{"defaults", func(*InteractiveSpec) {}, nil, []string{"default-srv"}, true},
		{"custom", func(s *InteractiveSpec) { s.StaticMCPs = []string{"github", "slack"}; s.DynamicMCPs = boolPtr(false) }, nil, []string{"github", "slack"}, false},
		{"empty static overrides default", func(s *InteractiveSpec) { s.StaticMCPs = []string{} }, nil, []string{}, true},
		{"dynamic explicit on", func(s *InteractiveSpec) { s.DynamicMCPs = boolPtr(true) }, nil, []string{"default-srv"}, true},
		{"static gateway wins", func(s *InteractiveSpec) { s.DynamicMCPs = boolPtr(true) }, func(r *Runner) { r.MCPGatewayStatic = true }, []string{"default-srv"}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			gwSrv, bodies := newGatewayServer(t)
			r, _ := paramsRunner(t, &fakeSbx{}, gwSrv.URL, c.static)
			spec := InteractiveSpec{SandboxName: "ix-a", Workspaces: []string{"/ws"}, Cwd: "/ws", Name: "ix-a"}
			c.mod(&spec)
			if _, err := r.LaunchInteractive(context.Background(), spec); err != nil {
				t.Fatal(err)
			}
			if len(*bodies) != 1 {
				t.Fatalf("bodies = %v", *bodies)
			}
			b := (*bodies)[0]
			var servers []string
			for _, s := range b["servers"].([]any) {
				servers = append(servers, s.(string))
			}
			if servers == nil {
				servers = []string{}
			}
			dynamic, _ := b["dynamic"].(bool) // omitted when false
			if !reflect.DeepEqual(servers, c.wantServers) || dynamic != c.wantDynamic {
				t.Errorf("gateway request = %v, want servers %v dynamic %v", b, c.wantServers, c.wantDynamic)
			}
		})
	}
}

// --model is appended after the conversation id, only for a real model.
func TestLaunchInteractiveModelArgs(t *testing.T) {
	for _, c := range []struct {
		model  string
		resume bool
		want   []string
	}{
		{"", false, []string{"--session-id", "abc"}},
		{"default", false, []string{"--session-id", "abc"}},
		{"sonnet", false, []string{"--session-id", "abc", "--model", "sonnet"}},
		{"sonnet", true, []string{"--resume", "abc", "--model", "sonnet"}},
	} {
		gwSrv, _ := newGatewayServer(t)
		fs := &fakeSbx{resume: c.resume}
		if c.resume {
			// Only a reused sandbox is probed for a transcript.
			fs.ls = `[{"name":"ix-a","workspaces":["/ws"]}]`
		}
		r, launcher := paramsRunner(t, fs, gwSrv.URL, nil)
		if _, err := r.LaunchInteractive(context.Background(), InteractiveSpec{
			SandboxName: "ix-a", Workspaces: []string{"/ws"}, Cwd: "/ws", Name: "ix-a",
			ClaudeSessionID: "abc", Model: c.model,
		}); err != nil {
			t.Fatal(err)
		}
		cmd := innerCommand(launcher.last.Command)
		i := 0
		for i < len(cmd) && cmd[i] != "--" {
			i++
		}
		if got := cmd[i+1:]; !reflect.DeepEqual(got, c.want) {
			t.Errorf("model %q resume %v: agent args = %v, want %v", c.model, c.resume, got, c.want)
		}
	}
	// Model alone, no conversation id.
	if got := sessionAgentArgs("", true, "haiku", ""); !reflect.DeepEqual(got, []string{"--model", "haiku"}) {
		t.Errorf("model-only args = %v", got)
	}
}

// Harness selects kit and image; an unknown one fails before any sbx call.
func TestLaunchInteractiveHarness(t *testing.T) {
	gwSrv, _ := newGatewayServer(t)
	fs := &fakeSbx{}
	r, _ := paramsRunner(t, fs, gwSrv.URL, nil)
	if _, err := r.LaunchInteractive(context.Background(), InteractiveSpec{
		SandboxName: "ix-a", Workspaces: []string{"/ws"}, Cwd: "/ws", Name: "ix-a", Harness: "claude-acp",
	}); err != nil {
		t.Fatal(err)
	}
	if c := strings.Join(fs.find("create"), " "); !strings.Contains(c, "--kit /kits/acp-kit -t acp:1") {
		t.Errorf("create = %s", c)
	}

	fs2 := &fakeSbx{}
	r2, launcher := paramsRunner(t, fs2, gwSrv.URL, nil)
	_, err := r2.LaunchInteractive(context.Background(), InteractiveSpec{
		SandboxName: "ix-a", Workspaces: []string{"/ws"}, Cwd: "/ws", Name: "ix-a", Harness: "bogus",
	})
	if err == nil || !strings.Contains(err.Error(), "unknown harness") {
		t.Fatalf("err = %v", err)
	}
	if len(fs2.cmds) != 0 || launcher.last.Name != "" {
		t.Errorf("nothing should run for an unknown harness: %v", fs2.cmds)
	}
}

// The codex harness creates a codex sandbox from the codex image (no claude
// kit, codex env) and attaches with codex's arguments: `resume --last` only
// for a reused sandbox holding a Codex session, --model for a real model.
func TestLaunchInteractiveCodexHarness(t *testing.T) {
	gwSrv, _ := newGatewayServer(t)
	fs := &fakeSbx{}
	r, launcher := paramsRunner(t, fs, gwSrv.URL, nil)
	if _, err := r.LaunchInteractive(context.Background(), InteractiveSpec{
		SandboxName: "ix-a", Workspaces: []string{"/ws"}, Cwd: "/ws", Name: "ix-a",
		Harness: task.HarnessCodex, ClaudeSessionID: "abc", Model: "gpt-6.1-sol",
	}); err != nil {
		t.Fatal(err)
	}
	c := strings.Join(fs.find("create"), " ")
	for _, want := range []string{"create codex --name ix-a", "-t " + DefaultCodexImage + " --pull missing", "-e NO_BROWSER=1"} {
		if !strings.Contains(c, want) {
			t.Errorf("create lacks %q: %s", want, c)
		}
	}
	if strings.Contains(c, "--kit") || strings.Contains(c, "ANTHROPIC_DEFAULT_") {
		t.Errorf("codex create carries the claude kit or env: %s", c)
	}
	if got := agentArgsOf(launcher.last.Command); !reflect.DeepEqual(got, []string{"--model", "gpt-6.1-sol"}) {
		t.Errorf("new sandbox agent args = %v, want [--model gpt-6.1-sol]", got)
	}

	// Reused, with a Codex session: resume the latest one.
	fs = &fakeSbx{ls: `[{"name":"ix-a","workspaces":["/ws"]}]`, codex: true, resume: true}
	r, launcher = paramsRunner(t, fs, gwSrv.URL, nil)
	if _, err := r.LaunchInteractive(context.Background(), InteractiveSpec{
		SandboxName: "ix-a", Workspaces: []string{"/ws"}, Cwd: "/ws", Name: "ix-a",
		Harness: task.HarnessCodex, ClaudeSessionID: "abc", NoRecreate: true,
	}); err != nil {
		t.Fatal(err)
	}
	if got := agentArgsOf(launcher.last.Command); !reflect.DeepEqual(got, []string{"resume", "--last"}) {
		t.Errorf("reused sandbox agent args = %v, want [resume --last]", got)
	}
	if fs.find("create") != nil {
		t.Errorf("a reused codex sandbox must not be recreated: %v", fs.cmds)
	}
}

// A reused sandbox running the other agent conflicts under NoRecreate (and
// is left alone); without it, it is removed and recreated for the harness.
func TestLaunchInteractiveAgentConflict(t *testing.T) {
	ls := `[{"name":"ix-a","workspaces":["/ws"]}]`
	spec := InteractiveSpec{SandboxName: "ix-a", Workspaces: []string{"/ws"}, Cwd: "/ws", Name: "ix-a", Harness: task.HarnessCodex, NoRecreate: true}

	gwSrv, _ := newGatewayServer(t)
	fs := &fakeSbx{ls: ls} // a claude sandbox
	r, _ := paramsRunner(t, fs, gwSrv.URL, nil)
	_, err := r.LaunchInteractive(context.Background(), spec)
	var conflict *SandboxConflictError
	if !errors.As(err, &conflict) || conflict.ExistingAgent != AgentClaude || conflict.WantedAgent != AgentCodex {
		t.Fatalf("err = %v, want an agent SandboxConflictError", err)
	}
	if fs.find("rm") != nil || fs.find("create") != nil {
		t.Errorf("conflict must change nothing: %v", fs.cmds)
	}

	fs = &fakeSbx{ls: ls, codex: true} // a codex sandbox, claude wanted
	r, _ = paramsRunner(t, fs, gwSrv.URL, nil)
	spec.Harness, spec.NoRecreate = "", false
	if _, err := r.LaunchInteractive(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	if fs.find("rm") == nil || !strings.Contains(strings.Join(fs.find("create"), " "), "create claude --name ix-a") {
		t.Errorf("want remove and recreate as claude: %v", fs.cmds)
	}
}

// agentArgsOf is the agent arguments after `--` in a tab's attach command.
func agentArgsOf(command []string) []string {
	cmd := innerCommand(command)
	for i, a := range cmd {
		if a == "--" {
			return cmd[i+1:]
		}
	}
	return nil
}

// NoRecreate turns a mount mismatch into a SandboxConflictError and removes
// nothing; without it the sandbox is recreated as before.
func TestLaunchInteractiveNoRecreate(t *testing.T) {
	ls := `[{"name":"ix-a","workspaces":["/old"]}]`
	spec := InteractiveSpec{SandboxName: "ix-a", Workspaces: []string{"/ws"}, Cwd: "/ws", Name: "ix-a"}

	gwSrv, _ := newGatewayServer(t)
	fs := &fakeSbx{ls: ls}
	r, launcher := paramsRunner(t, fs, gwSrv.URL, nil)
	spec.NoRecreate = true
	_, err := r.LaunchInteractive(context.Background(), spec)
	var conflict *SandboxConflictError
	if !errors.As(err, &conflict) || conflict.Name != "ix-a" || !reflect.DeepEqual(conflict.Existing, []string{"/old"}) {
		t.Fatalf("err = %v, want SandboxConflictError", err)
	}
	if fs.find("rm") != nil || fs.find("create") != nil || launcher.last.Name != "" {
		t.Errorf("conflict must change nothing: %v", fs.cmds)
	}

	fs = &fakeSbx{ls: ls}
	r, _ = paramsRunner(t, fs, gwSrv.URL, nil)
	spec.NoRecreate = false
	if _, err := r.LaunchInteractive(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	if fs.find("rm") == nil || fs.find("create") == nil {
		t.Errorf("default behaviour is remove and recreate: %v", fs.cmds)
	}
}

// RoleInstructions reach claude as `--append-system-prompt <text>` after
// the resume/session-id/model arguments, one argv element however it is
// punctuated.
func TestLaunchInteractiveRoleInstructionsClaude(t *testing.T) {
	const prompt = "You are ix-a.\nCall `next_message` first; don't $(rm -rf /) or \"quote\" 'it'."
	for _, c := range []struct {
		model  string
		resume bool
		want   []string
	}{
		{"", false, []string{"--session-id", "abc", "--append-system-prompt", prompt}},
		{"sonnet", false, []string{"--session-id", "abc", "--model", "sonnet", "--append-system-prompt", prompt}},
		{"sonnet", true, []string{"--resume", "abc", "--model", "sonnet", "--append-system-prompt", prompt}},
		{"default", true, []string{"--resume", "abc", "--append-system-prompt", prompt}},
	} {
		gwSrv, _ := newGatewayServer(t)
		fs := &fakeSbx{resume: c.resume}
		if c.resume {
			fs.ls = `[{"name":"ix-a","workspaces":["/ws"]}]`
		}
		r, launcher := paramsRunner(t, fs, gwSrv.URL, nil)
		if _, err := r.LaunchInteractive(context.Background(), InteractiveSpec{
			SandboxName: "ix-a", Workspaces: []string{"/ws"}, Cwd: "/ws", Name: "ix-a",
			ClaudeSessionID: "abc", Model: c.model, RoleInstructions: prompt, Schedulable: true,
		}); err != nil {
			t.Fatal(err)
		}
		if got := agentArgsOf(launcher.last.Command); !reflect.DeepEqual(got, c.want) {
			t.Errorf("model %q resume %v: agent args = %q, want %q", c.model, c.resume, got, c.want)
		}
	}

	if got := sessionAgentArgs("", false, "", prompt); !reflect.DeepEqual(got, []string{"--append-system-prompt", prompt}) {
		t.Errorf("prompt-only args = %q", got)
	}
	if got := sessionAgentArgs("abc", false, "haiku", ""); !reflect.DeepEqual(got, []string{"--session-id", "abc", "--model", "haiku"}) {
		t.Errorf("no prompt: args = %q", got)
	}
}

// RoleInstructions reach Codex as `-c developer_instructions=<toml string>`,
// a top-level option before `resume --last` and `--model`, and the value
// decodes back to the text.
func TestLaunchInteractiveRoleInstructionsCodex(t *testing.T) {
	const prompt = "You are ix-a.\nCall `next_message` first; don't $(rm -rf /) or \"quote\" 'it' \\ back\\slash\ttab <&> \u00e9\x7f\x01 end"
	for _, c := range []struct {
		model  string
		resume bool
		want   []string
	}{
		{"", false, nil},
		{"gpt-6.1-sol", false, []string{"--model", "gpt-6.1-sol"}},
		{"gpt-6.1-sol", true, []string{"resume", "--last", "--model", "gpt-6.1-sol"}},
		{"default", true, []string{"resume", "--last"}},
	} {
		gwSrv, _ := newGatewayServer(t)
		fs := &fakeSbx{resume: c.resume, codex: c.resume}
		if c.resume {
			fs.ls = `[{"name":"ix-a","workspaces":["/ws"]}]`
		}
		r, launcher := paramsRunner(t, fs, gwSrv.URL, nil)
		if _, err := r.LaunchInteractive(context.Background(), InteractiveSpec{
			SandboxName: "ix-a", Workspaces: []string{"/ws"}, Cwd: "/ws", Name: "ix-a",
			Harness: task.HarnessCodex, ClaudeSessionID: "abc", Model: c.model, RoleInstructions: prompt,
		}); err != nil {
			t.Fatal(err)
		}
		got := agentArgsOf(launcher.last.Command)
		if len(got) < 2 || got[0] != "-c" || !strings.HasPrefix(got[1], "developer_instructions=") {
			t.Fatalf("model %q resume %v: agent args = %q, want -c developer_instructions=… first", c.model, c.resume, got)
		}
		if rest := got[2:]; !reflect.DeepEqual(rest, c.want) && !(len(rest) == 0 && c.want == nil) {
			t.Errorf("model %q resume %v: args after -c = %q, want %q", c.model, c.resume, rest, c.want)
		}
		decoded, err := decodeTOMLBasicString(strings.TrimPrefix(got[1], "developer_instructions="))
		if err != nil || decoded != prompt {
			t.Errorf("developer_instructions decodes to %q, %v; want %q", decoded, err, prompt)
		}
	}
}

// A harness without a role hook drops RoleInstructions: its argv is the one
// without them.
func TestHarnessWithoutRoleHookDropsRoleInstructions(t *testing.T) {
	spec := InteractiveSpec{ClaudeSessionID: "abc", Model: "haiku", RoleInstructions: "be schedulable"}
	plain := spec
	plain.RoleInstructions = ""
	for _, agent := range []string{AgentClaude, AgentCodex} {
		h := Harness{Name: "hookless", Agent: agent}
		if got, want := h.attachArgs(spec, true), h.attachArgs(plain, true); !reflect.DeepEqual(got, want) {
			t.Errorf("%s without a role hook: args = %q, want %q", agent, got, want)
		}
		h.RoleHook = true
		if got := strings.Join(h.attachArgs(spec, true), " "); !strings.Contains(got, "be schedulable") {
			t.Errorf("%s with a role hook: args = %q lack the text", agent, got)
		}
	}
	r := &Runner{Image: "img"}
	for _, name := range r.Registry().Names() {
		if h, err := r.Harness(name); err != nil || !h.RoleHook {
			t.Errorf("Harness(%s) = %+v, %v; want a role hook", name, h, err)
		}
	}
}

// decodeTOMLBasicString decodes a TOML basic string (toml.io/en/v1.0.0
// #string) strictly: the escapes TOML defines and no raw control
// characters other than tab, so the test fails on anything Codex's TOML
// parser would reject or read differently.
func decodeTOMLBasicString(s string) (string, error) {
	if len(s) < 2 || s[0] != '"' || s[len(s)-1] != '"' {
		return "", fmt.Errorf("not a basic string: %q", s)
	}
	var b strings.Builder
	rs := []rune(s[1 : len(s)-1])
	for i := 0; i < len(rs); i++ {
		c := rs[i]
		switch {
		case c == '"':
			return "", fmt.Errorf("unescaped quote at %d", i)
		case c == 0x7f || (c < 0x20 && c != '\t'):
			return "", fmt.Errorf("raw control character %U at %d", c, i)
		case c != '\\':
			b.WriteRune(c)
			continue
		}
		i++
		if i >= len(rs) {
			return "", errors.New("trailing backslash")
		}
		switch rs[i] {
		case 'b':
			b.WriteRune('\b')
		case 't':
			b.WriteRune('\t')
		case 'n':
			b.WriteRune('\n')
		case 'f':
			b.WriteRune('\f')
		case 'r':
			b.WriteRune('\r')
		case '"':
			b.WriteRune('"')
		case '\\':
			b.WriteRune('\\')
		case 'u', 'U':
			n := 4
			if rs[i] == 'U' {
				n = 8
			}
			if i+n >= len(rs) {
				return "", errors.New("short unicode escape")
			}
			v, err := strconv.ParseUint(string(rs[i+1:i+1+n]), 16, 32)
			if err != nil {
				return "", err
			}
			b.WriteRune(rune(v))
			i += n
		default:
			return "", fmt.Errorf("invalid escape \\%c", rs[i])
		}
	}
	return b.String(), nil
}

// A spec without RoleInstructions attaches with exactly today's argv, for
// claude and for codex, and Schedulable alone changes nothing.
func TestLaunchInteractiveNoAppendPromptArgvUnchanged(t *testing.T) {
	launch := func(spec InteractiveSpec) []string {
		t.Helper()
		gwSrv, _ := newGatewayServer(t)
		r, launcher := paramsRunner(t, &fakeSbx{}, gwSrv.URL, nil)
		if _, err := r.LaunchInteractive(context.Background(), spec); err != nil {
			t.Fatal(err)
		}
		return innerCommand(launcher.last.Command)
	}
	base := InteractiveSpec{SandboxName: "ix-a", Workspaces: []string{"/ws"}, Cwd: "/ws", Name: "ix-a", ClaudeSessionID: "abc", Model: "haiku"}
	got := launch(base)
	i := slices.Index(got, "--")
	if i < 0 || !reflect.DeepEqual(got[i:], []string{"--", "--session-id", "abc", "--model", "haiku"}) {
		t.Fatalf("argv = %q", got)
	}
	if !reflect.DeepEqual(got[:3], []string{"/bin/sbx", "run", "--name"}) || slices.Contains(got, "--append-system-prompt") {
		t.Errorf("argv = %q", got)
	}
	marked := base
	marked.Schedulable = true
	if again := launch(marked); strings.Join(again, "\x00") != strings.Join(got, "\x00") {
		t.Errorf("Schedulable changed the argv:\n%q\n%q", again, got)
	}

	codex := base
	codex.Harness = task.HarnessCodex
	got = launch(codex)
	i = slices.Index(got, "--")
	if i < 0 || !reflect.DeepEqual(got[i:], []string{"--", "--model", "haiku"}) || slices.Contains(got, "-c") {
		t.Fatalf("codex argv = %q", got)
	}
	marked = codex
	marked.Schedulable = true
	if again := launch(marked); strings.Join(again, "\x00") != strings.Join(got, "\x00") {
		t.Errorf("Schedulable changed the codex argv:\n%q\n%q", again, got)
	}
}
