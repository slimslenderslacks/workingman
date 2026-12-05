package runner

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/policy"
	"github.com/slimslenderslacks/work/internal/prompts"
	"github.com/slimslenderslacks/work/internal/session"
)

func TestWorkingmanWorkspaces(t *testing.T) {
	cases := []struct {
		name    string
		scratch string
		rw      []string
		ro      []string
		want    []string
	}{
		{
			name:    "scratch first and writable, everything else read-only",
			scratch: "/s/workingman-agent",
			ro:      []string{"/orch", "/s/state", "/s/sessions"},
			want:    []string{"/s/workingman-agent", "/orch:ro", "/s/state:ro", "/s/sessions:ro"},
		},
		{
			name:    "duplicates collapse, first wins",
			scratch: "/s/w",
			ro:      []string{"/orch", "/orch", "/orch/"},
			want:    []string{"/s/w", "/orch:ro"},
		},
		{
			name:    "a mount under another read-only mount is dropped",
			scratch: "/s/w",
			ro:      []string{"/orch/logs", "/orch", "/other"},
			want:    []string{"/s/w", "/orch:ro", "/other:ro"},
		},
		{
			name:    "a read-only mount that would contain the scratch dir is dropped",
			scratch: "/s/w",
			ro:      []string{"/s", "/orch"},
			want:    []string{"/s/w", "/orch:ro"},
		},
		{
			name:    "a read-only mount inside the scratch dir is dropped",
			scratch: "/s/w",
			ro:      []string{"/s/w/inner", "/orch"},
			want:    []string{"/s/w", "/orch:ro"},
		},
		{
			name:    "writable mounts follow the scratch dir, unsuffixed, before the read-only ones",
			scratch: "/s/w",
			rw:      []string{"/orch", "/orch2"},
			ro:      []string{"/s/state"},
			want:    []string{"/s/w", "/orch", "/orch2", "/s/state:ro"},
		},
		{
			name:    "a read-only mount under or over a writable one is dropped",
			scratch: "/s/w",
			rw:      []string{"/orch"},
			ro:      []string{"/orch/logs", "/", "/other"},
			want:    []string{"/s/w", "/orch", "/other:ro"},
		},
		{
			name:    "a writable mount overlapping scratch or nested in another is dropped",
			scratch: "/s/w",
			rw:      []string{"/s", "/s/w/x", "/orch/sub", "/orch"},
			want:    []string{"/s/w", "/orch"},
		},
		{
			name:    "blank entries ignored",
			scratch: "/s/w",
			ro:      []string{"", "  ", "/orch"},
			want:    []string{"/s/w", "/orch:ro"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := workingmanWorkspaces(tc.scratch, tc.rw, tc.ro)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("workingmanWorkspaces = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestWorkingmanSandboxNamesAreProjectIndependent(t *testing.T) {
	if got := ACPSandboxNameFor(agent.WorkingmanAgent, "", ""); got != "workingman-agent" {
		t.Errorf("ACPSandboxNameFor = %q, want workingman-agent", got)
	}
	// A stray project path must not leak into the name.
	if got := ACPSandboxNameFor(agent.WorkingmanAgent, "/orch/myproj/project.yaml", ""); got != "workingman-agent" {
		t.Errorf("ACPSandboxNameFor with a project path = %q, want workingman-agent", got)
	}
	// The legacy (non-ACP) derivation has no sandbox for it.
	if got := SandboxNameFor(agent.WorkingmanAgent, "/orch/myproj/project.yaml", ""); got != "" {
		t.Errorf("SandboxNameFor = %q, want \"\"", got)
	}
}

func TestUsesACPWorkingman(t *testing.T) {
	if (&Runner{}).UsesACP(agent.WorkingmanAgent) {
		t.Error("without an AcpLauncher the workingman agent must not claim ACP")
	}
	if !(&Runner{AcpLauncher: &fakeLauncher{}}).UsesACP(agent.WorkingmanAgent) {
		t.Error("with an AcpLauncher the workingman agent runs under ACP")
	}
}

func TestStartWorkingmanAgent(t *testing.T) {
	base := t.TempDir()
	scratch := filepath.Join(base, "workingman-agent") // does not exist yet: Start creates it
	sessionsRoot := filepath.Join(base, "sessions")
	stateDir := filepath.Join(base, "state")
	orch := t.TempDir()
	auditDir := filepath.Join(t.TempDir(), "logs")

	acp := &fakeLauncher{}
	tabs := &fakeLauncher{}
	r := &Runner{
		Launcher:       tabs,
		AcpLauncher:    acp,
		Kit:            "/kits/acp-kit",
		SessionsRoot:   sessionsRoot,
		AcpWrapperPath: "/bin/acp-wrapper",
		// A configured idle timeout must still not apply to the always-on agent.
		PersistentIdleTimeout: 1,
	}
	denyAll := policy.Rule{Action: policy.ActionDeny, Kind: policy.KindFilesystem, Resource: "/orch/**"}
	_, err := r.Start(context.Background(), Plan{
		Kind:           agent.WorkingmanAgent,
		WorkingDir:     scratch,
		WritableMounts: []string{orch},
		ReadOnlyMounts: []string{stateDir, auditDir, sessionsRoot},
		Observe: Observe{
			Roots:        []string{orch},
			SnapshotFile: filepath.Join(stateDir, "snapshot.json"),
			AuditLog:     filepath.Join(auditDir, "audit.log"),
			SessionsRoot: sessionsRoot,
		},
		Policies: []policy.Rule{denyAll},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if tabs.last.Name != "" {
		t.Errorf("the tab launcher must not be used: %+v", tabs.last)
	}
	cmd := acp.last.Command
	if len(cmd) == 0 || cmd[0] != "/bin/acp-wrapper" {
		t.Fatalf("command = %v", cmd)
	}
	if got := argValue(cmd, "--session-id"); got != "workingman-agent" {
		t.Errorf("--session-id = %q", got)
	}
	if got := argValue(cmd, "--sandbox"); got != "workingman-agent" {
		t.Errorf("--sandbox = %q", got)
	}
	if got := argValue(cmd, "--kind"); got != "workingman" {
		t.Errorf("--kind = %q", got)
	}
	if !hasFlag(cmd, "--persistent") || hasFlag(cmd, "--exit-when-empty") {
		t.Errorf("must be persistent, not one-shot: %v", cmd)
	}
	for _, f := range []string{"--idle-timeout", "--unblock-grace", "--project-path", "--task-path", "--static-mcp"} {
		if hasFlag(cmd, f) {
			t.Errorf("workingman agent must not carry %s: %v", f, cmd)
		}
	}
	// Mounts: scratch writable and FIRST (the ACP client's cwd); the orch root writable; the rest :ro.
	want := []string{scratch, orch, stateDir + ":ro", auditDir + ":ro", sessionsRoot + ":ro"}
	if got := argValues(cmd, "--workspace"); !reflect.DeepEqual(got, want) {
		t.Errorf("--workspace = %v, want %v", got, want)
	}
	if got := argValues(cmd, "--policy"); !reflect.DeepEqual(got, []string{denyAll.Encode()}) {
		t.Errorf("--policy = %v", got)
	}

	// The scratch dir exists and holds the handoff files, rendered for this kind.
	instr, err := os.ReadFile(filepath.Join(scratch, ".orch", "instructions.md"))
	if err != nil {
		t.Fatalf("instructions.md: %v", err)
	}
	for _, want := range []string{"workingman agent", filepath.Join(stateDir, "snapshot.json"), filepath.Join(auditDir, "audit.log"), orch} {
		if !strings.Contains(string(instr), want) {
			t.Errorf("instructions.md missing %q", want)
		}
	}
	ctxYAML, err := os.ReadFile(filepath.Join(scratch, ".orch", "context.yaml"))
	if err != nil {
		t.Fatalf("context.yaml: %v", err)
	}
	for _, want := range []string{"kind: workingman", "snapshot_file: " + filepath.Join(stateDir, "snapshot.json"), "sessions_root: " + sessionsRoot} {
		if !strings.Contains(string(ctxYAML), want) {
			t.Errorf("context.yaml missing %q:\n%s", want, ctxYAML)
		}
	}

	// The session record has no project and no task, and is marked persistent.
	rec, err := (session.Store{Root: sessionsRoot}).Read("workingman-agent")
	if err != nil {
		t.Fatalf("session.json: %v", err)
	}
	if rec.Kind != "workingman" || rec.ProjectPath != "" || rec.TaskPath != "" || !rec.Persistent || rec.SandboxName != "workingman-agent" {
		t.Errorf("session record = %+v", rec)
	}
}

func TestStartWorkingmanAgentNeedsACP(t *testing.T) {
	r := &Runner{Launcher: &fakeLauncher{}} // no AcpLauncher
	_, err := r.Start(context.Background(), Plan{Kind: agent.WorkingmanAgent, WorkingDir: t.TempDir()})
	if err == nil || !strings.Contains(err.Error(), "ACP") {
		t.Fatalf("Start without ACP = %v, want an error naming ACP", err)
	}
}

func TestUsesACPSleepyHead(t *testing.T) {
	if (&Runner{}).UsesACP(agent.SleepyHeadAgent) {
		t.Error("without an AcpLauncher sleepy-head must not claim ACP")
	}
	if !(&Runner{AcpLauncher: &fakeLauncher{}}).UsesACP(agent.SleepyHeadAgent) {
		t.Error("with an AcpLauncher sleepy-head runs under ACP")
	}
	if !(&Runner{AcpLauncher: &fakeLauncher{}, WolfOnHost: true}).UsesACP(agent.SleepyHeadAgent) {
		t.Error("WolfOnHost must not move sleepy-head to the host")
	}
	if got := ACPSandboxNameFor(agent.SleepyHeadAgent, "", ""); got != "sleepy-head" {
		t.Errorf("ACPSandboxNameFor = %q, want sleepy-head", got)
	}
}

func TestStartSleepyHeadAgent(t *testing.T) {
	base := t.TempDir()
	scratch := filepath.Join(base, "sleepy-head") // does not exist yet: Start creates it
	sessionsRoot := filepath.Join(base, "sessions")
	streamA := filepath.Join(t.TempDir(), "stream-a")

	acp := &fakeLauncher{}
	tabs := &fakeLauncher{}
	r := &Runner{
		Launcher:       tabs,
		AcpLauncher:    acp,
		Kit:            "/kits/acp-kit",
		SessionsRoot:   sessionsRoot,
		AcpWrapperPath: "/bin/acp-wrapper",
	}
	_, err := r.Start(context.Background(), Plan{
		Kind:              agent.SleepyHeadAgent,
		WorkingDir:        scratch,
		WritableMounts:    []string{streamA},
		BehindProjects:    []prompts.BehindProject{{Name: "stream-a", ProjectPath: filepath.Join(streamA, "project.yaml"), MissedCount: 3}},
		ReplanInstruction: "touch the marker",
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if tabs.last.Name != "" {
		t.Errorf("the tab launcher must not be used: %+v", tabs.last)
	}
	cmd := acp.last.Command
	if got := argValue(cmd, "--session-id"); got != "sleepy-head" {
		t.Errorf("--session-id = %q", got)
	}
	if got := argValue(cmd, "--sandbox"); got != "sleepy-head" {
		t.Errorf("--sandbox = %q", got)
	}
	if got := argValue(cmd, "--kind"); got != "sleepy-head" {
		t.Errorf("--kind = %q", got)
	}
	if !hasFlag(cmd, "--persistent") || hasFlag(cmd, "--exit-when-empty") {
		t.Errorf("must be persistent, not one-shot: %v", cmd)
	}
	if !hasFlag(cmd, "--idle-timeout") || hasFlag(cmd, "--unblock-grace") {
		t.Errorf("want an idle timeout and no unblock grace: %v", cmd)
	}
	if got, want := argValues(cmd, "--workspace"), []string{scratch, streamA}; !reflect.DeepEqual(got, want) {
		t.Errorf("--workspace = %v, want %v", got, want)
	}
	instr, err := os.ReadFile(filepath.Join(scratch, ".orch", "instructions.md"))
	if err != nil {
		t.Fatalf("instructions.md: %v", err)
	}
	for _, want := range []string{"you are sandboxed", "stream-a", "touch the marker"} {
		if !strings.Contains(string(instr), want) {
			t.Errorf("instructions.md missing %q:\n%s", want, instr)
		}
	}
}

// The workingman agent's persistent sandbox must never fall back to the stock
// mcp-gateway: with a gateway URL it is launched with --require-okta-gateway.
// Its gateway is dynamic by default (the default servers plus mcp-find /
// mcp-add); with no default server set it still gets a dynamic gateway rather
// than none. Other kinds are unchanged.
func TestWorkingmanAgentRequiresOktaGateway(t *testing.T) {
	for _, tc := range []struct {
		name        string
		url         string
		servers     []string
		static      bool
		wmStatic    bool
		wantRequire bool
		wantDynamic bool
		wantServers []string
	}{
		{name: "default servers, dynamic", url: "http://localhost:3333", servers: []string{"github"}, wantRequire: true, wantDynamic: true, wantServers: []string{"github", "post-office"}},
		{name: "workingman dynamic off", url: "http://localhost:3333", servers: []string{"github"}, wmStatic: true, wantRequire: true, wantServers: []string{"github", "post-office"}},
		{name: "default servers and static", url: "http://localhost:3333", servers: []string{"github"}, static: true, wantRequire: true, wantServers: []string{"github", "post-office"}},
		{name: "no servers gets post-office, dynamic", url: "http://localhost:3333", wantRequire: true, wantDynamic: true, wantServers: []string{"post-office"}},
		{name: "no servers, workingman dynamic off: post-office only", url: "http://localhost:3333", wmStatic: true, wantRequire: true, wantServers: []string{"post-office"}},
		{name: "no servers and static: post-office only", url: "http://localhost:3333", static: true, wantRequire: true, wantServers: []string{"post-office"}},
		{name: "no url: no gateway", servers: []string{"github"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			acp := &fakeLauncher{}
			r := &Runner{
				AcpLauncher:       acp,
				Kit:               "/kits/acp",
				SessionsRoot:      filepath.Join(t.TempDir(), "sessions"),
				MCPGatewayURL:     tc.url,
				MCPGatewayServers: tc.servers,
				MCPGatewayStatic:  tc.static,

				WorkingmanAgentMCPStatic: tc.wmStatic,
			}
			if _, err := r.Start(context.Background(), Plan{
				Kind:       agent.WorkingmanAgent,
				WorkingDir: filepath.Join(t.TempDir(), "workingman-agent"),
			}); err != nil {
				t.Fatalf("Start: %v", err)
			}
			cmd := acp.last.Command
			if got := hasFlag(cmd, "--require-okta-gateway"); got != tc.wantRequire {
				t.Errorf("--require-okta-gateway = %v, want %v: %v", got, tc.wantRequire, cmd)
			}
			if got := hasFlag(cmd, "--mcp-dynamic"); got != tc.wantDynamic {
				t.Errorf("--mcp-dynamic = %v, want %v: %v", got, tc.wantDynamic, cmd)
			}
			if got := argValues(cmd, "--mcp-server"); !reflect.DeepEqual(got, tc.wantServers) {
				t.Errorf("--mcp-server = %v, want %v", got, tc.wantServers)
			}
			if got, want := hasFlag(cmd, "--mcp-gateway-url"), tc.wantRequire; got != want {
				t.Errorf("--mcp-gateway-url present = %v, want %v: %v", got, want, cmd)
			}
		})
	}
}
