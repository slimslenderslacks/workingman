package runner

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/task"
)

// declaredKind is the dynamic kind of a task-gate kind file with body.
func declaredKind(t *testing.T, name, body string) agent.Kind {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, name+".yaml"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	k, ok := agent.NewRegistry(dir, nil, nil, nil).Kind(name)
	if !ok {
		t.Fatalf("kind %s not registered", name)
	}
	return k
}

func TestGateResultPath(t *testing.T) {
	if got, want := GateResultPath("/orch/s/project.yaml", "api", "scan"), "/orch/s/gates/api/scan.yaml"; got != want {
		t.Errorf("GateResultPath = %q, want %q", got, want)
	}
	if got := GateResultPath("", "api", "scan"); got != "" {
		t.Errorf("GateResultPath without a project = %q", got)
	}
}

func TestReadGateResult(t *testing.T) {
	dir := t.TempDir()
	write := func(body string) string {
		p := filepath.Join(dir, "r.yaml")
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	r, err := ReadGateResult(write("result: Fail\nsummary: |\n  logs the token\n  more detail\nfindings: handler.go:42\n"))
	if err != nil || r.Result != task.GateFail || r.Summary != "logs the token" || r.Findings != "handler.go:42" {
		t.Errorf("ReadGateResult = %+v, %v", r, err)
	}
	if r, err := ReadGateResult(write(`{"result": "pass"}`)); err != nil || r.Result != task.GatePass {
		t.Errorf("ReadGateResult(json) = %+v, %v", r, err)
	}
	if _, err := ReadGateResult(filepath.Join(dir, "missing.yaml")); !errors.Is(err, ErrNoGateResult) {
		t.Errorf("missing file: err = %v, want ErrNoGateResult", err)
	}
	for _, bad := range []string{"result: maybe\n", "result: running\n", "summary: no verdict\n", "result: [\n"} {
		if _, err := ReadGateResult(write(bad)); err == nil || errors.Is(err, ErrNoGateResult) {
			t.Errorf("ReadGateResult(%q) err = %v, want an invalid-result error", bad, err)
		}
	}
}

// A task gate mounts the worktree it reviews and its git dirs read-only and
// the orch dir writable for the result file (K.2).
func TestGateSandboxWorkspaces(t *testing.T) {
	k := declaredKind(t, "scan", "name: scan\nshape: task-gate\nprompt: scan\n")
	p := Plan{
		Kind: k, ProjectPath: "/orch/s/project.yaml", TaskName: "api",
		TaskWorktree: "/ws/feat/.worktrees/api", WorktreeMounts: []string{"/ws/feat/gateway/.git", "/ws/feat/.gomodcache"},
	}
	got := sandboxWorkspaces(p, p.TaskWorktree, "")
	want := []string{"/ws/feat/.worktrees/api:ro", "/ws/feat/gateway/.git:ro", "/ws/feat/.gomodcache:ro", "/orch/s"}
	if !slices.Equal(got, want) {
		t.Errorf("gate workspaces = %v, want %v", got, want)
	}
	// The task agent's own mounts are unchanged: all read-write.
	p.Kind = agent.TaskAgent
	if got := sandboxWorkspaces(p, p.TaskWorktree, ""); slices.ContainsFunc(got, func(m string) bool { return strings.HasSuffix(m, ReadOnlySuffix) }) {
		t.Errorf("task workspaces = %v, want no read-only mount", got)
	}
}

// A declared kind's gateway is exactly its kind file's servers, never the
// daemon's default set or the task's static_mcps, which may route to GitHub.
func TestDeclaredMCPServers(t *testing.T) {
	r := &Runner{MCPGatewayURL: "http://gw", MCPGatewayServers: []string{"github"}}
	scan := declaredKind(t, "scan", "name: scan\nshape: task-gate\nprompt: scan\n")
	if got := r.MCPServersFor(Plan{Kind: scan, StaticMCPs: []string{"github"}}); !slices.Equal(got, []string{"post-office"}) {
		t.Errorf("default declared servers = %v, want [post-office]", got)
	}
	bare := declaredKind(t, "bare", "name: bare\nshape: task-gate\nprompt: scan\nmcp:\n  servers: []\n")
	if got := r.MCPServersFor(Plan{Kind: bare}); len(got) != 0 {
		t.Errorf("servers of a kind asking for none = %v", got)
	}
	if got := r.MCPServersFor(Plan{Kind: agent.TaskAgent}); !slices.Equal(got, []string{"github", PostOfficeMCP}) {
		t.Errorf("task agent servers = %v (built-ins unchanged)", got)
	}
}

// A gate's template sees its result path and its kind file's extra: block.
func TestGatePromptData(t *testing.T) {
	k := declaredKind(t, "scan", "name: scan\nshape: task-gate\nprompt: scan\nextra:\n  severity: high\n")
	r := &Runner{}
	d := r.PromptData(Plan{Kind: k, TaskName: "api", GateResultPath: "/orch/s/gates/api/scan.yaml"}, "/wt", "")
	if d.GateResultPath != "/orch/s/gates/api/scan.yaml" || d.Extra["severity"] != "high" {
		t.Errorf("PromptData = result %q extra %v", d.GateResultPath, d.Extra)
	}
	if d := r.PromptData(Plan{Kind: agent.TaskAgent}, "/wt", ""); d.Extra != nil {
		t.Errorf("a built-in's Extra = %v, want nil", d.Extra)
	}
}
