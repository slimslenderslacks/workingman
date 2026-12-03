// Package capsule publishes LLM session events to Capsule Security's hooks
// API in its LiteLLM dialect, off the request path, through a bounded,
// non-blocking queue.
//
// Role: daemon
//
// The wire format is the one Capsule's own capsule-litellm plugin sends
// (docs/research/capsule-security.md §2.1): a [PreEvent] per LLM request,
// POSTed to {endpoint}/events/pre, and a [PostEvent] per response, POSTed to
// {endpoint}/events/post, with `Authorization: Bearer <token>` and an
// `X-Correlation-Id` equal to the event's requestId. The endpoint is never
// hardcoded: [NewClient] appends /v1/litellm/hooks when it is missing, as the
// plugin does.
//
// A [Publisher] is observe-only. [Publisher.Publish] never blocks: events go
// into one of N FIFO shards chosen by hash(sessionId), so the events of one
// session are sent in order (Capsule timestamps on arrival), and a full shard
// drops the new event and counts it. When a pre event is dropped, or fails
// to send, its post is dropped too, so Capsule never sees an orphan. Each
// event is retried at most once (network error, 429, 5xx), reusing its
// requestId. After 20 consecutive failures a circuit breaker pauses
// publishing for 30 s and one probe event closes it again. A deny verdict on
// events/pre is written to the audit log as capsule_llm_deny and counted,
// never enforced. [Publisher.Close] drains the queue until its context ends
// and drops the rest.
//
// # Key types
//
//   - [PreEvent], [PostEvent], [Message], [ToolCall], [Caller],
//     [RequestContext] — the LiteLLM-dialect bodies; keys are camelCase and
//     empty optional fields are left out.
//   - [Event] — one queued event: its [Kind], requestId, sessionId, sandbox
//     and body.
//   - [Client] — the POST, the verdict parse and the one retry; a [Sender].
//   - [Publisher] — shards, drop accounting, pair dropping, breaker and
//     [Stats]; built with [NewPublisher].
//   - [ErrDisabled] — returned by [NewClient] when no endpoint is configured,
//     which means "publish nothing".
//
// # Collaborators
//
// Uses internal/audit to redact audited values. Used by internal/llmproxy,
// which builds the events from the traffic it forwards. The design is
// docs/capsule-llm-proxy.md §10.
package capsule
