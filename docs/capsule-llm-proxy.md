# Capsule LLM proxy — design

Status: implemented. The packages (`internal/llmproxy`, `internal/capsule`,
§17 `llm-proxy-impl`) are wired into the daemon and every sandbox-creating
path (§17 `llm-proxy-sandbox-wiring`, §18). The proxy is off unless orch runs
with `--llm-proxy`. The live checks of §16 (A1–A6) still have to be run on a
laptop with sbx; §16 records what is known.

Goal: every LLM request a sandboxed agent makes to `llm.es.atko.services`, and
the response to it, is published to Capsule Security as a session event, for
every sandbox workingman (or `sbx-create.sh`) creates, with no per-sandbox
configuration. The LLM call itself must never be slowed down or failed
because of Capsule.

The Capsule API used here is described in
[research/capsule-security.md](research/capsule-security.md) (cited below as
"research §n"). Read its §0 first: the Capsule docs host could not be read,
so the wire format comes from Capsule's own published client plugins, and
some details are UNKNOWN.

## 0. Summary

- **Decision:** a reverse proxy **inside the orch daemon** (option C),
  listening on host loopback. Sandboxes reach it as
  `http://host.docker.internal:7079`. **The proxy injects the gateway
  credential itself** (option A's topology), and reads that credential from
  1Password at daemon start through `internal/onepassword`.
- The sandbox's `ANTHROPIC_BASE_URL` becomes
  `http://host.docker.internal:7079/s/<sandbox>/<token>`. `<token>` is an
  HMAC of the sandbox name. The path tells the proxy which sandbox sent the
  call, because the source address is always sbx's proxy and identifies
  nothing. The token stops a sandbox from posing as another one, and stops
  any other local process from using the proxy's credential. workingman
  computes the URL on every path that creates a sandbox, so nobody configures
  anything per sandbox.
- **Streaming has no added latency.** Bytes are forwarded and flushed as they
  arrive (`FlushInterval: -1`). Request and response bodies are teed into
  bounded buffers, and an off-path goroutine parses them.
- **Events use Capsule's LiteLLM dialect** (`events/pre`, `events/post`,
  research §2.1, G0). `sessionId` is Claude Code's `x-claude-code-session-id`.
  The sandbox, orch session, kind, project and task go in `caller` and
  `request.headers`.
- **Publishing is observe-only and asynchronous.** A bounded queue is sharded
  by session so each session's events stay in order. Each event is retried at
  most once. When the queue is full, events are dropped and counted. Capsule's
  `deny` verdicts are audited, never enforced.
- **Disabled by default.** When it is off, every path behaves exactly as it
  does today. When the proxy is on but unreachable from a sandbox, acp-wrapper
  falls back to the direct gateway route, and only fails the launch when no
  route exists.

## 1. Today's LLM path (what this design changes)

| Piece | Today | Source |
| --- | --- | --- |
| Endpoint constant | `sbx.LLMGatewayHost = "llm.es.atko.services"` and `sbx.GatewayBaseURLEnv = "ANTHROPIC_BASE_URL=https://llm.es.atko.services"` | `internal/sbx/claude.go` |
| When it is used | Only if `sbx secret ls --json` lists a custom secret targeting that host, scoped `global` or to the sandbox (`GatewaySecretConfigured`, `gatewayScopes`). sbx's proxy swaps the real credential in **only for requests to that host**. Without the secret, `ANTHROPIC_BASE_URL` stays unset and the agent calls `api.anthropic.com`. | `internal/sbx/claude.go`, `internal/sbx/secrets.go` |
| Model and traffic env | `sbx.ClaudeEnv` (model aliases, `CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1`, `..._EXPERIMENTAL_BETAS=1`) | `internal/sbx/claude.go` |
| acp-wrapper | `Run` calls `gatewaySecretConfigured` and sets `c.useGateway` (acpwrapper.go:1138). `llmTLSPreflight` runs curl against `llmURL()` from inside the sandbox; only curl exit 60 is fatal. `execArgs` adds `-e ANTHROPIC_BASE_URL=https://llm.es.atko.services` on every `sbx exec` (acpwrapper.go:462). | `internal/acpwrapper/acpwrapper.go`, `llmtls.go` |
| `:session` tabs | `ensureSessionSandbox` → `sessionEnv(mcpURL, useGateway)` is passed to both `sbx create` and `sbx run`. | `internal/runner/session.go` |
| Legacy terminal tab | `DefaultSandboxCreator` then `sbx exec -it -w <dir> <mcpEnv> <name> claude`. No `ClaudeEnv` and no `ANTHROPIC_BASE_URL`. | `internal/runner/runner.go:958` |
| Script | `sbx-create.sh` copies `ClaudeEnv` and the secret check (`jq` over `sbx secret ls --json`) | `sbx-create.sh:145-160` |
| Reaching the host | The MCP gateway is reached as `http://host.docker.internal:<port>`, through sbx's proxy, after `sbx policy allow network host.docker.internal:<port>,localhost:<port>` (`mcpgateway.PolicyRules`) | `internal/mcpgateway/mcpgateway.go` |

Four facts constrain the design:

1. **The credential is held outside workingman.** sbx holds it and injects
   it per host. `sbx secret ls` lists only scopes and targets, so workingman
   cannot read the value back (assumption A1, §16).
2. **The source address carries no identity.** Every sandbox's traffic to the
   host arrives from sbx's proxy on host loopback (the reason
   `mcpgateway.PolicyRules` also allows `localhost:<port>`).
3. **sbx carries plain HTTP and SSE to the host.** The MCP gateway's
   streamable-HTTP and SSE traffic already takes this route.
4. **`llm.es.atko.services` is a LiteLLM 1.105.1 proxy** (research §0), and
   Claude Code sends `x-claude-code-session-id` on every `/v1/messages` call
   (research §2.4).

## 2. Requirements

- R1 **Transparent:** no change inside the sandbox image or kit, and no
  per-sandbox setting. All configuration lives in the daemon, and every
  sandbox-creating path derives the rest.
- R2 **Zero added latency:** no buffering on the request or response path, and
  SSE events reach the agent as soon as upstream sends them.
