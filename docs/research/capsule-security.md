# Capsule Security: API reference for the gateway integrations

Research date: 2026-12-03. This is the shared reference for every task in the
`capsule-security` project: the LLM forward proxy in `workingman` and the
MCP decision engine and auto-setup in `standalone-codemode`.

## 0. How this was researched, and what was blocked

**The documentation site could not be read.** Every Capsule-owned host
returned the sandbox firewall's `403 Approval required for <host>:443`
response, which means an approval is pending on the host:

| Host | Result |
| --- | --- |
| `docs.capsulesecurity.io` | 403 `Approval required` |
| `capsulesecurity.io`, `www.capsulesecurity.io` | 403 `Approval required` |
| `agents.capsule.security` (the hooks API host, see §1) | 403 `Approval required` |
| `capsule.security`, `app.capsule.security`, `docs.capsule.security` | 403 `Approval required` |
| `capsulesecurity.mintlify.app`, `capsulesecurity.mintlify.dev` | 403 `Approval required` (checked as possible docs mirrors) |

To unblock them, run this on the host (sandbox `capsule-security-capsule-api-research`):

```bash
sbx policy approval ls
sbx policy approval inspect <approval-id>
sbx policy approval respond <approval-id> --option <option-id>
```

**What this doc is grounded in instead:** Capsule's own published
client plugins on PyPI. These are Capsule-authored code: their PyPI metadata
gives `https://github.com/capsulesecurity` as the homepage and
`docs.capsulesecurity.io/guides/*` as the documentation. Their wire types
are described as mirroring the server's DTOs ("Keys are camelCase to match
the NestJS DTOs on the receiving end"). That makes them a reliable primary
source for the API surface, even though they are not the docs.

| Source | Version | Package page | Docs URL from the package metadata (not readable here) |
| --- | --- | --- | --- |
| `capsule-litellm` (`capsule_litellm_plugin`) | 0.1.11 | <https://pypi.org/project/capsule-litellm/> | <https://docs.capsulesecurity.io/guides/litellm> |
| `capsule-hermes` | 0.5.0 | <https://pypi.org/project/capsule-hermes/> | <https://docs.capsulesecurity.io/guides/hermes> |
| `capsule-strands` | 0.1.0 | <https://pypi.org/project/capsule-strands/> | <https://docs.capsulesecurity.io/guides/strands> |
| `capsulesecurity/clawguard` | 0.1.5 | <https://github.com/capsulesecurity/clawguard> | — (local LLM-as-judge for OpenClaw; makes **no** Capsule API calls, so it is not used here) |

Citation keys used below:

