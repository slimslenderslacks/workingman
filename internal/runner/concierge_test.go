package runner

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/session"
)

func TestConciergeSandboxNameIsProjectIndependent(t *testing.T) {
	for _, p := range []string{"", "/orch/myproj/project.yaml"} {
		if got := ACPSandboxNameFor(agent.ConciergeAgent, p, ""); got != "sandbox-concierge" {
			t.Errorf("ACPSandboxNameFor(%q) = %q, want sandbox-concierge", p, got)
		}
	}
	if ConciergeSandbox != "sandbox-concierge" || ConciergeSession != "sandbox-concierge" {
		t.Errorf("constants = %q, %q", ConciergeSandbox, ConciergeSession)
	}
}

// The concierge gets its fixed names, a persistent wrapper, a dynamic gateway
// with no servers, its own mounts and no orch roots.
func TestStartConciergeAgent(t *testing.T) {
	base := t.TempDir()
	scratch := filepath.Join(base, "concierge-agent")
	sessionsRoot := filepath.Join(base, "sessions")
	dir := filepath.Join(base, "concierge")
	requests := filepath.Join(dir, "requests")
	results := filepath.Join(dir, "results")
	info := filepath.Join(dir, "info")
	devRoot := filepath.Join(base, "dev")

	acp := &fakeLauncher{}
	r := &Runner{
		Launcher:       &fakeLauncher{},
		AcpLauncher:    acp,
		Kit:            "/kits/acp-kit",
		SessionsRoot:   sessionsRoot,
		AcpWrapperPath: "/bin/acp-wrapper",
		MCPGatewayURL:  "http://localhost:3333",
	}
	_, err := r.Start(context.Background(), Plan{
		Kind:           agent.ConciergeAgent,
		WorkingDir:     scratch,
		WritableMounts: []string{requests},
		ReadOnlyMounts: []string{results, info, devRoot},
		Observe:        Observe{ConciergeDir: dir, ConciergeRoots: []string{devRoot}},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	cmd := acp.last.Command
	for flag, want := range map[string]string{"--session-id": "sandbox-concierge", "--sandbox": "sandbox-concierge", "--kind": "concierge"} {
		if got := argValue(cmd, flag); got != want {
			t.Errorf("%s = %q, want %q", flag, got, want)
		}
	}
	for _, f := range []string{"--persistent", "--mcp-dynamic", "--mcp-gateway-url"} {
		if !hasFlag(cmd, f) {
			t.Errorf("missing %s: %v", f, cmd)
		}
	}
	for _, f := range []string{"--exit-when-empty", "--project-path", "--task-path"} {
		if hasFlag(cmd, f) {
			t.Errorf("must not carry %s: %v", f, cmd)
		}
	}
	// post-office is its only static server; the gateway stays dynamic.
	if got := argValues(cmd, "--mcp-server"); !reflect.DeepEqual(got, []string{PostOfficeMCP}) {
		t.Errorf("--mcp-server = %v, want [%s]", got, PostOfficeMCP)
	}
	want := []string{scratch, requests, results + ":ro", info + ":ro", devRoot + ":ro"}
	if got := argValues(cmd, "--workspace"); !reflect.DeepEqual(got, want) {
		t.Errorf("--workspace = %v, want %v", got, want)
	}

	instr, err := os.ReadFile(filepath.Join(scratch, ".orch", "instructions.md"))
	if err != nil {
		t.Fatalf("instructions.md: %v", err)
	}
	for _, want := range []string{"sandbox-concierge agent", filepath.Join(dir, "requests"), devRoot, "launch_interactive_sandbox"} {
		if !strings.Contains(string(instr), want) {
			t.Errorf("instructions.md missing %q", want)
		}
	}
	ctxYAML, err := os.ReadFile(filepath.Join(scratch, ".orch", "context.yaml"))
	if err != nil {
		t.Fatalf("context.yaml: %v", err)
	}
	for _, want := range []string{"kind: concierge", "concierge_dir: " + dir, "sandboxed: true"} {
		if !strings.Contains(string(ctxYAML), want) {
			t.Errorf("context.yaml missing %q:\n%s", want, ctxYAML)
		}
	}
	rec, err := (session.Store{Root: sessionsRoot}).Read("sandbox-concierge")
	if err != nil {
		t.Fatalf("session.json: %v", err)
	}
	if rec.Kind != "concierge" || rec.SandboxName != "sandbox-concierge" || !rec.Persistent || rec.ProjectPath != "" {
		t.Errorf("session record = %+v", rec)
	}
}

func TestConciergeGatewayIsDynamicUnlessStatic(t *testing.T) {
	r := &Runner{AcpLauncher: &fakeLauncher{}, MCPGatewayURL: "http://localhost:3333"}
	if !r.MCPGatewayDynamic(agent.ConciergeAgent) {
		t.Error("the concierge's gateway must be dynamic (mcp-find browses the catalog)")
	}
	with, servers, dyn := r.acpGateway("concierge", nil, false)
	if !with || len(servers) != 0 || !dyn {
		t.Errorf("acpGateway = (%v, %v, %v), want a server-less dynamic gateway", with, servers, dyn)
	}
	// With post-office granted by MCPServersFor the gateway is still dynamic.
	servers = r.MCPServersFor(Plan{Kind: agent.ConciergeAgent})
	with, servers, dyn = r.acpGateway("concierge", servers, r.MCPGatewayDynamic(agent.ConciergeAgent))
	if !with || !reflect.DeepEqual(servers, []string{PostOfficeMCP}) || !dyn {
		t.Errorf("acpGateway = (%v, %v, %v), want dynamic gateway with post-office", with, servers, dyn)
	}
	r.MCPGatewayStatic = true
	if r.MCPGatewayDynamic(agent.ConciergeAgent) {
		t.Error("--mcp-gateway-static must turn dynamic off")
	}
	if with, _, _ := r.acpGateway("concierge", nil, false); with {
		t.Error("static mode with no servers must give no gateway")
	}
}

func TestStartConciergeAgentNeedsACP(t *testing.T) {
	r := &Runner{Launcher: &fakeLauncher{}}
	_, err := r.Start(context.Background(), Plan{Kind: agent.ConciergeAgent, WorkingDir: t.TempDir()})
	if err == nil || !strings.Contains(err.Error(), "ACP") {
		t.Fatalf("Start without ACP = %v, want an error naming ACP", err)
	}
}