- R3 **Never fails an LLM call** because of Capsule: no Capsule I/O on the
  request path, and a Capsule outage only drops events.
- R4 **Identity:** each event names the Claude session, the sandbox, and, when
  known, the orch session, kind, project and task.
- R5 **Redaction:** no credential is ever sent to Capsule, and secret-looking
  strings inside message content are masked by default.
- R6 **Off by default.** When it is off, argv and behaviour are the same as
  today.

## 3. Options considered

| | Option | Verdict |
| --- | --- | --- |
| A0 | Install `capsule-litellm` on the `llm.es.atko.services` LiteLLM (`litellm_settings.callbacks`, research §7.1) | Best if we administered that gateway: no proxy at all, and enforcement for free. **We don't**, so this is out of scope. The event shapes below are deliberately the plugin's, so moving to A0 later changes nothing on the Capsule side. |
| **A** | **A host-side proxy on `host.docker.internal` that receives `ANTHROPIC_BASE_URL` traffic and forwards it to `llm.es.atko.services`, adding the credential** | **Chosen for the network shape and the credential.** It needs its own copy of the credential, because sbx will not inject one for `host.docker.internal` (fact 1). |
| B | Keep `ANTHROPIC_BASE_URL` unchanged and tee using sbx policy or proxy features | **Rejected.** sbx has no documented mirror or tee feature, and we use only `policy allow/deny network` and `secret`. The only general way to do it is to make sandboxd use an upstream HTTPS proxy that intercepts TLS to `llm.es.atko.services` again. That needs a CA trusted by sandboxd on the host, depends on sandboxd honouring `HTTPS_PROXY` (unknown), and still cannot tell sandboxes apart (fact 2). |
| **C** | **A reverse proxy in the daemon, started by orch** | **Chosen for the process model.** Its lifecycle, flags, launchd args, audit log and state snapshot come free with the daemon, and it can resolve sandbox names to orch sessions in process. The cost: a daemon restart drops in-flight streams (§14, F6). The package does not depend on the daemon, so a standalone `orch llm-proxy` process remains possible if that ever matters. |

The decision is A + C: the proxy is in the daemon, sits on
`host.docker.internal`, and injects the credential.

Variant **A′**: create an sbx secret targeting `host.docker.internal`, so that
sbx injects the credential into plain-HTTP requests to the proxy and
workingman never holds it. This would be better if sbx supported it, but
whether sbx injects into non-TLS traffic is UNKNOWN (A2). The wiring task
should test it once (§16). If it works, the proxy can pass the incoming
credential through instead of setting one (`--llm-proxy-credential-ref
passthrough`).

## 4. Architecture

```
 sandbox (Claude Code / claude-acp-client)
   ANTHROPIC_BASE_URL=http://host.docker.internal:7079/s/<sandbox>/<token>
        │ plain HTTP, through sbx's proxy (policy: allow host.docker.internal:7079,localhost:7079)
        ▼
 orch daemon ── internal/llmproxy (127.0.0.1:7079)
   │ 1. check the token, strip /s/<sandbox>/<token>, strip the client's auth headers, set the real credential
   │ 2. httputil.ReverseProxy → https://llm.es.atko.services (FlushInterval -1, keep-alive pool)
   │ 3. tee request and response bytes → bounded capture buffers
   │            │ (off-path goroutine)
   │            ▼
   │   parse Anthropic request / SSE → normalize → redact → truncate
   │            ▼
   │   internal/capsule.Publisher: bounded queue, N workers sharded by sessionId
   │            │ POST {endpoint}/events/pre, /events/post (Bearer token)
   │            ▼
   │        agents.capsule.security
   └─ identity resolver: sandbox name → orch session (session.json under the sessions root)
```

## 5. Routing sandboxes to the proxy

### 5.1 The per-sandbox base URL

```
ANTHROPIC_BASE_URL=http://host.docker.internal:<port>/s/<sandbox>/<token>
token = base64url(HMAC-SHA256(key, sandbox))[:22]       // 128 bits
key   = 32 random bytes in ~/.workingman/llm-proxy/key (0600), created on first start
```

- The Anthropic SDK Claude Code uses keeps a base URL's path prefix
  (`<base>/v1/messages`). The proxy strips `/s/<sandbox>/<token>` and forwards
  the rest unchanged.
- The key is kept on disk so that URLs baked into existing sandboxes, through
  `sbx create -e` or the persistent env file, stay valid after a daemon
  restart. Deleting the key file invalidates every URL, and the next launch of
  each sandbox fixes it, because acp-wrapper passes `-e` on every exec.
- Sandbox names are RFC 1123 labels (`sbx.SanitizeName`), so they are safe in
  a URL path.
- A wrong or missing token gets **403** with an Anthropic-shaped error body
  (§7.4) and no upstream call.
- One shared helper, `llmproxy.SandboxBaseURL(listen, key, sandbox)`, builds the
  URL. It is the only implementation in Go. `sbx-create.sh` builds it with
  `openssl dgst -sha256 -hmac`, and a Go test compares the two outputs, the
  same pattern as the extra-CA script (docs/sandbox-custom-ca.md §3.4).

Why a path and not a header: Claude Code also honours
`ANTHROPIC_CUSTOM_HEADERS`, but a URL is a single env var that every path
already sets. Older bridges might also drop custom headers. If a later
harness forces it, a header (`x-workingman-sandbox` plus a token) can be
accepted as an alternative.

### 5.2 Network policy

Each sandbox gets `mcpgateway.PolicyRules("http://127.0.0.1:<port>")`, which
is `allow network host.docker.internal:<port>` and `localhost:<port>`. The
rules are applied wherever the MCP gateway rules are applied today, on create
and again on reuse. The rule to `llm.es.atko.services` and the global sbx
secret **stay in place**, because they are the fallback route (§5.4).

### 5.3 Every sandbox-creating path

