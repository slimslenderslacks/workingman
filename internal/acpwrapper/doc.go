// Package acpwrapper is the core of the acp-wrapper binary: it runs a Claude
// (or Codex) ACP agent inside an sbx sandbox and serves it to clients over a
// per-session unix socket, agent.sock.
//
// Role: wrapper
//
// [Run] creates (or reuses) an sbx claude sandbox from the prebuilt ACP image
// (slimslenderslacks/claude-code-acp, built by acp-kit), execs its
// `claude-acp-client` entrypoint inside it over
// `sbx exec` (it speaks the Agent Client Protocol on its stdio), and listens on
// <SessionsRoot>/<SessionID>/agent.sock. One acp-wrapper process backs one
// session; orch's runner spawns it for each ACP agent.
//
// [Config].Agent selects the agent (agent.go). [AgentClaude], the default, is
// the path above. [AgentCodex] runs `sbx create codex` from acp-kit's Codex
// image (slimslenderslacks/codex-acp) and execs its `codex-acp-client`
// entrypoint, a wrapper around @agentclientprotocol/codex-acp, with
// sbx.CodexEnv instead of sbx.ClaudeEnv and the model as CODEX_MODEL. The
// entrypoint takes the same signals as claude-acp-client: MCP_URL, which it
// registers with `codex mcp add okta-gateway`, and ANTHROPIC_BASE_URL, on
// which it gives Codex a model provider for the LLM gateway's Responses API.
// The okta-gateway preflight runs it with CODEX_ACP_REGISTER_ONLY=1 and asks
// `codex mcp get`. Everything else (mounts, policies, the MCP gateway, git
// identity, the preflights) is shared.
//
// The socket bridge (bridge.go) multiplexes the agent's one stdio pair across
// any number of clients, framed on newline-delimited JSON-RPC boundaries: one
// reader splits the agent's stdout into frames and copies each to every
// connected client, and each client's frames are written to stdin whole, under
// a mutex. A client that falls too far behind is dropped and can reconnect.
// Every agent frame is also appended to stream.log ([LogName]) so a client that
// connects later can replay the earlier output; the socket only carries the
// stream from "now". Each session/prompt a client sends is recorded there too,
// before the agent sees it, wrapped as an acpclient.PromptRecordMethod
// notification (acpclient.PromptRecordLine) carrying the sender attribution
// from the request's _meta, so the log shows both sides of the conversation,
// including prompts the daemon injects, without a client request's id or
// sessionId confusing the log's readers.
//
// Next to the socket the wrapper keeps session.json up to date (starting,
// running, exited/failed) so the TUI and a restarting daemon can find the
// session and tell what drives it. The session ends when the agent exits or ctx
// is cancelled, or, depending on [Config]: when the last client leaves
// (ExitWhenEmpty, one-shot agents), or for a persistent session (the wolf)
// after the project has been unblocked for UnblockGrace or idle for
// IdleTimeout. On exit the sandbox is removed unless the task's status, or
// SaveSandbox, says to keep it for inspection. Every sbx call whose output is
// parsed as JSON (`sbx ls --json` to find the sandbox, `sbx secret ls --json`)
// goes through [sbx.Client]: stdout only, WARN/log lines around the document
// skipped, retried with backoff and serialized host-wide by a lock file
// beside the sessions root, failing the launch if it never answers. Before
// the agent starts, Run also routes it through the LLM gateway when a gateway
// secret is configured,
// checks from inside the sandbox that the API endpoint's TLS chain is trusted
// (failing the launch rather than starting an agent that can only answer
// "Self-signed certificate detected"),
// checks that the SSH signing key is usable, and checks ssh push access for
// sessions that will push.
//
// # Key types
//
//   - [Config] — everything one session needs: ids and paths, kit and
//     template, workspaces ([SplitMount] / [JoinMount] handle the `:ro`
//     suffix), lifecycle mode, task/project paths, git identity and signing,
//     model, the per-sandbox MCP gateway (MCPGateway, see
//     internal/mcpgateway) and sbx policies. cmd/acp-wrapper fills it from
//     flags. [Config.SessionDir], [Config.SocketPath] and [Config.LogPath] give
//     the on-disk layout.
//   - [Agent] — the agent kind ([AgentClaude], [AgentCodex]; [ParseAgent]
//     reads the --agent flag).
//   - [Run] — the blocking main loop described above.
//   - [SocketName], [LogName] — the file names inside a session directory.
//
// # Collaborators
//
// Uses [github.com/slimslenderslacks/work/internal/session] for the session
// directory layout and session.json, internal/sbx to parse `sbx ls`,
// internal/policy for the sbx policy rules applied to the sandbox,
// internal/gitsign for the signing and push preflights, and internal/task and
// internal/project to read the task status (sandbox retention) and project
// status (unblock grace), and internal/acpclient for the stream.log prompt
// record. Used only by cmd/acp-wrapper. The clients on the
// other end of agent.sock are
// [github.com/slimslenderslacks/work/internal/acpclient] (the TUI watcher) and
// [github.com/slimslenderslacks/work/internal/acpchat] (the daemon's router).
// See docs/explanation/ssh-agent.md for the signing setup.
package acpwrapper