- **[LL-README]** `capsule-litellm` 0.1.11 `README.md`
- **[LL-types]** `src/capsule_litellm_plugin/types.py`
- **[LL-transport]** `src/capsule_litellm_plugin/transport.py`
- **[LL-callback]** `src/capsule_litellm_plugin/callback.py`
- **[LL-config]** `src/capsule_litellm_plugin/config.py`
- **[LL-fake]** `tests/fake_capsule.py` (Capsule's test stand-in for the hooks API)
- **[LL-sessions]** `tests/test_sessions.py`, **[LL-mcp]** `tests/test_mcp.py`
- **[HM-README]**, **[HM-init]**, **[HM-types]**, **[HM-normalize]**, **[HM-transport]**, **[HM-config]**: `capsule-hermes` 0.5.0 files of the same names
- **[ST-README]**, **[ST-plugin]**, **[ST-transport]**, **[ST-config]**: `capsule-strands` 0.1.0 files of the same names

All are in the sdists linked from the PyPI pages above (for example
`https://files.pythonhosted.org/packages/f2/4c/1ee40a86c9ada95acf9773b38e085f366789e7380a04b909a31ae2b0f31f/capsule_litellm-0.1.11.tar.gz`).

**When the docs host is approved, someone should check every UNKNOWN in §6
against <https://docs.capsulesecurity.io/> and update this file.**

### A finding that changes the workingman design

`llm.es.atko.services` is itself a **LiteLLM proxy**: its `/openapi.json`
reports `"title": "LiteLLM API"`, `"version": "1.105.1"` (Enterprise
Edition), and `/health/readiness` answers `{"status":"healthy","db":"connected"}`
(checked 2026-12-03). Capsule ships a first-party LiteLLM plugin that
requires LiteLLM ≥ 1.100, and ≥ 1.104 for MCP result replacement
[LL-README][LL-mcp]. 1.105.1 meets both. See §7.1.

---

## 1. Authentication, base URLs, regions

- **One integration, one endpoint and token.** You install an integration
  in the Capsule portal under **Integrations → LiteLLM / Hermes / Strands
  Agents**, and the portal issues an `endpoint` and a `token` for it
  [LL-README][HM-README][ST-README].
- **The token is a JWT scoped to a tenant and environment.** Treat it as a
  secret [LL-README][ST-README].
- **How it is passed:** `Authorization: Bearer <token>` on every request,
  plus `Content-Type: application/json` and an `X-Correlation-Id: <uuid>`
  header [LL-transport][HM-transport][ST-transport]. The LiteLLM plugin
  sets `X-Correlation-Id` to the LiteLLM call id (`requestId`). Hermes and
  Strands use a fresh UUID4 for each request.
- **Base host:** `https://agents.capsule.security`. Every documented
  example uses it [LL-README][HM-README][ST-README].
- **Path per integration:**

  | Integration | Endpoint base | Events |
  | --- | --- | --- |
  | LiteLLM | `https://agents.capsule.security/v1/litellm/hooks` | `POST {base}/events/pre`, `/events/post`, `/events/mcp/pre`, `/events/mcp/post`, `/events/mcp/tools` [LL-transport] |
  | Hermes | `https://agents.capsule.security/v1/hermes/hooks/events` | a single `POST`, with the event type inside the body [HM-transport] |
  | Strands | `https://agents.capsule.security/v1/strands/hooks/events` | a single `POST`, with the event type inside the body [ST-README][ST-transport] |

  The LiteLLM transport appends `/v1/litellm/hooks` when the configured
  endpoint lacks it [LL-transport]. Hermes does the same with
  `/v1/hermes/hooks/events` [HM-transport]. Strands posts to the endpoint
  exactly as configured [ST-transport].
- **Server name:** the plugins call the backend "the Capsule
  `agentsecurity` service" [LL-README][HM-README], built on NestJS
  [LL-types].
- **Regions:** UNKNOWN (see §6, G1).

## 2. Event ingestion ("webhook" events)

Capsule's ingestion is **push, not webhook subscription**. The integration
POSTs one JSON event per HTTP request to the hooks endpoint. Capsule
records it and, for blocking events, returns a verdict in the response. No
source shows Capsule calling out to a customer-registered webhook URL
(see §6, G6).

There are **three wire dialects**, one per integration. All three share the
same auth and the same fail-open/fail-closed client semantics.

### 2.1 LiteLLM dialect (best fit for an LLM proxy and an MCP gateway)

Keys are camelCase. Optional fields are left out when empty, not sent as
null [LL-types].

**Shared optional sub-objects** [LL-types]:

```jsonc
"caller": {               // who the gateway authenticated the call as; never the key itself
  "keyHash": "…", "keyAlias": "…", "keyName": "…",
  "teamId": "…", "teamAlias": "…", "orgId": "…", "orgAlias": "…",
  "projectAlias": "…", "userId": "…", "userEmail": "…",
  "endUserId": "…", "userAgent": "…"
},
"request": {              // where the call came in
  "gatewayName": "prod-KR",          // operator-chosen gateway name (CAPSULE_LITELLM_GATEWAY_NAME)
  "host": "…",                        // first X-Forwarded-Host, else Host [LL-callback _request_context]
  "requesterIp": "…",
  "requestId": "…",                  // the client's X-Request-Id
  "headers": { "x-foo": "…" }        // only operator-allowlisted headers; credential-looking names are never sent [LL-config]
}
```

**`POST /v1/litellm/hooks/events/pre`: LLM request (blocking)**
[LL-types `LiteLlmPreHookInput`]

```jsonc
{
  "requestId": "litellm-call-id",          // required
  "model": "claude-sonnet-…",              // required
  "messages": [                            // the whole conversation as sent upstream
    {"role": "system", "content": "…"},
    {"role": "user", "content": "…"},
    {"role": "assistant", "content": "…",
     "toolCalls": [{"name": "read_file", "id": "toolu_…", "arguments": {"path": "…"}}]},
    {"role": "tool", "content": "…tool result text…", "toolCallId": "toolu_…"}
  ],
  "user": "…",                             // optional (OpenAI `user` field)
  "sessionId": "…",                        // optional, see 2.4
  "caller": {…}, "request": {…}            // optional
}
```

`content` is always a flattened **string**: multi-part content is
flattened to text [LL-callback `_flatten_content`]. The plugin sends the
model's tool calls and the client's tool results, so Capsule "judges each
new tool result as well as each new user message" [LL-README].
`arguments` is an object, or a string when it can't be parsed as JSON
[LL-types `LiteLlmToolCall`].

**`POST …/events/post`: LLM response or failure (observation)**
[LL-types `LiteLlmPostHookInput`]

```jsonc
{
  "requestId": "…", "model": "…",          // required, same requestId as the pre event
  "durationMs": 1234, "success": true,     // required
  "promptTokens": 10, "completionTokens": 20, "totalTokens": 30,
  "answer": "assistant text",              // on success, including the joined streaming response
  "errorCode": "RateLimitError", "errorMessage": "…",   // on failure
  "provider": "anthropic", "providerModel": "…", "costUsd": 0.0012,
  "sessionId": "…", "caller": {…}, "request": {…}
}
```

Pre and post events are paired by `requestId`. The test suite asserts
that the post event carries the same `sessionId` as its pre event
[LL-sessions]. A request that Capsule blocked at pre is **not** reported
again as a failed post [LL-callback `async_log_failure_event`].

**`POST …/events/mcp/pre`: MCP tool call, before it runs (blocking)**
[LL-types `LiteLlmMcpPreHookInput`]

```jsonc
{ "requestId": "…", "serverName": "acme_files", "toolName": "get_weather",
  "arguments": {"city": "Paris"}, "sessionId": "…", "caller": {…}, "request": {…} }
```

This is the exact body the test suite expects for a tool call, apart from
`requestId` and `caller` [LL-mcp `test_rest_tool_call_sends_mcp_pre_and_post`].
`arguments` must be an object.

**`POST …/events/mcp/post`: MCP tool result (blocking: Capsule can withhold the result)**
[LL-types `LiteLlmMcpPostHookInput`]

```jsonc
{ "requestId": "…", "serverName": "…", "toolName": "…",
  "durationMs": 42, "success": true,
  "arguments": {…}, "result": "tool output flattened to text",
  "errorCode": "…", "errorMessage": "…",
  "sessionId": "…", "caller": {…}, "request": {…} }
```

When the verdict is deny, the plugin replaces the tool result with the
text `Blocked by Capsule policy: <reason>` [LL-callback `async_post_mcp_tool_call_hook`].

**`POST …/events/mcp/tools`: tool inventory (observation)**
[LL-types `LiteLlmMcpToolsHookInput`]

```jsonc
{ "requestId": "…", "serverName": "acme_files",
  "tools": [{"name": "get_weather", "description": "…", "inputSchema": {…JSON Schema…}}],
  "sessionId": "…" }
```

The plugin sends **one event per MCP server** whenever a client lists tools
on the gateway's `/mcp` endpoint [LL-README][LL-callback `_report_mcp_tools`].
This is the closest thing to MCP inventory/onboarding (see §4).

### 2.2 Hermes dialect (agent runtime; snake_case envelope)

One endpoint. The body is an envelope [HM-types `HermesHookEnvelope`]:

```jsonc
{
  "hook": {
    "hook_event_name": "pre_tool_call",          // required
    "timestamp": "2026-12-03T10:00:00Z",          // required, ISO-8601 [HM-normalize]
    "context": {                                   // the backend's extractSessionId / generateAgentExternalId read these
      "agent_id": "…", "session_id": "…", "run_id": "…", "parent_session_id": "…",
      "gateway": "…", "gateway_channel_id": "…", "user_id": "…",
      "trace_id": "…", "span_id": "…"
    },
    "cwd": "/path/to/workdir",
    "tool_name": "…", "params": {…}               // tool hooks use `params`, not `args`
    // …plus any other hook kwargs, passed through as they are
  },
  "user": "alice",                                 // required
  "plugin_version": "0.5.0",                       // required
  "transcript_lines": ["…"],                       // optional
  "instructions": "<base64 JSON [{path, content}]>",  // optional, sent once per session
  "memories": "<base64 …>", "skills": "<base64 …>",   // optional, sent once per session
  "skill_invocations": [{…}]                       // optional
}
```

Hook names [HM-init]: blocking `pre_tool_call`; observation `pre_llm_call`,
`post_llm_call`, `post_tool_call`, `pre_approval_request`,
`post_approval_response`, `subagent_stop`, `on_session_start`,
`on_session_end`, `on_session_finalize`, `on_session_reset`,
`on_skill_lifecycle`. The normalizer's docstring names the backend
functions `extractSessionId` and `generateAgentExternalId`, which shows
that **sessions and agents are derived server-side from `context`**
[HM-normalize].

### 2.3 Strands dialect (agent framework; snake_case, typed events)

One endpoint. One event per request [ST-plugin `_event`]:

```jsonc
{
  "event_type": "session_start" | "user_message" | "tool_invocation" | "tool_result" | "agent_message",
  "session_id": "…",
  "timestamp": "2026-12-03T10:00:00Z",
  "agent": {"id": "support-agent", "name": "…", "description": "…", "instructions": "<system prompt>", "model": "…"},
  "plugin_version": "0.1.0",
  // per type:
  "tools":   [{"name": "…", "description": "…"}],                  // session_start
  "message": {"content": "…"},                                     // user_message, agent_message
  "tool":    {"tool_use_id": "…", "name": "…", "input": {…},
              "output": "…", "status": "success|error"}             // tool_invocation (no output/status), tool_result
}
```

- `session_start` must arrive **before** the first prompt, because
  "Capsule timestamps each event when it arrives". For the same reason,
  observation events in a session are posted **one after another, in
  order** [ST-plugin `_judge_prompt`, `_post_after`].
- Blocking events: `user_message`, `tool_invocation`. Observation events:
  `tool_result`, `agent_message` [ST-README].
- `session_start.tools` registers the agent's tool list with Capsule, so
  agent and tool inventory comes in through this event (see §4).

### 2.4 How sessions, agents and users are identified

| Concept | LiteLLM dialect | Hermes | Strands |
| --- | --- | --- | --- |
| Request | `requestId` (LiteLLM call id) + `X-Correlation-Id` | `X-Correlation-Id` | `X-Correlation-Id` |
| Session | `sessionId`, taken from the client's `x-litellm-session-id` or `x-claude-code-session-id` header, or from Claude Code's `metadata.user_id` suffix `…__session_<uuid>`. **Left out** when the client gives none, and never synthesized [LL-sessions][LL-callback `_client_session_id`] | `hook.context.session_id` | `session_id`: `trace_attributes["session.id"]`, then the session manager's id, then a random id per Agent [ST-README] |
| Agent | no explicit agent field. Identity comes from `caller` (key alias, team, user agent) and `request.gatewayName` | `hook.context.agent_id` (+ server-side `generateAgentExternalId`) | `agent.id` (`agent_id`, or `name` when the id is the default) [ST-README] |
| User | `user`, `caller.userId`, `caller.userEmail`, `caller.endUserId` | envelope `user` (defaults to `$USER`) | — |
| Tenant/environment | implicit in the JWT | implicit in the JWT | implicit in the JWT |

Claude Code sends `x-claude-code-session-id` on every request it makes to
`/v1/messages` [LL-sessions]. A proxy in front of Claude Code therefore gets
a stable session id without changing anything in the sandbox.

### 2.5 Batching, rate limits, idempotency, ordering

- **Batching:** none. Every plugin sends exactly one event per HTTP request
  [LL-transport][HM-transport][ST-transport]. No batch endpoint appears.
  UNKNOWN (G3).
- **Rate limits:** not documented in any source. UNKNOWN (G3).
- **Idempotency:** there is no idempotency key header. `requestId` and
  `X-Correlation-Id` are the only dedup candidates. Retry behaviour is
  UNKNOWN (G4). No plugin retries: a failed observation event is logged and
  dropped [LL-callback `_deliver_post`][ST-plugin `_post_quietly`].
- **Ordering:** Capsule timestamps events **on arrival**. Clients that care
  about order must serialize per session [ST-plugin]. The Hermes envelope
  carries its own `timestamp` [HM-normalize]. The LiteLLM dialect has no
  timestamp field.
- **Payload size:** whole conversations are sent on every `events/pre`.
  The Hermes plugin drops `conversation_history` to avoid resending
  transcripts [HM-normalize], but the LiteLLM plugin resends the full
  `messages` each turn. The maximum body size is UNKNOWN (G5).

## 3. Synchronous decision (policy-evaluation) API

There is **no separate "evaluate" endpoint.** The blocking events *are* the
decision API: the response body of a blocking event carries the verdict.

| Dialect | Blocking events | Allow response | Deny response |
| --- | --- | --- | --- |
| LiteLLM | `events/pre`, `events/mcp/pre`, `events/mcp/post` | `{"decision": "allow"}` | `{"decision": "deny", "reason": "…", "triggeredPolicyIds": ["policy-1"]}` [LL-callback `_is_deny`/`_deny_reason`][LL-fake] |
| Hermes | `pre_tool_call` | anything other than `block: true` | `{"block": true, "blockReason": "…"}` [HM-init `_map_verdict`] |
| Strands | `user_message`, `tool_invocation` | anything other than `response.action == "block"` | `{"response": {"action": "block", "reason": "…"}}` [ST-plugin `_block_reason`] |

- **Verdict values:** only allow and deny/block. **No "ask"** (human
  approval) verdict appears in any client. Hermes reports
  `pre_approval_request` and `post_approval_response` as *observations*,
  meaning the agent's own approval prompts are audited but not driven by
  Capsule [HM-init]. See G7 for how to map "ask".
- **Client parsing rule:** every client treats anything that is not an
  explicit deny as allow. With the LiteLLM dialect, `decision` other than
  `"deny"` means allow, and a missing `reason` becomes `"policy violation"`
  [LL-callback]. Observation events return `{"ok": true}` in Capsule's fake
  server [LL-fake]; clients ignore that body.
- **`triggeredPolicyIds`** is only confirmed in Capsule's test fake
  [LL-fake]. No client reads it. Treat it as optional.
- **Latency:** verdicts are **slow when a detection matches** because
  Capsule runs an LLM judge: "Judging a prompt that matches a detection can
  take most of the default [20 s]" [LL-README]. Default client timeouts are
  LiteLLM 20 000 ms [LL-config], Strands 35 000 ms [ST-config], and Hermes
  5 000 ms [HM-config]. No SLA or p50 figure is published in the sources
  (G2).
- **Failure semantics** (the same in all three clients):
  - `fail_open` (default **true**): when the request raises (timeout,
    connection error) or the response is non-2xx, allow. When false, deny
    with the reason `"Capsule policy service unavailable"` (LiteLLM) or
    `"Capsule policy unavailable"` (Hermes, Strands)
    [LL-callback][HM-init][ST-plugin].
  - `block_on_risk` (default **true**): when false, a deny is logged but
    not enforced, which is observe-only mode [LL-README][HM-README][ST-README].
  - How a deny is enforced: LiteLLM raises HTTP **403** with the detail
    `Blocked by Capsule policy: <reason>` [LL-callback `CapsuleBlockedError`].
    Strands cancels the tool and gives the model an error tool result
    carrying the reason [ST-README].

## 4. Registering and discovering MCP servers, tools and agents

There is **no documented REST API for inventory or onboarding** (no
"create MCP server" or "register agent" call) in any source. Instead,
Capsule builds its inventory **implicitly from the event stream**:

- `events/mcp/tools` (LiteLLM dialect) registers an MCP server's
  `serverName` and its tools, with `name`, `description` and `inputSchema`
  [LL-types][LL-README].
- `events/mcp/pre` and `events/mcp/post` name the `serverName` and
  `toolName` of every call [LL-types].
- Strands `session_start` registers an agent's id, name, system prompt,
  model, and tool names and descriptions [ST-plugin].
- Hermes sends the agent's instructions, memories and skills files once per
  session [HM-README], and the backend derives the agent's identity
  (`generateAgentExternalId`) from `context` [HM-normalize].

Per-integration setup (getting the endpoint and token) is a **manual portal
step**, Integrations → <name> [LL-README]. No API for minting tokens or
creating integrations is visible (G8).

## 5. Configuration knobs the clients expose (to mirror in our gateways)

| Knob | LiteLLM env | Default | Meaning |
| --- | --- | --- | --- |
| endpoint | `CAPSULE_LITELLM_ENDPOINT` | — (required) | hooks base URL |
| token | `CAPSULE_LITELLM_TOKEN` | — (required) | portal JWT |
| block on risk | `CAPSULE_LITELLM_BLOCK_ON_RISK` | `true` | enforce deny |
| fail open | `CAPSULE_LITELLM_FAIL_OPEN` | `true` | allow on error or timeout |
| timeout | `CAPSULE_LITELLM_TIMEOUT_MS` | `20000` | verdict wait |
| gateway name | `CAPSULE_LITELLM_GATEWAY_NAME` | none | sent as `request.gatewayName` |
| forward headers | `CAPSULE_LITELLM_FORWARD_HEADERS` | none | allowlist. Names containing `auth`, `cookie`, `key`, `token`, `secret` or `password` are always dropped |

Source: [LL-README][LL-config]. Hermes and Strands use the same knobs with
the prefixes `CAPSULE_HERMES_` and `CAPSULE_STRANDS_` [HM-config][ST-config].
If the plugin has no endpoint or token, it **disables itself** with a
warning and does not fail [LL-callback `__init__`][HM-init `register`].

---

## 6. Gaps: UNKNOWN items, assumptions and fallbacks

| # | Gap | Status | Fallback for implementation |
| --- | --- | --- | --- |
| G0 | Whether there is a generic "custom gateway" or "MCP gateway" integration in the portal, separate from LiteLLM/Hermes/Strands | UNKNOWN (docs blocked) | **Use the LiteLLM dialect** for both repos. Its `events/pre`/`post` cover LLM traffic and its `events/mcp/*` cover MCP traffic, and it is the only dialect with first-class `serverName` and `toolName`. Install the **LiteLLM** integration in the portal to get an endpoint and token. Put the endpoint path behind config so another integration can be swapped in later. |
| G1 | Regions and data-residency hosts | UNKNOWN | Treat the endpoint as opaque configuration and never hardcode `agents.capsule.security`. Default it in examples only. |
| G2 | Verdict latency SLA | UNKNOWN. Seconds when a detection matches [LL-README] | Make the timeout configurable, defaulting to 20 s for LLM pre and MCP pre. Default to fail-open. Run the post and observation events off the request path. |
| G3 | Batching and rate limits | UNKNOWN. No batch endpoint seen | One event per request. Use a bounded async queue for observation events, drop with a counter metric when the queue is full, and use exponential backoff on 429 (assumed). |
| G4 | Idempotency and retry dedup | UNKNOWN | Send a stable `requestId` and `X-Correlation-Id` per logical call, and reuse them on retry. Retry observation events at most once, and **never** retry blocking events after the timeout (fail-open or fail-closed decides instead). |
| G5 | Maximum body size and truncation | UNKNOWN | Cap each message `content` and tool `result` (e.g. 256 KiB) and add a `…[truncated]` marker. Make the cap configurable. |
| G6 | Outbound webhooks *from* Capsule (alerts or verdict callbacks to us) | Not seen in any source | Not needed. Verdicts come back synchronously in the response. |
| G7 | An "ask" (human approval) verdict | Not present in any dialect | Map Capsule deny → deny and allow → allow. Keep "ask" a **local** gateway policy (for example codemode's own elicitation), and report the user's answer as an observation if useful. |
| G8 | APIs for inventory, onboarding or token minting | Not present | Auto-provision **by emitting `events/mcp/tools`** for every catalog server when it attaches, or when tools are listed or `list_changed` arrives. The token is a one-time manual portal step, stored in 1Password or `sbx secret`. |
| G9 | Whether `events/pre` accepts non-OpenAI shapes (e.g. Anthropic content blocks) | The schema is normalized: string `content`, `toolCalls`, `toolCallId` [LL-types] | Normalize Anthropic `/v1/messages` into that shape before sending: `tool_use` → `toolCalls`, `tool_result` → a `tool` role message with `toolCallId`, `system` → a `system` message. |
| G10 | Streaming responses on `events/post` | The plugin sends `answer` from the joined `complete_streaming_response` [LL-callback] | Tee the SSE stream, rebuild the final text, tokens and usage, and post once the stream ends. |
| G11 | Exact semantics of `triggeredPolicyIds` and other verdict fields | Only in the test fake [LL-fake] | Parse `decision` and `reason` only. Log any other fields. |
| G12 | Whether verdicts on `events/pre` can be "modify" or redact | Not present | Treat the decision as binary. |

## 7. Implications for the two repos

### 7.1 workingman: LLM forward proxy publishing session events

- Because `llm.es.atko.services` is LiteLLM 1.105.1, the most transparent
  option is **to install `capsule-litellm` on that LiteLLM instance**
  (`litellm_settings.callbacks: ['capsule_litellm_plugin.capsule_callback']`)
  [LL-README]. That needs no sandbox changes, but needs admin access to
  that gateway, which we probably don't have. Record it as option A.
- Option B (the one we control): a workingman-side forward proxy that the
  sbx proxy (or `ANTHROPIC_BASE_URL`) routes through. It emits the
  LiteLLM-dialect `events/pre` (and optionally enforces a deny as 403) and
  `events/post` itself, filling in:
  - `requestId`: a UUID per upstream call, also sent as `X-Correlation-Id`.
  - `sessionId`: from `x-claude-code-session-id`, or the
    `metadata.user_id` `__session_<uuid>` suffix [LL-sessions].
  - `request.gatewayName`: the sandbox name, so each sandbox is told apart
    without per-sandbox configuration.
  - `caller.userAgent` and `caller.userEmail`: from headers and workingman
    config.
  - `messages`: normalized from Anthropic `/v1/messages` (G9). `answer` and
    the token counts: from the response or the teed stream (G10).
- Never forward `Authorization` or `x-api-key` in `request.headers`. Mirror
  the credential-name filter from [LL-config].

### 7.2 standalone-codemode: Capsule as the MCP decision engine, plus auto-setup

- **Decision:** before each tool call, `POST events/mcp/pre` with
  `{requestId, serverName, toolName, arguments, sessionId}`. A deny becomes
  an MCP tool error with the text `Blocked by Capsule policy: <reason>`.
  After the call, `POST events/mcp/post` with the result. A deny there
  replaces the result with the block message [LL-callback].
- **Auto-setup:** when a catalog server attaches, and whenever its tool
  list changes, `POST events/mcp/tools` with `serverName` set to the
  catalog entry name and every tool's `name`, `description` and
  `inputSchema`. This is how Capsule learns the inventory (§4, G8).
- `serverName` should be the catalog name, and `toolName` the tool's own
  name without the gateway prefix. LiteLLM likewise splits
  `<server>-<tool>` before sending [LL-callback `_listed_tool_resolver`].
- Defaults: `fail_open=true`, `block_on_risk=true`, and a 20 s timeout,
  all configurable (§5).