| Path | Change (when the proxy is enabled) |
| --- | --- |
| acp-wrapper (planning, task, commit, review, wolf, workingman and Step-Up agents) | The runner computes the URL, since it knows the sandbox name, and passes `--llm-proxy-url <url>` (runner.go, next to `--extra-ca-certs`). acp-wrapper adds the policy rules (create and `reapplyPolicies`). `Run` resolves the route (§5.4) in place of plain `useGateway`. `execArgs` sends `-e ANTHROPIC_BASE_URL=<url>` for the proxy route, and `https://llm.es.atko.services` for the gateway route, as today. |
| `:session` (`ensureSessionSandbox`) | `sessionEnv` takes the resolved base URL in place of `useGateway bool`. The URL goes to both `sbx create` and `sbx run`, and the policy rules join `gwRules`. |
| Legacy terminal tab (`DefaultSandboxCreator` + `sbx exec -it`) | Add `SandboxSpec.LLMProxyURL`, apply the policy rules with the gateway rules, and add `-e ANTHROPIC_BASE_URL=<url>` together with `sbx.ClaudeEnv` to the `wrap` argv. This path gets no gateway at all today, so this also fixes that gap. |
| `sbx-create.sh` | `--llm-proxy-url URL` (default `$WORKINGMAN_LLM_PROXY_URL`, `""` means off) and `--llm-proxy-key FILE` (default `~/.workingman/llm-proxy/key`). When set, probe `<url>/healthz` from the host, compute the per-sandbox URL, add the policy rule, and use it in `CLAUDE_ENV` in place of the gateway URL. If the probe fails, warn and keep today's gateway logic. |
| Persistent env (`/etc/sandbox-persistent.sh`) | Optional, as `mcpgateway.PersistEnvArgs` does for `MCP_URL`. This lets a human's `claude` in a sandbox shell use the proxy too. |

Agents that run on the host (`WolfOnHost`) don't go through sbx and are out of
scope. They could use `http://127.0.0.1:7079/s/host/<token>` later.

### 5.4 Route resolution and fallback (acp-wrapper and `:session`)

```
proxy configured?
 ├─ no  → today's logic: gateway secret ? gateway : direct
 └─ yes → probe <url>/healthz from inside the sandbox (§11)
          ├─ 200      → route = proxy
          ├─ fails, gateway secret present and --llm-proxy-fallback=gateway (default)
          │            → route = gateway, WARN + audit llm_proxy_bypassed{sandbox, reason}
          └─ fails, otherwise → launch error naming the proxy, the policy rule and the daemon log
```

The proxy is observability, not enforcement, so falling back keeps agents
working (R3). The trade-off is that a bypassed session produces no events.
That gap shows up as `llm_proxy_bypassed` in the audit log and a counter in
the snapshot. An operator who wants every call to go through the proxy sets
`--llm-proxy-fallback=fail`, and can also remove the global sbx secret so that
sandboxes cannot reach the gateway directly.

## 6. The gateway credential

The proxy must authenticate to `llm.es.atko.services` itself (§3, A).

- `--llm-proxy-credential-ref` (env `WORKINGMAN_LLM_PROXY_CREDENTIAL_REF`)
  accepts:
  - `op://vault/item/field`, read once at daemon start with
    `onepassword.Read(ctx, client, ref)`. The client comes from
    `onepassword.New`, which uses the same service-account token lookup as
    `op-read` (`OP_SERVICE_ACCOUNT_TOKEN`, else the keychain item
    `workingman:service_account`). This is the default source. Store the same
    LiteLLM key that the sbx secret holds in a shared vault the service
    account can read, for example `op://workingman-okta/LLM gateway/credential`.
  - `env:NAME`: read from the daemon's environment, for tests and CI.
  - `file:PATH`: a file that must be mode 0600.
  - `passthrough`: keep the client's credential header (variant A′ only).
- `--llm-proxy-auth-header` is `authorization` (default, `Authorization:
  Bearer <key>`) or `x-api-key`. LiteLLM accepts both on `/v1/messages`. Which
  one the sbx secret rewrites today is UNKNOWN (A3), so the wiring task checks
  it with one `curl -v` through the proxy and the gateway.
- The proxy **removes** every incoming `Authorization`, `x-api-key` and
  `Proxy-Authorization` header before setting its own. Whatever placeholder
  sbx puts in the sandbox's Claude env never reaches upstream, and the real
  key never reaches the sandbox.
- The credential is never logged, put in argv, audited, written to the
  snapshot, or sent to Capsule. `audit.Redact` also covers it in error text
  (its `bearer` and `sk-` patterns).
- If the credential cannot be read at start, the daemon logs
  `llm_proxy_disabled{reason}` and runs **without** the proxy. Every launch
  then takes today's route, so a 1Password problem never stops the
  orchestrator. `start.sh`'s comment "op-read is the ONLY 1Password call" has
  to be updated.
- The key is reloaded on SIGHUP, or when an upstream 401 arrives, at most
  once a minute. Rotating the key in 1Password then takes effect without a
  restart.

## 7. Data path

### 7.1 Forwarding

- `httputil.ReverseProxy` with `Rewrite`. It strips the path prefix and sets
  the upstream scheme and host (`--llm-proxy-upstream`, default
  `https://` + `sbx.LLMGatewayHost`) and the `Host` header. Hop-by-hop
  headers are removed as usual. `X-Forwarded-*` headers are **not** added.
  Everything else passes through, including `anthropic-version`,
  `anthropic-beta`, `x-claude-code-session-id`, `user-agent` and
  `accept-encoding`.
- **`FlushInterval: -1`**: every write to the client is flushed at once, so SSE
  frames arrive as upstream sends them (R2).
- Transport: `http.Transport` with HTTP/2 to upstream, a keep-alive pool
  (`MaxIdleConnsPerHost` of 32), and `RootCAs` = system pool plus the
  `--extra-ca-certs` bundle (§11.2). No `ResponseHeaderTimeout`: a large
  non-streaming completion can take minutes before its first byte. The
  connection timeout is 10 s and the TLS handshake timeout 10 s.
- Server: `ReadHeaderTimeout` 10 s. No `ReadTimeout` or `WriteTimeout`, because
  streams are long. When the client disconnects, the request context is
  cancelled, which cancels the upstream request.
- Upstream statuses and bodies (401, 429, 500, 529 `overloaded_error`) pass
  through **verbatim**, including `retry-after`, so Claude Code's own retry
  logic behaves exactly as it does against the gateway.

