// Package llmproxy is the LLM reverse proxy sandboxes reach as
// http://host.docker.internal:7079/s/<sandbox>/<token>: it forwards their
// Anthropic API calls to llm.es.atko.services with the proxy's own credential
// and publishes each /v1/messages exchange to Capsule as session events.
//
// Role: daemon
//
// The proxy is built to run inside the orch daemon on host loopback
// (docs/capsule-llm-proxy.md, option A + C), but has no daemon imports.
// cmd/orch starts it with --llm-proxy (off by default) and hands the runner
// its listen address and key, so every sandbox-creating path computes the
// sandbox's URL.
//
// Each sandbox's ANTHROPIC_BASE_URL carries its name and an HMAC token
// ([SandboxBaseURL], [TokenFor], [VerifyToken]); the key lives in
// ~/.workingman/llm-proxy/key ([LoadOrCreateKey]). A request with a bad or
// missing token gets 403 with Anthropic's error envelope and no upstream
// call. A good one has its /s/<sandbox>/<token> prefix stripped, its
// Authorization, x-api-key and Proxy-Authorization headers removed and the
// gateway credential set ([CredentialLoader], [ParseCredentialRef]: op://,
// env:, file: or passthrough), and is forwarded by httputil.ReverseProxy
// with FlushInterval -1, so SSE frames reach the agent as upstream sends
// them. Upstream statuses and bodies pass through verbatim. GET
// /s/<sandbox>/<token>/healthz is answered by the proxy itself.
//
// Observation is off the forwarding path. The request body is teed into a
// bounded buffer as the transport reads it; response chunks are copied and
// handed to a per-call parser goroutine with a non-blocking send, and when
// the parser falls behind, or a capture cap or the global budget is hit,
// capture stops and the event is metadata only. The parser normalizes the
// Anthropic request into the LiteLLM dialect (system, user, assistant with
// toolCalls, tool with toolCallId), follows the SSE stream or JSON (or gzip
// JSON) response for the answer, stop reason and usage, applies the content
// mode, audit.Redact masking and truncation with middle elision, and
// publishes a capsule.PreEvent then a capsule.PostEvent with the same
// requestId. Nothing here waits on Capsule: a Capsule outage cannot change
// an LLM response's bytes or timing.
//
// # Key types
//
//   - [Config] — listener, upstream, key, credential, Capsule shaping and
//     caps; [CheckListen] refuses a non-loopback address.
//   - [Server] — the http.Handler; [New], [Server.ListenAndServe],
//     [Server.Shutdown], [Server.ReloadCredential], [Server.CheckUpstream]
//     and [Server.Stats].
//   - [EventPublisher] — where events go; *capsule.Publisher.
//   - [Resolver] and [Identity] — sandbox name → orch session, kind,
//     project and task; [SessionResolver] scans session.json records.
//
// # Collaborators
//
// Uses internal/capsule for the event types and publisher, internal/audit
// for redaction, internal/onepassword for op:// credentials, internal/session
// and internal/task for identity, and internal/sbx for the gateway host.
// Started by cmd/orch; internal/runner computes the per-sandbox URLs with
// [SandboxBaseURL], and sbx-create.sh computes the same token with openssl.
// See docs/capsule-llm-proxy.md.
package llmproxy
