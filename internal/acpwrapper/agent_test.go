package acpwrapper

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestParseAgent(t *testing.T) {
	for in, want := range map[string]Agent{"": AgentClaude, "claude": AgentClaude, " Codex ": AgentCodex, "codex": AgentCodex} {
		got, err := ParseAgent(in)
		if err != nil || got != want {
			t.Errorf("ParseAgent(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	if _, err := ParseAgent("gemini"); err == nil {
		t.Error("ParseAgent(gemini) succeeded, want an error")
	}
}

func TestNormalizeAgent(t *testing.T) {
	base := func(a Agent) Config {
		return Config{SessionID: "s", SessionsRoot: t.TempDir(), TemplateImage: "img", Workspaces: []string{"/repo"}, Agent: a}
	}
	c := base("")
	if err := c.normalize(); err != nil || c.Agent != AgentClaude {
		t.Errorf("normalize unset agent: %v, Agent = %q, want %q", err, c.Agent, AgentClaude)
	}
	c = base("codex")
	if err := c.normalize(); err != nil || c.Agent != AgentCodex {
		t.Errorf("normalize codex: %v, Agent = %q", err, c.Agent)
	}
	c = base("gemini")
	if err := c.normalize(); err == nil || !strings.Contains(err.Error(), "unknown agent") {
		t.Errorf("normalize gemini: %v, want unknown agent", err)
	}
}

// Setting Agent to claude explicitly changes nothing against leaving it unset.
func TestClaudeAgentMatchesUnset(t *testing.T) {
	unset := Config{SandboxName: "acp-s", Model: "opus", useGateway: true, mcpURL: "http://gw", Workspaces: []string{"/repo"}}
	claude := unset
	claude.Agent = AgentClaude
	if a, b := unset.execArgs(), claude.execArgs(); !reflect.DeepEqual(a, b) {
		t.Errorf("execArgs differ: unset %v, claude %v", a, b)
	}
	if unset.Harness() != claude.Harness() || claude.Harness() != StockTemplate {
		t.Errorf("Harness: unset %q, claude %q", unset.Harness(), claude.Harness())
	}
	if unset.currentHarness("x").Agent != "" || claude.currentHarness("x").Agent != "" {
		t.Error("a claude harness record must not carry an agent")
	}
}

func codexConfig() Config {
	return Config{
		SandboxName:   "acp-s",
		Agent:         AgentCodex,
		TemplateImage: "docker.io/slimslenderslacks/codex-acp:0.1.0",
		SbxPath:       "sbx",
		Workspaces:    []string{"/repo"},
	}
}

func TestEnsureSandboxCreatesCodex(t *testing.T) {
	f := &fakeSbx{lsOutput: `{"sandboxes":[]}`}
	if _, err := ensureSandbox(context.Background(), f.run, codexConfig()); err != nil {
		t.Fatalf("ensureSandbox: %v", err)
	}
	want := []string{
		"sbx", "create", "codex", "--name", "acp-s",
		"-t", "docker.io/slimslenderslacks/codex-acp:0.1.0", "--pull", "missing", "/repo",
	}
	if !reflect.DeepEqual(f.calls[1], want) {
		t.Errorf("create call = %v, want %v", f.calls[1], want)
	}
}

func TestExecArgsCodex(t *testing.T) {
	c := codexConfig()
	c.mcpURL = "http://gw"
	c.useGateway = true
	c.Model = "gpt-6.1-sol"
	got := c.execArgs()
	want := []string{
		"exec",
		"-e", "MCP_URL=http://gw",
		"-e", "ANTHROPIC_BASE_URL=https://llm.es.atko.services",
		"-e", "NO_BROWSER=1",
		"-e", "CODEX_MODEL=gpt-6.1-sol",
		"-w", "/repo",
		"acp-s", "--", "codex-acp-client",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("execArgs() = %v, want %v", got, want)
	}
	for _, kv := range claudeEnv {
		if slices.Contains(got, kv) {
			t.Errorf("codex execArgs carries claude env %s", kv)
		}
	}
}

func TestCodexHarnessAndLLMURL(t *testing.T) {
	c := codexConfig()
	if got := c.Harness(); got != c.TemplateImage {
		t.Errorf("Harness() = %q, want the image", got)
	}
	c.TemplateImage = ""
	if got := c.Harness(); got != "codex" {
		t.Errorf("Harness() without image = %q, want codex", got)
	}
	if got := c.llmURL(); got != "https://api.openai.com" {
		t.Errorf("llmURL() = %q, want the OpenAI API", got)
	}
	c.useGateway = true
	if got := c.llmURL(); got != "https://llm.es.atko.services" {
		t.Errorf("llmURL() with gateway = %q", got)
	}
}

// A persistent sandbox created for claude is recreated when the agent turns
// to codex.
func TestHarnessDriftOnAgentChange(t *testing.T) {
	c := harnessConfig(t, writeKit(t, "v1"))
	c.saveHarness(c.SandboxName)
	c.Agent = AgentCodex
	if drift := c.harnessDrift(c.SandboxName); !strings.Contains(drift, "created for agent claude, now codex") {
		t.Errorf("harnessDrift = %q, want an agent change", drift)
	}
	c.saveHarness(c.SandboxName)
	if drift := c.harnessDrift(c.SandboxName); drift != "" {
		t.Errorf("harnessDrift after codex create = %q, want none", drift)
	}
}

// codexPreflightSbx simulates `sbx exec` in a codex sandbox: it only answers
// the codex entrypoint and CLI, so a check still asking claude fails.
type codexPreflightSbx struct {
	calls   [][]string
	oktaURL string
}

func (f *codexPreflightSbx) run(_ context.Context, name string, args ...string) ([]byte, error) {
	f.calls = append(f.calls, append([]string{name}, args...))
	joined := strings.Join(args, " ")
	switch {
	case args[0] == "rm":
		return nil, nil
	case strings.Contains(joined, `grep -q CODEX_ACP_REGISTER_ONLY "$(command -v codex-acp-client)"`):
		return nil, nil
	case strings.HasSuffix(joined, "-- codex-acp-client"):
		return nil, nil
	case strings.Contains(joined, "-- codex mcp get okta-gateway"):
		if f.oktaURL == "" {
			return []byte("No MCP server named 'okta-gateway' found."), errExit1
		}
		return []byte("okta-gateway\n  enabled: true\n  transport: streamable_http\n  url: " + f.oktaURL + "\n"), nil
	}
	return []byte("not found"), errExit1
}

func TestOktaGatewayPreflightCodex(t *testing.T) {
	const url = "http://host.docker.internal:3333/gateways/abc"
	c := harnessConfig(t, writeKit(t, "v1"))
	c.Agent = AgentCodex
	c.TemplateImage = "docker.io/slimslenderslacks/codex-acp:0.1.0"
	c.mcpURL = url
	f := &codexPreflightSbx{oktaURL: url}
	if err := requireOktaGateway(context.Background(), f.run, c); err != nil {
		t.Fatalf("requireOktaGateway: %v", err)
	}
	var registered bool
	for _, call := range f.calls {
		j := strings.Join(call, " ")
		if strings.Contains(j, "claude") {
			t.Errorf("codex preflight ran a claude command: %v", call)
		}
		if strings.HasSuffix(j, "-- codex-acp-client") {
			registered = strings.Contains(j, "-e MCP_URL="+url) && strings.Contains(j, "-e CODEX_ACP_REGISTER_ONLY=1") && strings.Contains(j, "-w /repo")
		}
	}
	if !registered {
		t.Errorf("register-only call missing MCP_URL / CODEX_ACP_REGISTER_ONLY / cwd: %v", f.calls)
	}

	// okta-gateway not registered: the sandbox is removed and the launch fails.
	f = &codexPreflightSbx{}
	err := requireOktaGateway(context.Background(), f.run, c)
	if err == nil || !strings.Contains(err.Error(), "okta-gateway is not registered") {
		t.Fatalf("requireOktaGateway without okta-gateway = %v", err)
	}
	if !slices.ContainsFunc(f.calls, func(call []string) bool { return call[1] == "rm" }) {
		t.Errorf("sandbox not removed: %v", f.calls)
	}

	if problem, _ := oktaGatewayPreflight(context.Background(), f.run, Config{Agent: AgentCodex}); !strings.Contains(problem, "codex-acp-client leaves the stock mcp-gateway") {
		t.Errorf("no-MCP_URL problem = %q, want it to name codex-acp-client", problem)
	}
}

var errExit1 = errors.New("exit status 1")