### 7.2 Which calls produce events

| Method and path (after the prefix) | Events |
| --- | --- |
| `POST /v1/messages` | `pre` + `post` |
| `POST /v1/messages/count_tokens` | none (passthrough) |
| `GET /healthz` | answered by the proxy (§11.1), never forwarded |
| anything else (`/v1/models`, OpenAI-style paths) | none (passthrough) |

### 7.3 Teeing without latency

- **Request:** the body is wrapped in a reader that copies each chunk into a
  capture buffer while `ReverseProxy` streams it upstream. Nothing is read
  ahead and nothing waits. When upstream has the whole body (the reader
  returns EOF), the buffer goes to the parser goroutine, which builds and
  enqueues `pre`.
- **Response:** `ModifyResponse` wraps `resp.Body` the same way. Each chunk is
  copied into a capture ring, and a non-blocking send on a bounded channel
  hands it to that request's SSE parser goroutine. If the parser falls behind
  and the channel is full, capture stops for that response (`post` gets
  `truncated` in its internal metrics) and forwarding goes on regardless. The
  forwarding goroutine never waits on parsing.
- **Caps:** `--llm-proxy-capture-max` (default 32 MiB per request body, 8 MiB
  per response) and a global capture budget of 256 MiB. Past either cap, the
  event is metadata only (model, tokens, timings). Upstream always gets the
  whole body.
- `Content-Encoding: gzip` on a non-streaming JSON response is decoded in the
  parser. Any other encoding makes the event metadata only.

### 7.4 Errors the proxy itself returns

They use Anthropic's error envelope, so Claude Code reports and retries them
as it would a gateway error:

```json
{"type":"error","error":{"type":"api_error","message":"workingman llm-proxy: upstream llm.es.atko.services: dial tcp: i/o timeout"}}
```

| Case | Status | `error.type` |
| --- | --- | --- |
| Bad or missing sandbox token | 403 | `permission_error` |
| Upstream connection or TLS failure | 502 | `api_error` (Claude Code retries 5xx) |
| No credential loaded (only if started with `passthrough` off and the key vanished) | 503 | `api_error` |

## 8. Identity: mapping a call to Capsule

| Capsule field (LiteLLM dialect, research §2.1) | Value | Source |
| --- | --- | --- |
| `sessionId` | `x-claude-code-session-id`, else the `__session_<uuid>` suffix of `metadata.user_id` in the body, else `wm:<sandbox>` | Claude Code (research §2.4). The last fallback keeps a sandbox's calls grouped, unlike the plugin, which leaves the field out. |
| `requestId` and `X-Correlation-Id` | a UUIDv4 minted by the proxy per upstream call, the same for `pre`, `post` and the retry | G4 |
| `user` | Runner `GitEmail` (the host user) | daemon config |
| `caller.userEmail` | Runner `GitEmail` | daemon config |
| `caller.userAgent` | the client's `User-Agent` (e.g. `claude-cli/… (external, sdk-ts)`) | request |
| `caller.endUserId` | the sandbox name | URL path |
| `caller.projectAlias` | the orch work stream (project) name | resolver |
| `caller.keyAlias` | `workingman` | constant: the proxy's credential, never the key |
| `request.gatewayName` | `--capsule-gateway-name`, default `workingman@<hostname>` | config |
| `request.host` | the incoming `Host` (`host.docker.internal:7079`) | request |
| `request.headers` | `x-workingman-sandbox`, `x-workingman-session` (orch session id), `x-workingman-kind` (`task`, `commit`, `wolf`, …), `x-workingman-project`, `x-workingman-task` (task name) | resolver. These are synthesized by the proxy, not copied from the client, and pass the same credential-name filter as research §5. |

**Resolver.** `llmproxy.Resolver` is an interface,
`Resolve(sandbox string) Identity`. The daemon's implementation scans the
`session.json` files under the sessions root (`id`, `sandbox_name`, `kind`,
`project_path`, `task_path`), caches the result for 5 s, and rescans on a
miss. A `:session` sandbox (`session-<work-stream>`) gets its project from
the name. An `sbx-create.sh` sandbox, or any unknown one, gets only the
sandbox name. A miss is never an error.

Claude's session id is the key, not the orch session id. It is what
Capsule's own LiteLLM integration keys on, and a persistent wolf session can
hold several Claude conversations. The orch ids ride along in
`request.headers`, so Capsule-side filtering by task or sandbox still works.

## 9. Building the events

### 9.1 `events/pre` from an Anthropic `/v1/messages` request (research G9)

| Anthropic | Capsule `messages[]` |
| --- | --- |
| `system` (string or text blocks) | `{"role":"system","content": joined text}` |
| user `text` blocks | `{"role":"user","content": joined text}` |
| user `tool_result` blocks | one `{"role":"tool","toolCallId": tool_use_id,"content": flattened text}` each, in order. `is_error` is shown as an `[error] ` prefix. |
| assistant `text` blocks | `{"role":"assistant","content": joined text}` |
| assistant `tool_use` blocks | added to that message's `toolCalls: [{name, id, arguments: input}]` |
| `thinking` and `redacted_thinking` | dropped (opaque signatures, no policy value) |
| `image`, `document` | `[image]`, `[document: <title or media type>]` |

`model` is the request's `model`. `stream` and `tools` are not sent: the
dialect has no field for them (research §2.1), and NestJS DTOs may reject
unknown keys (assumption A4).

### 9.2 `events/post` from the response

- **Streaming:** the parser follows `message_start` (`model`, `usage`),
  `content_block_start`/`delta`/`stop` (text deltas joined, `input_json_delta`
  for tool input), `message_delta` (`stop_reason`, `usage.output_tokens`),
  `message_stop`, and `error`.
- **JSON:** the same fields from the body.
- `answer`: the joined text blocks. The model's `tool_use` blocks have no
  field in `post`. Capsule sees them as `toolCalls` in the next turn's `pre`,
  which is exactly how the LiteLLM plugin behaves (research §2.1).
- `promptTokens` = `input_tokens + cache_creation_input_tokens +
  cache_read_input_tokens`. `completionTokens` = `output_tokens`.
  `totalTokens` is their sum.
