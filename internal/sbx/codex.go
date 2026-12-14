package sbx

// CodexEnv is the KEY=VALUE environment every sandboxed Codex agent gets
// (acp-kit's codex image, slimslenderslacks/codex-acp). Codex needs no model
// aliases or traffic switches: its codex-acp-client entrypoint points Codex at
// the LLM gateway itself when it sees ANTHROPIC_BASE_URL (GatewayBaseURLEnv,
// added only when GatewaySecretConfigured), keyed by the ANTHROPIC_AUTH_TOKEN
// sbx injects for that host. NO_BROWSER hides the ChatGPT browser login, which
// cannot complete in a headless sandbox; the entrypoint defaults it too.
var CodexEnv = []string{
	"NO_BROWSER=1",
}

// CodexModelEnv is the variable codex-acp-client reads the model from
// (default gpt-6.1-sol). It only takes effect with the LLM gateway on: the
// entrypoint writes it into the gateway's model provider config.
const CodexModelEnv = "CODEX_MODEL"
