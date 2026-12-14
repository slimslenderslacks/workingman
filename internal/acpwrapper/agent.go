package acpwrapper

import (
	"fmt"
	"strings"

	"github.com/slimslenderslacks/work/internal/sbx"
)

// Agent is the kind of ACP agent the sandbox runs (Config.Agent): it picks the
// sbx agent passed to `sbx create`, the entrypoint `sbx exec` runs, the env
// injected into it and the CLI the okta-gateway preflight inspects.
type Agent string

const (
	// AgentClaude is Claude Code over acp-kit's claude-acp-client
	// (slimslenderslacks/claude-code-acp). The default.
	AgentClaude Agent = "claude"
	// AgentCodex is OpenAI Codex over acp-kit's codex-acp-client
	// (slimslenderslacks/codex-acp), which wraps @agentclientprotocol/codex-acp.
	AgentCodex Agent = "codex"
)

// Agents lists the supported Agent values, default first.
var Agents = []Agent{AgentClaude, AgentCodex}

// ParseAgent maps a flag value to an Agent; empty is AgentClaude.
func ParseAgent(s string) (Agent, error) {
	switch a := Agent(strings.ToLower(strings.TrimSpace(s))); a {
	case "", AgentClaude:
		return AgentClaude, nil
	case AgentCodex:
		return AgentCodex, nil
	default:
		return "", fmt.Errorf("acpwrapper: unknown agent %q (want %s or %s)", s, AgentClaude, AgentCodex)
	}
}

// agentSpec is what differs between agents. Everything else — mounts,
// policies, the MCP gateway, git identity and signing, the preflights — is
// shared.
type agentSpec struct {
	// sbxAgent is the agent argument of `sbx create <agent>`, and the
	// template Harness reports when no TemplateImage is set.
	sbxAgent string
	// entrypoint is the ACP client `sbx exec` runs (acp-kit's stable name).
	entrypoint string
	// env is injected into every `sbx exec` of the entrypoint.
	env []string
	// modelEnv carries Config.Model.
	modelEnv string
	// registerOnlyEnv, set to 1, makes the entrypoint register okta-gateway
	// and exit; its name in the entrypoint script also marks one new enough
	// to do so (see oktaGatewayPreflight).
	registerOnlyEnv string
	// cli is the agent's own CLI, whose `mcp get <name>` the okta-gateway
	// preflight runs.
	cli string
	// projectMCPConfig is where a project-scope MCP server the entrypoint
	// never edits would come from (named in the preflight's warning).
	projectMCPConfig string
	// directAPIURL is where the agent goes when ANTHROPIC_BASE_URL is unset.
	directAPIURL string
}

var agentSpecs = map[Agent]agentSpec{
	AgentClaude: {
		sbxAgent:         "claude",
		entrypoint:       "claude-acp-client",
		env:              claudeEnv,
		modelEnv:         "ANTHROPIC_MODEL",
		registerOnlyEnv:  entrypointMarker,
		cli:              "claude",
		projectMCPConfig: ".mcp.json",
		directAPIURL:     directAPIURL,
	},
	AgentCodex: {
		sbxAgent:         "codex",
		entrypoint:       "codex-acp-client",
		env:              sbx.CodexEnv,
		modelEnv:         sbx.CodexModelEnv,
		registerOnlyEnv:  "CODEX_ACP_REGISTER_ONLY",
		cli:              "codex",
		projectMCPConfig: ".codex/config.toml",
		directAPIURL:     "https://api.openai.com",
	},
}

// agent is c's agentSpec; an unset (or, before normalize, unknown) Agent is
// claude.
func (c Config) agent() agentSpec {
	if s, ok := agentSpecs[c.Agent]; ok {
		return s
	}
	return agentSpecs[AgentClaude]
}