- `provider` is `anthropic`. `providerModel` is the response `model`.
  `durationMs` runs from the request's arrival to the end of the stream.
- `success` is false for a non-2xx status, an SSE `error` event, or a stream
  that ended without `message_stop`. `errorCode` is the upstream
  `error.type`, else `http_<status>`, else `client_cancelled` or
  `upstream_reset`. `errorMessage` is truncated to 1 KiB.
- `costUsd` is not sent. The LiteLLM `x-litellm-response-cost` response
  header could fill it later.

### 9.3 Redaction and truncation

Applied in this order, in the parser goroutine:

1. **Content mode** `--capsule-content` is `full` (default), which sends
   message text as above, or `metadata`, which sends every `content` and
   `answer` as `""`. `metadata` still keeps roles, tool names, `toolCallId`s,
   tokens and timings. `metadata` is for deployments where conversation text
   must not leave the laptop. Capsule's judging is then limited to tool names.
2. **Secret masking** `--capsule-redact` is `on` (default) or `off`. It runs
   `audit.Redact` (internal/audit/redact.go: PEM keys, `name=value`
   credentials, bearer and basic auth, URL userinfo, `ghp_`, `sk-`, `xox?-`,
   AWS, Google and JWT shapes) over every `content`, `answer`, tool-call
   `arguments` string value and `errorMessage`. It masks values and keeps the
   surrounding text, so Capsule still sees, for example, that a tool printed
   an env file.
3. **Truncation** (research G5): each `content` or `result` string is capped
   at `--capsule-max-content` (default 256 KiB), with a `…[truncated N
   bytes]` marker. A whole event is capped at 4 MiB: whole messages are
   dropped from the middle of the conversation (the system prompt, the first
   user message and the last 8 messages are always kept), with one
   `{"role":"system","content":"[workingman: N messages elided]"}` in their
   place.
4. Headers are never copied from the client, so `Authorization` and
   `x-api-key` cannot reach Capsule (research §7.1).

## 10. Publishing to Capsule (`internal/capsule`)

- **Client:** `POST {endpoint}{/events/pre|/events/post}` with
  `Authorization: Bearer <token>`, `Content-Type: application/json` and
  `X-Correlation-Id: <requestId>` (research §1). `/v1/litellm/hooks` is
  appended when the endpoint lacks it, as the plugin does. The endpoint is
  never hardcoded (G1).
- **Queue:** `--capsule-queue` (default 2048 events) spread over
  `--capsule-workers` (default 4) FIFO shards. The shard is chosen by
  `hash(sessionId) % workers`, so a session's events go out in order (`pre`
  before its `post`), which matters because Capsule timestamps events on
  arrival (research §2.5). Shards share nothing, so one slow session holds up
  only its own shard.
- **Enqueue never blocks.** A full shard drops the new event and counts it in
  `capsule_dropped_total{reason="queue_full"}`. Dropping a `pre` also marks its
  `requestId`, so the matching `post` is dropped as well and Capsule never
  gets an orphan.
- **Per-event timeout** `--capsule-timeout`, default 10 s. The proxy does not
  wait for verdicts (observe-only), so this only bounds a worker.
- **Retry:** at most **one** retry (G4), after 1 s ± 20 % (or `Retry-After`,
  capped at 10 s), on a network error, 429 or 5xx. A 4xx other than 429 is
  not retried: it is logged once per status per minute with the response
  body, which helps fix schema mismatches such as A4. Retries reuse the
  `requestId` and `X-Correlation-Id`.
- **Circuit breaker:** after 20 consecutive failures, publishing pauses for
  30 s. Events are dropped and counted, and an audit `capsule_unavailable`
  event is written once per open. One probe event closes it again. During a
  long outage the daemon only counts.
- **"Batching":** Capsule has no batch endpoint (research G3), so "batched"
  here means the queue plus workers, one event per POST. If a batch endpoint
  appears, it goes in the client and the rest stays the same.
- **Verdicts:** the `events/pre` response is parsed (`decision`, `reason`;
  research §3). A `deny` is **not enforced**. It is written to the audit log
  as `capsule_llm_deny{sandbox, session, request_id, reason}` and counted, so
  the wolf and the workingman agent can see it. Enforcement (holding the
  request until the verdict arrives, for up to 20 s per call) contradicts R2
  and R3, so it is left as a future `--capsule-enforce` mode and not designed
  here.
- **Shutdown:** on daemon stop, the proxy stops accepting, in-flight requests
  get `--llm-proxy-drain` (default 20 s) to finish, and then the queue gets
  5 s to flush. Whatever is left is dropped and counted. Events are not
  persisted, so a crash loses at most the queue.

## 11. TLS and reachability preflights

### 11.1 In-sandbox preflight (`llmTLSPreflight`)

`llmURL()` returns the resolved route's URL. For the proxy route, the probe
targets `<url>/healthz` and checks the HTTP status. The URL is plain HTTP, so
no certificate is involved. This removes the "Self-signed certificate
detected" failure class for proxied sandboxes completely.

```sh
curl -sS -o /dev/null -w '%{http_code}' --max-time 10 "$1/healthz"; echo; echo "curl=$?"
```

The proxy answers `GET /s/<sandbox>/<token>/healthz` with 200
`{"ok":true,"upstream":"ok|degraded"}`, after checking the token, so the
probe tests the URL, the policy rule and the token together. Outcomes:

| Result | Meaning | Action |
| --- | --- | --- |
| `curl=0`, 200 | proxy reachable | route = proxy |
| `curl=0`, 403 | bad token (stale key) | fall back (§5.4), WARN `llm proxy token rejected` |
| `curl=7` / `56`, or an sbx 403 policy body | port not allowed or daemon down | fall back, WARN naming the policy rule and `orch` |
| `curl=28` | timeout | fall back, WARN |

After a fallback, the existing TLS probe runs against the gateway URL as it
does today, with today's hints. The probe stays `curl` with a trailing
`curl=<n>` line, so `probeStatus` is reused. `llmTLSHint` gets a proxy branch.

### 11.2 Host-side upstream preflight (new, at daemon start)

