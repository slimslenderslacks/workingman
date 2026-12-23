package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/policy"
	"github.com/slimslenderslacks/work/internal/session"
	"github.com/slimslenderslacks/work/internal/task"
	"github.com/slimslenderslacks/work/internal/workspace"
)

// argValue returns the token following the first occurrence of flag in args, or
// "" if the flag isn't present (or has no following token).
func argValue(args []string, flag string) string {
	for i, a := range args {
		if a == flag && i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}

// hasFlag reports whether flag appears anywhere in args. For boolean flags like
// --exit-when-empty that take no following token.
func hasFlag(args []string, flag string) bool {
	for _, a := range args {
		if a == flag {
			return true
		}
	}
	return false
}

// argValues returns every token following an occurrence of flag — used for
// repeatable flags like --workspace.
func argValues(args []string, flag string) []string {
	var out []string
	for i, a := range args {
		if a == flag && i+1 < len(args) {
			out = append(out, args[i+1])
		}
	}
	return out
}

// The prebuilt image alone is enough for an ACP launch: with no Kit the
// wrapper gets --template and no --kit.
func TestACPLaunchWithImageAndNoKit(t *testing.T) {
	workingDir := t.TempDir()
	projectPath := filepath.Join(workingDir, "project.yaml")
	if err := os.WriteFile(projectPath, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	acp := &fakeLauncher{}
	r := &Runner{
		Launcher:       &fakeLauncher{},
		AcpLauncher:    acp,
		Image:          "slimslenderslacks/claude-code-acp:0.90.0",
		SessionsRoot:   t.TempDir(),
		AcpWrapperPath: "/bin/acp-wrapper",
	}
	if _, err := r.Start(context.Background(), Plan{
		Kind:        agent.PlanningAgent,
		WorkingDir:  workingDir,
		ProjectPath: projectPath,
		Branch:      "feat-x",
	}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	cmd := acp.last.Command
	if hasFlag(cmd, "--kit") {
		t.Errorf("--kit passed with no Kit configured: %v", cmd)
	}
	if got := argValue(cmd, "--template"); got != r.Image {
		t.Errorf("--template = %q, want %q", got, r.Image)
	}
}

// With neither an image nor a kit there is no claude-acp-client to exec, so
// the launch fails before any wrapper starts.
func TestACPLaunchNeedsImageOrKit(t *testing.T) {
	r := &Runner{AcpLauncher: &fakeLauncher{}}
	if _, err := r.resolveHarness(""); err == nil || !strings.Contains(err.Error(), "requires Image") {
		t.Fatalf("resolveHarness with no image or kit: err = %v, want 'requires Image'", err)
	}
}

func TestACPLaunchPlanningAgent(t *testing.T) {
	workingDir := t.TempDir()
	projectPath := filepath.Join(workingDir, "project.yaml")
	if err := os.WriteFile(projectPath, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	sessionsRoot := t.TempDir()

	acp := &fakeLauncher{}
	tabs := &fakeLauncher{}
	r := &Runner{
		Launcher:       tabs,
		AcpLauncher:    acp,
		Kit:            "/kits/acp-kit",
		SessionsRoot:   sessionsRoot,
		AcpWrapperPath: "/bin/acp-wrapper",
		SbxPath:        "/bin/sbx",
	}

	if _, err := r.Start(context.Background(), Plan{
		Kind:        agent.PlanningAgent,
		WorkingDir:  workingDir,
		ProjectPath: projectPath,
		Branch:      "feat-x",
	}); err != nil {
		t.Fatalf("Start: %v", err)
	}

	// The tab launcher must not be used for a non-interactive ACP launch.
	if tabs.last.Name != "" {
		t.Errorf("tab launcher was used for an ACP agent: %+v", tabs.last)
	}

	cmd := acp.last.Command
	if len(cmd) == 0 || cmd[0] != "/bin/acp-wrapper" {
		t.Fatalf("command[0] = %v, want /bin/acp-wrapper (full: %v)", cmd, cmd)
	}
	wantID := "planning-feat-x"
	if got := argValue(cmd, "--session-id"); got != wantID {
		t.Errorf("--session-id = %q, want %q", got, wantID)
	}
	if got := argValue(cmd, "--kit"); got != "/kits/acp-kit" {
		t.Errorf("--kit = %q, want /kits/acp-kit", got)
	}
	if got := argValue(cmd, "--sandbox"); got != filepath.Base(workingDir) {
		t.Errorf("--sandbox = %q, want %q", got, filepath.Base(workingDir))
	}
	if got := argValue(cmd, "--sessions-root"); got != sessionsRoot {
		t.Errorf("--sessions-root = %q, want %q", got, sessionsRoot)
	}
	if got := argValue(cmd, "--sbx"); got != "/bin/sbx" {
		t.Errorf("--sbx = %q, want /bin/sbx", got)
	}
	if ws := argValues(cmd, "--workspace"); len(ws) != 1 || ws[0] != workingDir {
		t.Errorf("--workspace = %v, want [%q]", ws, workingDir)
	}
	if !hasFlag(cmd, "--exit-when-empty") {
		t.Errorf("expected --exit-when-empty in argv, got %v", cmd)
	}
	if acp.last.Name != wantID {
		t.Errorf("spec.Name = %q, want %q", acp.last.Name, wantID)
	}

	// The initial session.json must be on disk for a restarting TUI to find.
	store := session.Store{Root: sessionsRoot}
	rec, err := store.Read(wantID)
	if err != nil {
		t.Fatalf("read session.json: %v", err)
	}
	if rec.Status != session.StatusStarting {
		t.Errorf("status = %q, want %q", rec.Status, session.StatusStarting)
	}
	if rec.SandboxName != filepath.Base(workingDir) {
		t.Errorf("sandbox = %q, want %q", rec.SandboxName, filepath.Base(workingDir))
	}
	if rec.Kit != "/kits/acp-kit" {
		t.Errorf("kit = %q, want /kits/acp-kit", rec.Kit)
	}
	if rec.SocketPath != store.SocketPath(wantID) {
		t.Errorf("socket_path = %q, want %q", rec.SocketPath, store.SocketPath(wantID))
	}
	if rec.CreatedAt.IsZero() {
		t.Error("created_at is zero")
	}
}

func TestACPLaunchTaskAgentMountsOrchDir(t *testing.T) {
	wsRoot := t.TempDir()
	orchDir := t.TempDir()
	projectPath := filepath.Join(orchDir, "project.yaml")
	if err := os.WriteFile(projectPath, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	sessionsRoot := t.TempDir()

	acp := &fakeLauncher{}
	r := &Runner{
		Workspaces:   workspace.NewStub(wsRoot),
		Launcher:     &fakeLauncher{},
		AcpLauncher:  acp,
		Kit:          "kit-ref",
		SessionsRoot: sessionsRoot,
	}

	if _, err := r.Start(context.Background(), Plan{
		Kind:        agent.TaskAgent,
		Branch:      "feat-x",
		ProjectPath: projectPath,
		TaskPath:    filepath.Join(orchDir, "tasks", "first.yaml"),
		TaskName:    "first",
	}); err != nil {
		t.Fatalf("Start: %v", err)
	}

	cmd := acp.last.Command
	if cmd[0] != "acp-wrapper" {
		t.Errorf("default binary = %q, want acp-wrapper", cmd[0])
	}
	wantWorktree := filepath.Join(wsRoot, "feat-x")
	ws := argValues(cmd, "--workspace")
	if len(ws) != 2 || ws[0] != wantWorktree || ws[1] != orchDir {
		t.Errorf("--workspace = %v, want [%q %q]", ws, wantWorktree, orchDir)
	}
	if got := argValue(cmd, "--sandbox"); got != filepath.Base(orchDir)+"-first" {
		t.Errorf("--sandbox = %q, want %q", got, filepath.Base(orchDir)+"-first")
	}
	if got := argValue(cmd, "--session-id"); got != "task-first" {
		t.Errorf("--session-id = %q, want task-first", got)
	}
	// --sbx omitted when SbxPath is unset.
	if got := argValue(cmd, "--sbx"); got != "" {
		t.Errorf("--sbx = %q, want empty (unset)", got)
	}
}

func TestACPLaunchPlanningAgentMountsWorktree(t *testing.T) {
	wsRoot := t.TempDir()
	orchDir := t.TempDir()
	projectPath := filepath.Join(orchDir, "project.yaml")
	if err := os.WriteFile(projectPath, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	sessionsRoot := t.TempDir()

	acp := &fakeLauncher{}
	r := &Runner{
		Workspaces:   workspace.NewStub(wsRoot),
		Launcher:     &fakeLauncher{},
		AcpLauncher:  acp,
		Kit:          "kit-ref",
		SessionsRoot: sessionsRoot,
	}

	if _, err := r.Start(context.Background(), Plan{
		Kind:        agent.PlanningAgent,
		WorkingDir:  orchDir,
		ProjectPath: projectPath,
		Branch:      "feat-x",
		Repos:       []workspace.Repo{{Identity: "github.com/example/repo"}},
	}); err != nil {
		t.Fatalf("Start: %v", err)
	}

	wantWorktree := filepath.Join(wsRoot, "feat-x")
	cmd := acp.last.Command
	ws := argValues(cmd, "--workspace")
	if len(ws) != 2 || ws[0] != orchDir || ws[1] != wantWorktree {
		t.Errorf("--workspace = %v, want [%q %q]", ws, orchDir, wantWorktree)
	}
}

func TestACPLaunchPlanningAgentNoRepoSingleMount(t *testing.T) {
	// Planning with a Workspaces manager but no Repos must NOT call Create
	// (no Repos means no source to mount); the planner falls back to the
	// single-mount layout.
	wsRoot := t.TempDir()
	orchDir := t.TempDir()
	projectPath := filepath.Join(orchDir, "project.yaml")
	if err := os.WriteFile(projectPath, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	acp := &fakeLauncher{}
	r := &Runner{
		Workspaces:   workspace.NewStub(wsRoot),
		Launcher:     &fakeLauncher{},
		AcpLauncher:  acp,
		Kit:          "kit-ref",
		SessionsRoot: t.TempDir(),
	}

	if _, err := r.Start(context.Background(), Plan{
		Kind:        agent.PlanningAgent,
		WorkingDir:  orchDir,
		ProjectPath: projectPath,
		Branch:      "feat-x",
		// no Repos
	}); err != nil {
		t.Fatalf("Start: %v", err)
	}

	ws := argValues(acp.last.Command, "--workspace")
	if len(ws) != 1 || ws[0] != orchDir {
		t.Errorf("--workspace = %v, want [%q]", ws, orchDir)
	}
}

// A task's static_mcps no longer become `--static-mcp` flags: with a gateway
// URL configured they name the servers of the sandbox's per-sandbox MCP
// gateway, forwarded to the wrapper as --mcp-server alongside
// --mcp-gateway-url.
func TestACPLaunchTaskAgentForwardsStaticMCPs(t *testing.T) {
	wsRoot := t.TempDir()
	orchDir := t.TempDir()
	projectPath := filepath.Join(orchDir, "project.yaml")
	if err := os.WriteFile(projectPath, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	acp := &fakeLauncher{}
	r := &Runner{
		Workspaces:        workspace.NewStub(wsRoot),
		Launcher:          &fakeLauncher{},
		AcpLauncher:       acp,
		Kit:               "kit-ref",
		SessionsRoot:      t.TempDir(),
		MCPGatewayURL:     "http://localhost:3333",
		MCPGatewayServers: []string{"default-server"},
		MCPGatewayState:   "/state/gateways",
	}

	if _, err := r.Start(context.Background(), Plan{
		Kind:        agent.TaskAgent,
		Branch:      "feat-x",
		ProjectPath: projectPath,
		TaskPath:    filepath.Join(orchDir, "tasks", "first.yaml"),
		TaskName:    "first",
		StaticMCPs:  []string{"github", "web-search"},
	}); err != nil {
		t.Fatalf("Start: %v", err)
	}

	cmd := acp.last.Command
	if got := argValues(cmd, "--static-mcp"); len(got) != 0 {
		t.Errorf("--static-mcp = %v, want none (MCP traffic goes through the gateway)", got)
	}
	if got := argValues(cmd, "--mcp-server"); !reflect.DeepEqual(got, []string{"github", "web-search", "post-office"}) {
		t.Errorf("--mcp-server = %v, want [github web-search post-office] (static_mcps + post-office)", got)
	}
	if got := argValues(cmd, "--mcp-gateway-url"); !reflect.DeepEqual(got, []string{"http://localhost:3333"}) {
		t.Errorf("--mcp-gateway-url = %v", got)
	}
	if got := argValues(cmd, "--mcp-gateway-state"); !reflect.DeepEqual(got, []string{"/state/gateways"}) {
		t.Errorf("--mcp-gateway-state = %v", got)
	}
	if !hasFlag(cmd, "--mcp-dynamic") {
		t.Errorf("a task agent's gateway must be dynamic by default: %v", cmd)
	}
}

// The wolf, task and workingman agents get dynamic gateways (mcp-find/mcp-add)
// by default; every other kind, and every kind under MCPGatewayStatic, does
// not. WorkingmanAgentMCPStatic turns off only the workingman agent's.
func TestMCPGatewayDynamic(t *testing.T) {
	r := &Runner{}
	for kind, want := range map[agent.Kind]bool{
		agent.WolfAgent:       true,
		agent.TaskAgent:       true,
		agent.WorkingmanAgent: true,
		agent.PlanningAgent:   false,
		agent.CommitAgent:     false,
		agent.ReviewAgent:     false,
		agent.ProjectAgent:    false,
	} {
		if got := r.MCPGatewayDynamic(kind); got != want {
			t.Errorf("MCPGatewayDynamic(%s) = %v, want %v", kind, got, want)
		}
	}
	r.WorkingmanAgentMCPStatic = true
	if r.MCPGatewayDynamic(agent.WorkingmanAgent) {
		t.Error("MCPGatewayDynamic(workingman) with WorkingmanAgentMCPStatic = true, want false")
	}
	if !r.MCPGatewayDynamic(agent.TaskAgent) || !r.MCPGatewayDynamic(agent.WolfAgent) {
		t.Error("WorkingmanAgentMCPStatic must not change the wolf and task agents")
	}
	r.WorkingmanAgentMCPStatic = false
	r.MCPGatewayStatic = true
	for _, kind := range []agent.Kind{agent.WolfAgent, agent.TaskAgent, agent.WorkingmanAgent} {
		if r.MCPGatewayDynamic(kind) {
			t.Errorf("MCPGatewayDynamic(%s) with MCPGatewayStatic = true, want false", kind)
		}
	}
}

// A task with no static_mcps gets the configured default server set; with no
// gateway URL configured no gateway flags are sent at all (and still no
// --static-mcp).
func TestACPLaunchMCPGatewayDefaultsAndDisabled(t *testing.T) {
	for _, tc := range []struct {
		name        string
		url         string
		defaults    []string
		wantServers []string
	}{
		{name: "defaults", url: "http://localhost:3333", defaults: []string{"gmail", "linear"}, wantServers: []string{"gmail", "linear", "post-office"}},
		{name: "no-servers", url: "http://localhost:3333", wantServers: []string{"post-office"}},
		{name: "disabled", defaults: []string{"gmail"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wsRoot := t.TempDir()
			orchDir := t.TempDir()
			projectPath := filepath.Join(orchDir, "project.yaml")
			if err := os.WriteFile(projectPath, nil, 0o644); err != nil {
				t.Fatal(err)
			}
			acp := &fakeLauncher{}
			r := &Runner{
				Workspaces:        workspace.NewStub(wsRoot),
				Launcher:          &fakeLauncher{},
				AcpLauncher:       acp,
				Kit:               "kit-ref",
				SessionsRoot:      t.TempDir(),
				MCPGatewayURL:     tc.url,
				MCPGatewayServers: tc.defaults,
			}
			if _, err := r.Start(context.Background(), Plan{
				Kind:        agent.TaskAgent,
				Branch:      "feat-x",
				ProjectPath: projectPath,
				TaskPath:    filepath.Join(orchDir, "tasks", "first.yaml"),
				TaskName:    "first",
			}); err != nil {
				t.Fatalf("Start: %v", err)
			}
			cmd := acp.last.Command
			if got := argValues(cmd, "--mcp-server"); !reflect.DeepEqual(got, tc.wantServers) {
				t.Errorf("--mcp-server = %v, want %v", got, tc.wantServers)
			}
			if wantURL := len(tc.wantServers) > 0; hasFlag(cmd, "--mcp-gateway-url") != wantURL {
				t.Errorf("--mcp-gateway-url present = %v, want %v: %v", !wantURL, wantURL, cmd)
			}
			if hasFlag(cmd, "--static-mcp") {
				t.Errorf("--static-mcp must never be sent: %v", cmd)
			}
		})
	}
}

// Runner.Image reaches acp-wrapper as --template for EVERY ACP kind: task and
// commit share one Kit and one sandbox shape, so a prebuilt image that removes
// the kit's per-create npm install must not be kind-conditional. Unset, the
// flag is absent entirely so hosts without a prebuilt image keep sbx's stock
// template.
func TestACPLaunchForwardsTemplateImageForEveryKind(t *testing.T) {
	const image = "slimslenderslacks/claude-code-acp:0.90.0"
	for _, kind := range []agent.Kind{agent.TaskAgent, agent.CommitAgent} {
		t.Run(kind.String(), func(t *testing.T) {
			orchDir := t.TempDir()
			projectPath := filepath.Join(orchDir, "project.yaml")
			if err := os.WriteFile(projectPath, nil, 0o644); err != nil {
				t.Fatal(err)
			}
			plan := Plan{
				Kind:        kind,
				Branch:      "feat-x",
				ProjectPath: projectPath,
				TaskPath:    filepath.Join(orchDir, "tasks", "first.yaml"),
				TaskName:    "first",
			}

			acp := &fakeLauncher{}
			r := &Runner{
				Workspaces:   workspace.NewStub(t.TempDir()),
				Launcher:     &fakeLauncher{},
				AcpLauncher:  acp,
				Kit:          "kit-ref",
				Image:        image,
				SessionsRoot: t.TempDir(),
			}
			if _, err := r.Start(context.Background(), plan); err != nil {
				t.Fatalf("Start: %v", err)
			}
			if got := argValue(acp.last.Command, "--template"); got != image {
				t.Errorf("--template = %q, want %q", got, image)
			}
			// The kit is still layered on: the image removes the install cost,
			// it does not replace the mixin.
			if got := argValue(acp.last.Command, "--kit"); got != "kit-ref" {
				t.Errorf("--kit = %q, want kit-ref", got)
			}

			bare := &fakeLauncher{}
			rNoImage := &Runner{
				Workspaces:   workspace.NewStub(t.TempDir()),
				Launcher:     &fakeLauncher{},
				AcpLauncher:  bare,
				Kit:          "kit-ref",
				SessionsRoot: t.TempDir(),
			}
			if _, err := rNoImage.Start(context.Background(), plan); err != nil {
				t.Fatalf("Start (no image): %v", err)
			}
			if hasFlag(bare.last.Command, "--template") {
				t.Errorf("--template present with no Runner.Image: %v", bare.last.Command)
			}
		})
	}
}

func TestACPLaunchTaskAgentForwardsPolicies(t *testing.T) {
	wsRoot := t.TempDir()
	orchDir := t.TempDir()
	projectPath := filepath.Join(orchDir, "project.yaml")
	if err := os.WriteFile(projectPath, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	acp := &fakeLauncher{}
	r := &Runner{
		Workspaces:   workspace.NewStub(wsRoot),
		Launcher:     &fakeLauncher{},
		AcpLauncher:  acp,
		Kit:          "kit-ref",
		SessionsRoot: t.TempDir(),
	}

	if _, err := r.Start(context.Background(), Plan{
		Kind:        agent.TaskAgent,
		Branch:      "feat-x",
		ProjectPath: projectPath,
		TaskPath:    filepath.Join(orchDir, "tasks", "first.yaml"),
		TaskName:    "first",
		Policies: []policy.Rule{
			{Action: policy.ActionDeny, Kind: policy.KindNetwork, Resource: "**"},
			{Action: policy.ActionAllow, Kind: policy.KindNetwork, Resource: "api.github.com"},
		},
	}); err != nil {
		t.Fatalf("Start: %v", err)
	}

	got := argValues(acp.last.Command, "--policy")
	want := []string{"deny:network:**", "allow:network:api.github.com"}
	if len(got) != len(want) {
		t.Fatalf("--policy = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("--policy[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestACPLaunchTaskAgentForwardsSandboxCleanupFlags(t *testing.T) {
	wsRoot := t.TempDir()
	orchDir := t.TempDir()
	projectPath := filepath.Join(orchDir, "project.yaml")
	if err := os.WriteFile(projectPath, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	taskPath := filepath.Join(orchDir, "tasks", "first.yaml")

	// A task without save_sandbox: --task-path is forwarded (so the wrapper can
	// re-read the final status) but --save-sandbox is absent.
	acp := &fakeLauncher{}
	r := &Runner{
		Workspaces:   workspace.NewStub(wsRoot),
		Launcher:     &fakeLauncher{},
		AcpLauncher:  acp,
		Kit:          "kit-ref",
		SessionsRoot: t.TempDir(),
	}
	if _, err := r.Start(context.Background(), Plan{
		Kind:        agent.TaskAgent,
		Branch:      "feat-x",
		ProjectPath: projectPath,
		TaskPath:    taskPath,
		TaskName:    "first",
	}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if got := argValue(acp.last.Command, "--task-path"); got != taskPath {
		t.Errorf("--task-path = %q, want %q", got, taskPath)
	}
	if hasFlag(acp.last.Command, "--save-sandbox") {
		t.Errorf("--save-sandbox present without SaveSandbox set: %v", acp.last.Command)
	}

	// A task with SaveSandbox=true forwards --save-sandbox.
	acp2 := &fakeLauncher{}
	r.AcpLauncher = acp2
	if _, err := r.Start(context.Background(), Plan{
		Kind:        agent.TaskAgent,
		Branch:      "feat-x",
		ProjectPath: projectPath,
		TaskPath:    taskPath,
		TaskName:    "first",
		SaveSandbox: true,
	}); err != nil {
		t.Fatalf("Start (save): %v", err)
	}
	if !hasFlag(acp2.last.Command, "--save-sandbox") {
		t.Errorf("--save-sandbox missing with SaveSandbox set: %v", acp2.last.Command)
	}
}

// TestACPLaunchForwardsModel: a task's non-default model reaches the wrapper as
// --model; "default" and empty leave the flag off so claude picks its own.
func TestACPLaunchForwardsModel(t *testing.T) {
	for _, tc := range []struct{ model, want string }{
		{"", ""},
		{"default", ""},
		{"haiku", "haiku"},
		{"claude-opus-5-5[1m]", "claude-opus-5-5[1m]"},
	} {
		t.Run(tc.model, func(t *testing.T) {
			orchDir := t.TempDir()
			projectPath := filepath.Join(orchDir, "project.yaml")
			if err := os.WriteFile(projectPath, nil, 0o644); err != nil {
				t.Fatal(err)
			}
			taskPath := filepath.Join(orchDir, "tasks", "first.yaml")
			acp := &fakeLauncher{}
			r := &Runner{
				Workspaces:   workspace.NewStub(t.TempDir()),
				Launcher:     &fakeLauncher{},
				AcpLauncher:  acp,
				Kit:          "kit-ref",
				SessionsRoot: t.TempDir(),
			}
			if _, err := r.Start(context.Background(), Plan{
				Kind:        agent.TaskAgent,
				Branch:      "feat-x",
				ProjectPath: projectPath,
				TaskPath:    taskPath,
				TaskName:    "first",
				Model:       tc.model,
			}); err != nil {
				t.Fatalf("Start: %v", err)
			}
			if got := argValue(acp.last.Command, "--model"); got != tc.want {
				t.Errorf("--model = %q, want %q (command %v)", got, tc.want, acp.last.Command)
			}
			if tc.want == "" && hasFlag(acp.last.Command, "--model") {
				t.Errorf("--model present for model %q: %v", tc.model, acp.last.Command)
			}
		})
	}
}

// TestACPLaunchArchiveAgent: the archive agent is autonomous, so an ACP-wired
// runner launches it through acp-wrapper — one-shot (--exit-when-empty, not
// --persistent), in its own "<work-stream>-archive" sandbox, with both the wsp
// worktree (where its git work happens) and the orch dir (where it writes
// `archive: true`) mounted. The tab launcher must not be touched.
func TestACPLaunchArchiveAgent(t *testing.T) {
	wsRoot := t.TempDir()
	orchDir := t.TempDir()
	projectPath := filepath.Join(orchDir, "project.yaml")
	if err := os.WriteFile(projectPath, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	sessionsRoot := t.TempDir()

	acp := &fakeLauncher{}
	tabs := &fakeLauncher{}
	r := &Runner{
		Workspaces:   workspace.NewStub(wsRoot),
		Launcher:     tabs,
		AcpLauncher:  acp,
		Kit:          "kit-ref",
		SessionsRoot: sessionsRoot,
	}

	netRule := policy.Rule{Action: policy.ActionAllow, Kind: policy.KindNetwork, Resource: "example.com"}
	if _, err := r.Start(context.Background(), Plan{
		Kind:        agent.ArchiveAgent,
		Branch:      "feat-x",
		ProjectPath: projectPath,
		TasksDir:    filepath.Join(orchDir, "tasks"),
		Policies:    []policy.Rule{netRule},
	}); err != nil {
		t.Fatalf("Start: %v", err)
	}

	if tabs.last.Name != "" {
		t.Errorf("tab launcher was used for the archive agent: %+v", tabs.last)
	}
	cmd := acp.last.Command
	if len(cmd) == 0 || cmd[0] != "acp-wrapper" {
		t.Fatalf("command = %v, want an acp-wrapper invocation", cmd)
	}
	wantWorktree := filepath.Join(wsRoot, "feat-x")
	if ws := argValues(cmd, "--workspace"); len(ws) != 2 || ws[0] != wantWorktree || ws[1] != orchDir {
		t.Errorf("--workspace = %v, want [%q %q]", ws, wantWorktree, orchDir)
	}
	wantSandbox := filepath.Base(orchDir) + "-archive"
	if got := argValue(cmd, "--sandbox"); got != wantSandbox {
		t.Errorf("--sandbox = %q, want %q", got, wantSandbox)
	}
	if got := argValue(cmd, "--session-id"); got != "archive-feat-x" {
		t.Errorf("--session-id = %q, want archive-feat-x", got)
	}
	if got := argValue(cmd, "--kind"); got != "archive" {
		t.Errorf("--kind = %q, want archive", got)
	}
	// One-shot: the turn ending is the agent's exit signal, exactly like the
	// commit agent. A --persistent archive agent would hold the cleanup
	// reservation open with nobody to talk to.
	if !hasFlag(cmd, "--exit-when-empty") {
		t.Errorf("expected --exit-when-empty in argv, got %v", cmd)
	}
	if hasFlag(cmd, "--persistent") {
		t.Errorf("archive agent must not be persistent, got %v", cmd)
	}
	// Policies on the plan reach the sandbox.
	if got := argValues(cmd, "--policy"); len(got) != 1 || got[0] != netRule.Encode() {
		t.Errorf("--policy = %v, want [%q]", got, netRule.Encode())
	}

	store := session.Store{Root: sessionsRoot}
	rec, err := store.Read("archive-feat-x")
	if err != nil {
		t.Fatalf("read session.json: %v", err)
	}
	if rec.Kind != "archive" || rec.ProjectPath != projectPath {
		t.Errorf("session record kind/project = %q/%q, want archive/%q", rec.Kind, rec.ProjectPath, projectPath)
	}
	if rec.Persistent {
		t.Error("session record marked persistent")
	}
}

// TestWolfOnHostUsesTerminalTab: the --wolf-host escape hatch keeps the wolf on
// the host terminal-tab path, unsandboxed, even when an AcpLauncher is
// configured, in a tab titled after the project.
func TestWolfOnHostUsesTerminalTab(t *testing.T) {
	workingDir := filepath.Join(t.TempDir(), "myproj")
	if err := os.MkdirAll(workingDir, 0o755); err != nil {
		t.Fatal(err)
	}
	projectPath := filepath.Join(workingDir, "project.yaml")
	if err := os.WriteFile(projectPath, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	tabs := &fakeLauncher{}
	r := &Runner{
		Launcher:     tabs,
		AcpLauncher:  &failLauncher{t: t},
		WolfOnHost:   true,
		Kit:          "kit",
		SessionsRoot: t.TempDir(),
		Command:      func(_ agent.Kind, _ string) []string { return []string{"claude", "hi"} },
	}
	if _, err := r.Start(context.Background(), Plan{
		Kind:        agent.WolfAgent,
		WorkingDir:  workingDir,
		ProjectPath: projectPath,
		Branch:      "feat/x",
		Persistent:  true, // meaningless on the terminal-tab path; must be ignored
	}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if tabs.last.Command[0] != "claude" {
		t.Errorf("host wolf should use the tab launcher with the built command, got %v", tabs.last.Command)
	}
	if tabs.last.Title != "myproj" {
		t.Errorf("tab title = %q, want the project name myproj", tabs.last.Title)
	}
	if tabs.last.Name != "wolf-feat/x" {
		t.Errorf("session name = %q, want wolf-feat/x", tabs.last.Name)
	}
	instructions, err := os.ReadFile(filepath.Join(workingDir, ".orch", "instructions.md"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(instructions), "you are sandboxed") {
		t.Errorf("host wolf must not be told it is sandboxed:\n%s", instructions)
	}
}

func TestUsesACPWolf(t *testing.T) {
	cases := []struct {
		name string
		r    Runner
		kind agent.Kind
		want bool
	}{
		{"wolf under ACP", Runner{AcpLauncher: &fakeLauncher{}}, agent.WolfAgent, true},
		{"wolf on host", Runner{AcpLauncher: &fakeLauncher{}, WolfOnHost: true}, agent.WolfAgent, false},
		{"wolf without ACP", Runner{}, agent.WolfAgent, false},
		{"archive under ACP", Runner{AcpLauncher: &fakeLauncher{}}, agent.ArchiveAgent, true},
		{"archive without ACP", Runner{}, agent.ArchiveAgent, false},
		{"planning under ACP unaffected by WolfOnHost", Runner{AcpLauncher: &fakeLauncher{}, WolfOnHost: true}, agent.PlanningAgent, true},
		{"sleepy-head under ACP", Runner{AcpLauncher: &fakeLauncher{}}, agent.SleepyHeadAgent, true},
		{"sleepy-head without ACP", Runner{}, agent.SleepyHeadAgent, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.r.UsesACP(tc.kind); got != tc.want {
				t.Errorf("UsesACP(%s) = %v, want %v", tc.kind, got, tc.want)
			}
		})
	}
}

func TestACPSandboxNameFor(t *testing.T) {
	projectPath := "/orch/my_proj/project.yaml"
	if got := ACPSandboxNameFor(agent.WolfAgent, projectPath, ""); got != "my-proj-wolf" {
		t.Errorf("wolf sandbox = %q, want my-proj-wolf", got)
	}
	if got := ACPSandboxNameFor(agent.WolfAgent, "", ""); got != "" {
		t.Errorf("wolf sandbox without a project = %q, want empty", got)
	}
	// Every other kind is exactly SandboxNameFor.
	if got, want := ACPSandboxNameFor(agent.TaskAgent, projectPath, "t1"), SandboxNameFor(agent.TaskAgent, projectPath, "t1"); got != want {
		t.Errorf("task sandbox = %q, want %q", got, want)
	}
	// The host wolf contract is unchanged: no sandbox.
	if got := SandboxNameFor(agent.WolfAgent, projectPath, ""); got != "" {
		t.Errorf("SandboxNameFor(wolf) = %q, want empty (host path)", got)
	}
}

// TestACPLaunchWolfPersistent: the wolf launches through acp-wrapper as a
// persistent session — --persistent instead of --exit-when-empty, with its own
// sandbox, the worktree as a second mount, the unblock/idle end conditions, and
// a session.json marked Persistent so watchers keep the tab open and typeable.
func TestACPLaunchWolfPersistent(t *testing.T) {
	wsRoot := t.TempDir()
	orchDir := t.TempDir()
	projectPath := filepath.Join(orchDir, "project.yaml")
	if err := os.WriteFile(projectPath, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	sessionsRoot := t.TempDir()

	acp := &fakeLauncher{}
	tabs := &fakeLauncher{}
	r := &Runner{
		Workspaces:   workspace.NewStub(wsRoot),
		Launcher:     tabs,
		AcpLauncher:  acp,
		Kit:          "kit-ref",
		SessionsRoot: sessionsRoot,
	}
	if _, err := r.Start(context.Background(), Plan{
		Kind:          agent.WolfAgent,
		WorkingDir:    orchDir,
		ProjectPath:   projectPath,
		Branch:        "feat-x",
		Repos:         []workspace.Repo{{Identity: "github.com/acme/widgets", Shortname: "widgets"}},
		BlockedReason: "boom",
		Persistent:    true,
	}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if tabs.last.Name != "" {
		t.Errorf("tab launcher was used for the ACP wolf: %+v", tabs.last)
	}

	cmd := acp.last.Command
	if !hasFlag(cmd, "--persistent") {
		t.Errorf("expected --persistent in argv, got %v", cmd)
	}
	if hasFlag(cmd, "--exit-when-empty") {
		t.Errorf("a persistent session must not be one-shot: %v", cmd)
	}
	if got := argValue(cmd, "--unblock-grace"); got != DefaultUnblockGrace.String() {
		t.Errorf("--unblock-grace = %q, want %q", got, DefaultUnblockGrace)
	}
	if got := argValue(cmd, "--idle-timeout"); got != DefaultPersistentIdleTimeout.String() {
		t.Errorf("--idle-timeout = %q, want %q", got, DefaultPersistentIdleTimeout)
	}
	if got := argValue(cmd, "--kind"); got != "wolf" {
		t.Errorf("--kind = %q, want wolf", got)
	}
	if got := argValue(cmd, "--project-path"); got != projectPath {
		t.Errorf("--project-path = %q, want %q", got, projectPath)
	}
	if got, want := argValue(cmd, "--sandbox"), filepath.Base(orchDir)+"-wolf"; got != want {
		t.Errorf("--sandbox = %q, want %q", got, want)
	}
	// Control dir first (the agent's cwd), source worktree second; no extra orch
	// mount since the control dir already is the orch dir.
	wantWorktree := filepath.Join(wsRoot, "feat-x")
	if ws := argValues(cmd, "--workspace"); len(ws) != 2 || ws[0] != orchDir || ws[1] != wantWorktree {
		t.Errorf("--workspace = %v, want [%q %q]", ws, orchDir, wantWorktree)
	}

	store := session.Store{Root: sessionsRoot}
	rec, err := store.Read(acp.last.Name)
	if err != nil {
		t.Fatalf("read session.json: %v", err)
	}
	if !rec.Persistent || rec.Kind != "wolf" {
		t.Errorf("session.json = %+v, want persistent wolf", rec)
	}

	instructions, err := os.ReadFile(filepath.Join(orchDir, ".orch", "instructions.md"))
	if err != nil {
		t.Fatal(err)
	}
	out := string(instructions)
	if !strings.Contains(out, "you are sandboxed") || !strings.Contains(out, wantWorktree) {
		t.Errorf("sandboxed wolf instructions should say so and name the worktree:\n%s", out)
	}
	if strings.Contains(out, "macOS") || strings.Contains(out, "switch to this terminal tab") {
		t.Errorf("sandboxed wolf should not get the host notify-and-attach guidance:\n%s", out)
	}
	ctxYAML, err := os.ReadFile(filepath.Join(orchDir, ".orch", "context.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(ctxYAML), "sandboxed: true") {
		t.Errorf("context.yaml should record that the wolf is sandboxed:\n%s", ctxYAML)
	}
}

// TestACPLaunchWolfKnobs: zero uses the defaults, negative disables the
// corresponding end condition, positive is passed through.
func TestACPLaunchWolfKnobs(t *testing.T) {
	orchDir := t.TempDir()
	projectPath := filepath.Join(orchDir, "project.yaml")
	if err := os.WriteFile(projectPath, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	acp := &fakeLauncher{}
	r := &Runner{
		Launcher:               &fakeLauncher{},
		AcpLauncher:            acp,
		Kit:                    "kit-ref",
		SessionsRoot:           t.TempDir(),
		PersistentUnblockGrace: -1,
		PersistentIdleTimeout:  90 * time.Minute,
	}
	if _, err := r.Start(context.Background(), Plan{
		Kind:        agent.WolfAgent,
		WorkingDir:  orchDir,
		ProjectPath: projectPath,
		Persistent:  true,
	}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	cmd := acp.last.Command
	if hasFlag(cmd, "--unblock-grace") {
		t.Errorf("negative grace should disable the flag: %v", cmd)
	}
	if got := argValue(cmd, "--idle-timeout"); got != (90 * time.Minute).String() {
		t.Errorf("--idle-timeout = %q, want %q", got, 90*time.Minute)
	}
}

// brokenWorkspaces is a workspace.Manager whose Create always fails.
type brokenWorkspaces struct{ workspace.Manager }

func (brokenWorkspaces) Create(context.Context, string, []workspace.Repo) (string, error) {
	return "", errors.New("wsp is broken")
}

// TestACPLaunchWolfSurvivesWorktreeFailure: the wolf exists to diagnose broken
// projects, so a worktree it can't provision must degrade to "no source mount",
// not fail the launch.
func TestACPLaunchWolfSurvivesWorktreeFailure(t *testing.T) {
	orchDir := t.TempDir()
	projectPath := filepath.Join(orchDir, "project.yaml")
	if err := os.WriteFile(projectPath, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	acp := &fakeLauncher{}
	r := &Runner{
		Workspaces:   brokenWorkspaces{},
		Launcher:     &fakeLauncher{},
		AcpLauncher:  acp,
		Kit:          "kit-ref",
		SessionsRoot: t.TempDir(),
	}
	if _, err := r.Start(context.Background(), Plan{
		Kind:        agent.WolfAgent,
		WorkingDir:  orchDir,
		ProjectPath: projectPath,
		Branch:      "feat-x",
		Repos:       []workspace.Repo{{Identity: "github.com/acme/widgets", Shortname: "widgets"}},
		Persistent:  true,
	}); err != nil {
		t.Fatalf("Start should tolerate a worktree failure for the wolf: %v", err)
	}
	if ws := argValues(acp.last.Command, "--workspace"); len(ws) != 1 || ws[0] != orchDir {
		t.Errorf("--workspace = %v, want just the control dir", ws)
	}
}

// A one-shot agent is unchanged by the new knobs: exit-when-empty, no
// persistent-only flags.
func TestACPLaunchTaskStaysOneShot(t *testing.T) {
	orchDir := t.TempDir()
	projectPath := filepath.Join(orchDir, "project.yaml")
	if err := os.WriteFile(projectPath, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	acp := &fakeLauncher{}
	r := &Runner{
		Workspaces:   workspace.NewStub(t.TempDir()),
		Launcher:     &fakeLauncher{},
		AcpLauncher:  acp,
		Kit:          "kit-ref",
		SessionsRoot: t.TempDir(),
	}
	if _, err := r.Start(context.Background(), Plan{
		Kind:        agent.TaskAgent,
		Branch:      "feat-x",
		ProjectPath: projectPath,
		TaskName:    "first",
	}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	cmd := acp.last.Command
	if !hasFlag(cmd, "--exit-when-empty") || hasFlag(cmd, "--persistent") || hasFlag(cmd, "--unblock-grace") || hasFlag(cmd, "--idle-timeout") {
		t.Errorf("task agent should stay one-shot: %v", cmd)
	}
}

func TestACPRequiresKit(t *testing.T) {
	workingDir := t.TempDir()
	projectPath := filepath.Join(workingDir, "project.yaml")
	if err := os.WriteFile(projectPath, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	r := &Runner{
		Launcher:     &fakeLauncher{},
		AcpLauncher:  &fakeLauncher{},
		SessionsRoot: t.TempDir(),
		// Kit deliberately empty.
	}
	_, err := r.Start(context.Background(), Plan{
		Kind:        agent.PlanningAgent,
		WorkingDir:  workingDir,
		ProjectPath: projectPath,
		Branch:      "feat-x",
	})
	if err == nil || !strings.Contains(err.Error(), "Kit") {
		t.Errorf("expected a Kit-required error, got %v", err)
	}
}

// failLauncher fails the test if its Launch is ever called. Used to prove the
// ACP path is not taken for interactive agents.
type failLauncher struct{ t *testing.T }

func (f *failLauncher) Launch(context.Context, agent.Spec) (agent.Session, error) {
	f.t.Fatal("AcpLauncher must not be used for interactive agents")
	return nil, nil
}

// TestStartFailureReadsWrapperError: a session the wrapper marked failed
// before the agent ran reports the recorded error; a running one reports none.
func TestStartFailureReadsWrapperError(t *testing.T) {
	root := t.TempDir()
	r := &Runner{AcpLauncher: &fakeLauncher{}, Kit: "kit-ref", SessionsRoot: root}
	p := Plan{Kind: agent.CommitAgent, TaskName: "first"}
	store := session.Store{Root: root}
	id := acpSessionID(p)
	if got := r.StartFailure(p); got != "" {
		t.Errorf("no record: StartFailure = %q, want empty", got)
	}
	if err := store.Write(session.Session{ID: id, Status: session.StatusRunning, Error: "ignored"}); err != nil {
		t.Fatal(err)
	}
	if got := r.StartFailure(p); got != "" {
		t.Errorf("running: StartFailure = %q, want empty", got)
	}
	if err := store.Write(session.Session{ID: id, Status: session.StatusFailed, Error: "git TLS preflight FAILED"}); err != nil {
		t.Fatal(err)
	}
	if got := r.StartFailure(p); got != "git TLS preflight FAILED" {
		t.Errorf("failed: StartFailure = %q, want the recorded error", got)
	}
}

// A task's harness selects the kit/template its sandbox is built from. Empty
// (and the explicit default name) resolve to the Runner's Kit/Image and are
// recorded in session.json; any other name fails the launch instead of
// silently running the default harness.
func TestACPLaunchResolvesHarness(t *testing.T) {
	const image = "slimslenderslacks/claude-code-acp:0.90.0"
	for _, tc := range []struct {
		harness string
		wantErr bool
	}{
		{harness: ""},
		{harness: task.HarnessDefault},
		{harness: task.HarnessCodex},
		{harness: "nope", wantErr: true},
	} {
		t.Run("harness="+tc.harness, func(t *testing.T) {
			orchDir := t.TempDir()
			projectPath := filepath.Join(orchDir, "project.yaml")
			if err := os.WriteFile(projectPath, nil, 0o644); err != nil {
				t.Fatal(err)
			}
			sessionsRoot := t.TempDir()
			acp := &fakeLauncher{}
			r := &Runner{
				Workspaces:   workspace.NewStub(t.TempDir()),
				Launcher:     &fakeLauncher{},
				AcpLauncher:  acp,
				Kit:          "kit-ref",
				Image:        image,
				SessionsRoot: sessionsRoot,
			}
			_, err := r.Start(context.Background(), Plan{
				Kind:        agent.TaskAgent,
				Branch:      "feat-x",
				ProjectPath: projectPath,
				TaskPath:    filepath.Join(orchDir, "tasks", "first.yaml"),
				TaskName:    "first",
				Harness:     tc.harness,
			})
			if tc.wantErr {
				if err == nil || !strings.Contains(err.Error(), "unknown harness") {
					t.Fatalf("Start err = %v, want unknown harness", err)
				}
				if acp.last.Name != "" {
					t.Errorf("launched despite unknown harness: %+v", acp.last)
				}
				return
			}
			if err != nil {
				t.Fatalf("Start: %v", err)
			}
			wantName, wantImage, wantKit := task.HarnessDefault, image, "kit-ref"
			if tc.harness == task.HarnessCodex {
				// The claude kit is never layered onto the codex image.
				wantName, wantImage, wantKit = task.HarnessCodex, DefaultCodexImage, ""
			}
			if got := argValue(acp.last.Command, "--kit"); got != wantKit {
				t.Errorf("--kit = %q, want %q", got, wantKit)
			}
			if got := argValue(acp.last.Command, "--template"); got != wantImage {
				t.Errorf("--template = %q, want %q", got, wantImage)
			}
			// Only codex names its agent: the claude argv is unchanged.
			if got, want := argValue(acp.last.Command, "--agent"), map[bool]string{true: "codex"}[tc.harness == task.HarnessCodex]; got != want {
				t.Errorf("--agent = %q, want %q in %v", got, want, acp.last.Command)
			}
			rec, err := session.Store{Root: sessionsRoot}.Read(acp.last.Name)
			if err != nil {
				t.Fatalf("read session.json: %v", err)
			}
			if rec.Harness != wantName || rec.Template != wantImage {
				t.Errorf("session harness/template = %q/%q, want %q/%q", rec.Harness, rec.Template, wantName, wantImage)
			}
		})
	}
}

// The codex launch's argv: the codex image as --template (CodexImage when
// set), --agent codex, no --kit, and the shared flags as for claude.
func TestACPLaunchCodexArgv(t *testing.T) {
	const codexImage = "registry.example/codex-acp:9"
	orchDir := t.TempDir()
	projectPath := filepath.Join(orchDir, "project.yaml")
	if err := os.WriteFile(projectPath, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	acp := &fakeLauncher{}
	r := &Runner{
		Workspaces:   workspace.NewStub(t.TempDir()),
		Launcher:     &fakeLauncher{},
		AcpLauncher:  acp,
		Kit:          "kit-ref",
		Image:        "slimslenderslacks/claude-code-acp:0.90.0",
		CodexImage:   codexImage,
		SessionsRoot: t.TempDir(),
	}
	if _, err := r.Start(context.Background(), Plan{
		Kind:        agent.TaskAgent,
		Branch:      "feat-x",
		ProjectPath: projectPath,
		TaskPath:    filepath.Join(orchDir, "tasks", "first.yaml"),
		TaskName:    "first",
		Harness:     task.HarnessCodex,
		Model:       "gpt-6.1-sol",
	}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	cmd := acp.last.Command
	if got := argValue(cmd, "--template"); got != codexImage {
		t.Errorf("--template = %q, want %q", got, codexImage)
	}
	if got := argValue(cmd, "--agent"); got != "codex" {
		t.Errorf("--agent = %q, want codex", got)
	}
	if hasFlag(cmd, "--kit") {
		t.Errorf("codex launch carries --kit: %v", cmd)
	}
	if got := argValue(cmd, "--model"); got != "gpt-6.1-sol" {
		t.Errorf("--model = %q, want gpt-6.1-sol", got)
	}
	if !hasFlag(cmd, "--exit-when-empty") {
		t.Errorf("codex task launch lacks --exit-when-empty: %v", cmd)
	}
	if err := r.CheckHarness(task.HarnessCodex); err != nil {
		t.Errorf("CheckHarness(codex-acp) = %v", err)
	}
	if err := r.CheckHarness("nope"); err == nil || !strings.Contains(err.Error(), "unknown harness") {
		t.Errorf("CheckHarness(nope) = %v, want unknown harness", err)
	}
}

func TestHarnessTemplateDefaultsToStockClaude(t *testing.T) {
	if got := (Harness{Kit: "k"}).Template(); got != "claude" {
		t.Errorf("Template() with no image = %q, want claude", got)
	}
}

// A planning launch lists the registry's harnesses and the project's harness
// (the Plan's Harness) in its prompt and context file, so the planner can
// pick one per task (docs/proposals/agent-extensibility.md I.2).
func TestACPLaunchPlanningAgentListsHarnesses(t *testing.T) {
	workingDir := t.TempDir()
	projectPath := filepath.Join(workingDir, "project.yaml")
	if err := os.WriteFile(projectPath, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	r := &Runner{
		AcpLauncher:    &fakeLauncher{},
		Image:          "acp:1",
		SessionsRoot:   t.TempDir(),
		AcpWrapperPath: "/bin/acp-wrapper",
		HarnessFile: harnessFileOf(t, `harnesses:
  - name: claude-acp-java
    agent: claude
    image: java:1
    description: Claude Code with JDK 21.
    tools: [java, mvn]
`),
	}
	if _, err := r.Start(context.Background(), Plan{
		Kind:        agent.PlanningAgent,
		WorkingDir:  workingDir,
		ProjectPath: projectPath,
		Branch:      "feat-x",
		Harness:     "claude-acp-java",
	}); err != nil {
		t.Fatalf("Start: %v", err)
	}
	instr, err := os.ReadFile(filepath.Join(workingDir, ".orch", "instructions.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"the project default: `claude-acp-java`",
		"  - `claude-acp`: " + claudeHarnessDescription + "\n",
		"  - `codex-acp`: " + codexHarnessDescription + "\n",
		"  - `claude-acp-java`: Claude Code with JDK 21. (tools: java, mvn)\n",
	} {
		if !strings.Contains(string(instr), want) {
			t.Errorf("instructions.md missing %q:\n%s", want, instr)
		}
	}
	ctxFile, err := os.ReadFile(filepath.Join(workingDir, ".orch", "context.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"harnesses:\n    - claude-acp\n    - codex-acp\n    - claude-acp-java\n", "project_harness: claude-acp-java\n"} {
		if !strings.Contains(string(ctxFile), want) {
			t.Errorf("context.yaml missing %q:\n%s", want, ctxFile)
		}
	}
}