The proxy's TLS to `llm.es.atko.services` and `agents.capsule.security` now
starts on the host and passes through the laptop's VPN inspection. Go on
macOS verifies chains with the system keychain, which holds the corporate
root. The transport still adds the `--extra-ca-certs` bundle
(`sbx.LoadExtraCA`) to its `RootCAs`, so the CA workingman already validates
for sandboxes also covers the proxy, and the host still works when the root
is missing from the keychain.

At start and every 60 s, the daemon sends `GET <upstream>/health/readiness`
(research §0: LiteLLM answers it without auth):

- A certificate error is logged as `llm_proxy_upstream_tls{error, hint}`, with
  the same hint text as `gitTLSHint` (export the corporate root, set
  `--extra-ca-certs`). The healthz `upstream` field becomes `degraded`. The
  proxy keeps running: a temporary VPN glitch must not turn into a launch
  failure, and requests still return a 502 that Claude Code retries.
- Any other failure only updates the snapshot.

`check-ca.sh` gains a host-side `curl https://llm.es.atko.services/health/readiness`
using the same bundle.

## 12. Configuration

Daemon flags in `cmd/orch` follow the existing pattern: each flag defaults to
its env var. The launchd plist passes them through `service.Config.ExtraArgs`,
and `start.sh` prints them in its status line.

| Flag | Env | Default | Meaning |
| --- | --- | --- | --- |
| `--llm-proxy` | `WORKINGMAN_LLM_PROXY=1` | off | enable the proxy |
| `--llm-proxy-listen` | `WORKINGMAN_LLM_PROXY_LISTEN` | `127.0.0.1:7079` | loopback only. A non-loopback address is refused, as `--api-listen` refuses one. |
| `--llm-proxy-upstream` | `WORKINGMAN_LLM_PROXY_UPSTREAM` | `https://llm.es.atko.services` | |
| `--llm-proxy-credential-ref` | `WORKINGMAN_LLM_PROXY_CREDENTIAL_REF` | — (required when enabled) | `op://…`, `env:NAME`, `file:PATH` or `passthrough` (§6) |
| `--llm-proxy-auth-header` | `WORKINGMAN_LLM_PROXY_AUTH_HEADER` | `authorization` | or `x-api-key` |
| `--llm-proxy-fallback` | `WORKINGMAN_LLM_PROXY_FALLBACK` | `gateway` | or `fail` (§5.4) |
| `--llm-proxy-key` | — | `~/.workingman/llm-proxy/key` | HMAC key file |
| `--llm-proxy-drain` | — | `20s` | |
| `--llm-proxy-capture-max` | — | `32MiB` | per request body. The response cap is a quarter of it. |
| `--capsule-endpoint` | `WORKINGMAN_CAPSULE_ENDPOINT` | `""` | empty means the proxy forwards but publishes nothing |
| `--capsule-token-ref` | `WORKINGMAN_CAPSULE_TOKEN_REF` | — | `op://…`, `env:NAME` or `file:PATH`. The portal's LiteLLM-integration JWT (research §1, G8). |
| `--capsule-gateway-name` | `WORKINGMAN_CAPSULE_GATEWAY_NAME` | `workingman@<hostname>` | |
| `--capsule-content` | `WORKINGMAN_CAPSULE_CONTENT` | `full` | or `metadata` |
| `--capsule-redact` | `WORKINGMAN_CAPSULE_REDACT` | `on` | |
| `--capsule-max-content` | — | `256KiB` | |
| `--capsule-queue` / `--capsule-workers` / `--capsule-timeout` | — | `2048` / `4` / `10s` | |

acp-wrapper gets one new flag, `--llm-proxy-url <per-sandbox URL>`, plus
`--llm-proxy-fallback`. When the runner has no proxy, it passes neither, so
the argv is byte-identical to today's (R6). Everything else is daemon-side.
`sbx-create.sh` gets `--llm-proxy-url` and `--llm-proxy-key` (§5.3).

If `--capsule-endpoint` is set without `--llm-proxy`, the daemon warns and
ignores it. If the token can't be read, publishing is disabled
(`capsule_disabled{reason}`) and the proxy still forwards.

## 13. Observability

- **Audit log** (every value goes through `audit.Redact`):
  - `llm_proxy_started{listen, upstream, credential_ref, capsule_endpoint_host, content, redact}`.
    `credential_ref` is the ref, never the value.
  - `llm_proxy_disabled{reason}`, `capsule_disabled{reason}`
  - `llm_proxy_upstream_tls{error, hint}`, `capsule_unavailable{error}`
    (once per breaker open)
  - `llm_proxy_bypassed{sandbox, reason}` (from acp-wrapper and runner)
  - `capsule_llm_deny{sandbox, session, request_id, reason}`
- **acp-wrapper.log:** `LLM route: proxy|gateway|direct (<url without token>)`
  replaces `LLM gateway <host>: <bool>`. session.json gains an optional
  `llm_route` field, so the TUI and snapshot can show it.
- **State snapshot** (docs/state-snapshot.md) gains a top-level `llm_proxy`
  object:
  - `enabled`, `listen`, `upstream`, `upstream_status`
  - `capsule: {enabled, endpoint_host, breaker}`
  - counters `requests_total`, `requests_by_status`, `events_sent_total`,
    `events_failed_total`, `dropped_total{reason}`, `queue_depth`,
    `capture_truncated_total`, `bypassed_sessions`

  These are all cheap atomics, read by the snapshot ticker.

## 14. Failure modes

| # | Failure | Effect on the LLM call | Effect on events | Signal |
| --- | --- | --- | --- | --- |
| F1 | Capsule down, slow, 5xx or 429 | none | one retry, then dropped; breaker opens | `events_failed_total`, `capsule_unavailable` |
| F2 | Capsule rejects the schema (400 or 422) | none | dropped, no retry | rate-limited log with the response body |
| F3 | Capsule token missing or invalid (401) | none | publishing breaker open | `capsule_disabled` or `capsule_unavailable` |
| F4 | Queue full (burst, Capsule slow) | none | newest dropped (pairs kept together) | `dropped_total{queue_full}` |
| F5 | Parser behind, or capture cap reached | none | metadata-only `pre`/`post` | `capture_truncated_total` |
| F6 | Daemon restart or crash | in-flight streams break (drained up to 20 s on a clean stop). New calls get connection refused until the port is bound again; Claude Code retries connection errors with backoff. | queue lost | daemon logs |
| F7 | Daemon down at sandbox launch | none: falls back to the gateway (`--llm-proxy-fallback=gateway`) | none for that session | `llm_proxy_bypassed` |
| F8 | Gateway credential unreadable at start | none: the proxy is off and today's routes are used | none | `llm_proxy_disabled` |
| F9 | Credential revoked or rotated | upstream 401 passed through. Reloaded at most once a minute. | `post` success=false | `requests_by_status{401}` |
| F10 | Upstream down or TLS broken on the host | 502, which Claude Code retries; same outcome as the gateway being down | `post` success=false | `llm_proxy_upstream_tls`, `upstream_status` |
| F11 | Stale HMAC key (key file deleted) | launch falls back; the next exec gets a fresh URL | none until relaunch | `llm proxy token rejected` |
| F12 | sbx buffers plain-HTTP SSE to the host (A5) | latency regression | none | the wiring task measures time-to-first-token (§15) |
| F13 | Port 7079 already taken | the proxy can't listen, so it is off | none | `llm_proxy_disabled{reason="listen: …"}` |

## 15. Security

- **New secret holder.** The daemon now holds the LiteLLM key in memory. It
  never enters a sandbox or the disk (unless `file:`), and never appears in
  argv or logs. This is the same exposure the private ssh-agent's signing key
  already has.
- **Who can use the credential.** The listener is on loopback. Sandboxes reach
  it only through an explicit sbx allow rule, and each request needs a valid
  HMAC token. Another sandbox cannot pose as a sandbox without knowing that
  sandbox's token. A same-user host process could read the key file, but such
  a process could already read `~/.workingman` and the 1Password token.
- **Capsule gets conversation content** in `full` mode, which is the point of
  the integration, but it should be stated in setup.md, together with the
  `metadata` mode and the default secret masking.
- **The proxy does not enforce.** A sandbox can still reach
  `llm.es.atko.services` directly while the global sbx secret and its policy
  exist. That route is kept on purpose for fallback. Removing it is the
  operator's choice (§5.4).

## 16. Assumptions to check (wiring task)

| # | Assumption | How to check | If wrong |
| --- | --- | --- | --- |
| A1 | sbx secret values can't be read back | `sbx secret --help` / `ls --json` | if they can, offer `--llm-proxy-credential-ref sbx:` |
| A2 | sbx injects secrets only for TLS-intercepted hosts (variant A′) | `sbx secret set` targeting `host.docker.internal`, then the proxy logs which `Authorization` it receives | if it injects, document `passthrough` as the preferred mode |
| A3 | which header the gateway secret rewrites | `curl -v` from a sandbox to the gateway and to the proxy | flip the `--llm-proxy-auth-header` default |
| A4 | Capsule's DTOs accept the documented fields only | first 4xx body (F2) | adjust in `internal/capsule` |
| A5 | sbx streams plain-HTTP SSE to the host without buffering | time-to-first-token of the same prompt through the gateway and through the proxy, in a test sandbox | if it buffers, use a header-based identity with the gateway URL unchanged, and revisit option B |
| A6 | the Anthropic SDK keeps the base-URL path prefix | the proxy logs the incoming path | carry identity in `ANTHROPIC_CUSTOM_HEADERS` instead |

Results so far (`llm-proxy-sandbox-wiring`). The wiring task ran in a
sandbox without an `sbx` binary or a route to `llm.es.atko.services`, so none
of A1–A6 could be checked live there. They are open, and each one is
designed to fail safe:

| # | Status | What protects a launch meanwhile |
| --- | --- | --- |
| A1 | open (`sbx secret --help` lists no read command, per the research notes) | the credential comes from 1Password, `env:` or `file:` |
| A2 | open | `passthrough` is implemented; the default sets the proxy's own credential |
| A3 | open | `--llm-proxy-auth-header` flips it without a rebuild |
| A4 | open | F2: 4xx bodies are logged once per status per minute |
| A5 | open | every launch probes `/healthz` through sbx; if streaming turns out to be buffered, `--llm-proxy` can simply stay off |
| A6 | open | a wrong prefix shows as 403 `missing or invalid sandbox token` in the proxy and `token_rejected_total` in the snapshot, and the in-sandbox probe already covers the prefix: `/s/<sandbox>/<token>/healthz` must answer 200 for the proxy route to be chosen |

To check them on a laptop: start orch with `--llm-proxy`, open a `:session`,
and in it run `curl -v $ANTHROPIC_BASE_URL/v1/models` (A3, A6: the proxy's
`requests_by_status` moves, and a 200 proves the prefix survives), then
compare the time-to-first-token of the same prompt with
`ANTHROPIC_BASE_URL=https://llm.es.atko.services` (A5).

## 17. Implementation outline

### `llm-proxy-impl` (packages only, nothing wired)

- `internal/llmproxy` (Role: daemon, with `doc.go`): `Config`, `Server`
  (`New`, `ListenAndServe`, `Shutdown`), `SandboxBaseURL`, `TokenFor` and
  `VerifyToken`, `Resolver` and `Identity`, the Anthropic request and SSE
  parser, normalization, redaction and truncation, and the upstream health
  check.
- `internal/capsule` (Role: daemon, with `doc.go`): LiteLLM-dialect types
  (`PreEvent`, `PostEvent`, `Caller`, `RequestContext`), `Client` (the POST,
  the verdict parse, the one retry) and `Publisher` (shards, drop accounting,
  pair dropping, breaker, `Close(ctx)`).
- Regenerate `docs/packages.md` (`task docs`).
- Tests:
  - an `httptest` upstream that streams SSE with deliberate gaps, asserting
    each frame reaches the client before the next is sent (no buffering);
  - a JSON response and a gzip response;
  - upstream 429, 529 and a connection reset, checking pass-through and the
    `post` error codes;
  - client cancel;
  - token accept and reject, and auth header stripping and setting;
  - capture caps and parser backpressure;
  - a fake Capsule server: order per session, one retry, drop on full queue
    with pairs kept together, breaker, a 4xx with no retry, `deny` audited
    and not enforced;
  - redaction fixtures and truncation and elision;
  - **a Capsule outage never changes an LLM response's bytes or timing**.

### `llm-proxy-sandbox-wiring`

- `cmd/orch` flags (§12):
  - start and stop the proxy with the daemon, credential through
    `internal/onepassword`, resolver over the session store;
  - snapshot and audit (§13);
  - `service install` passthrough, `start.sh` status line.
- `internal/runner`:
  - `--llm-proxy-url` for acp-wrapper, computed per sandbox;
  - `sessionEnv` taking a base URL;
  - the legacy tab's `wrap`, plus `SandboxSpec.LLMProxyURL`;
  - the policy rules on every path, on create and reuse.
- `internal/acpwrapper`: route resolution and fallback (§5.4), `llmURL` and
  the preflight (§11.1), `execArgs`, session.json `llm_route`.
- `sbx-create.sh` (§5.3) and a Go test for its HMAC.
- Check A1–A6 and record the results in this doc.
- Update README.md ("LLM gateway" section), setup.md and docs/packages.md.
- With the proxy off, every existing argv golden test stays byte-identical.

## 18. As wired (`llm-proxy-sandbox-wiring`)

What the wiring task built, and where it differs from the outline above:

- **Daemon** (`cmd/orch/llmproxy.go`): `registerLLMProxyFlags` adds every
  §12 flag, each defaulting to its env var. `startLLMProxy` runs before the
  Runner is built. It parses the flags, loads or creates the key, builds the
  credential loader (`op://` through `onepassword.New(ctx).Secrets()`, built
  only when a ref needs it), optionally the Capsule client and publisher,
  binds the port and serves. Any failure is audited as `llm_proxy_disabled`
  (or `capsule_disabled`) and the daemon runs on with today's routes. The
  proxy stops after the daemon loop (`--llm-proxy-drain`, then 5 s for the
  queue). SIGHUP reloads the credential (`llm_proxy_credential_reloaded`, or
  `…_reload_failed`). `daemon_start` gains `llm_proxy=<listen|disabled|off>`.
- **`orch service install`** writes `WORKINGMAN_LLM_PROXY=1`,
  `WORKINGMAN_LLM_PROXY_*` and `WORKINGMAN_CAPSULE_*` from the installing
  shell into the plist as flags, because launchd passes no environment. A
  flag given after `--` wins. **`start.sh`** exports `WORKINGMAN_LLM_PROXY_URL`
  for `sbx-create.sh` and prints `llm-proxy=…` in its status line.
- **Runner** (`internal/runner/llmproxy.go`): `Runner.LLMProxy`
  (`LLMProxyConfig{Listen, Key, Fallback, OnBypass}`) is the zero value when
  the proxy is off, so every argv is unchanged (tests compare the argv with
  the proxy on against the argv with it off).
  - ACP: `--llm-proxy-url` (plus `--llm-proxy-fallback` only when it is
    `fail`), next to `--extra-ca-certs`.
  - `:session`: the proxy's rules join the gateway rules. `sbx create` gets
    the proxy URL, and after the in-sandbox probe `sbx run` gets the proxy
    URL or, if the probe failed, the gateway URL. `sessionEnv` now takes a
    base URL.
  - Legacy tab: `SandboxSpec.LLMProxyURL` adds the rules on create and reuse.
    After the probe, the `sbx exec -it` argv gets `ANTHROPIC_BASE_URL` and
    `sbx.ClaudeEnv`. When the proxy does not answer, the tab falls back to
    what it had before (no LLM env at all), not to the gateway.
- **acp-wrapper** (`internal/acpwrapper/llmroute.go`): `resolveLLMRoute`
  implements §5.4 and replaces the bare `useGateway` check in `Run`. Without
  a proxy it makes the same single `sbx secret ls` and fails the same way.
  The proxy's rules are applied on create and in `reapplyPolicies`.
  `llmTLSPreflight` skips the TLS probe on the proxy route (§11.1: the
  in-sandbox `/healthz` probe has already run). After a fallback it probes
  the gateway, and the hint says the proxy was bypassed. session.json gains
  `llm_route` and `llm_proxy_bypassed`, and acp-wrapper.log says
  `LLM route: proxy|gateway|direct (<url, token redacted>)`.
- **`sbx` helpers** (`internal/sbx/llmproxy.go`): `LLMProxyPolicyRules`,
  `ProbeLLMProxy` (`LLMProxyProbeScript`: body, status code and `curl=<n>`),
  `RedactLLMProxyURL` and `ParseLLMProxyFallback`. A probe that cannot run
  (no curl, `sbx exec` failed) keeps the proxy route, as the TLS preflight
  treats those cases.
- **Bypass accounting**: the runner audits its own `llm_proxy_bypassed`.
  acp-wrapper is a separate process, so the daemon scans session.json every
  5 s for records updated since it started that carry `llm_proxy_bypassed`.
  It audits each one once (`llm_proxy_bypassed{sandbox, session, reason}`)
  and counts it as `bypassed_sessions`.
- **Snapshot**: a top-level `llm_proxy` object (`daemon.LLMProxySnapshot`,
  docs/state-snapshot.md), and `acp.llm_route` / `acp.llm_proxy_bypassed`
  on each ACP session.
- **`sbx-create.sh`**: `--llm-proxy-url` / `--llm-proxy-key`, a host-side
  `/healthz` probe, and the token from `openssl dgst -sha256 -mac HMAC
  -macopt hexkey:…`. The key travels as hex, so key bytes such as NUL or a
  newline survive. `TestSbxCreateTokenMatchesTokenFor` compares the result
  with `TokenFor`.
- **`check-ca.sh`** also runs `curl --cacert <pem>
  https://llm.es.atko.services/health/readiness` from the host
  (informational).
- **Not done:** the optional persistent-env write of `ANTHROPIC_BASE_URL`
  (§5.3, last row), so a human's `claude` in a plain sandbox shell still
  uses the sandbox's create-time env.
