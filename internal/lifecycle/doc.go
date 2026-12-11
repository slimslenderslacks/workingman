// Package lifecycle times how a sandbox session comes up, phase by phase, as
// one grep/awk-friendly daemon.log line per phase. See
// docs/explanation/sandbox-lifecycle-log.md. A line looks like:
//
//	sandbox lifecycle: id=lc-3f9a01c2 kind=concierge sandbox=ix-foo event=phase phase=sandbox_create offset_ms=812 duration_ms=4210 outcome=ok
//
// A Trace is started where the request is picked up (a concierge request, a
// `:session`, a task dispatch) and carried down in the context, so the
// runner, the session setup and the acp-wrapper add their phases to it
// without new parameters. Every method is a no-op on a nil *Trace, so code
// on the path can call From(ctx).Begin(...) whether or not a trace is
// running. Logging never changes what the traced code does.
//
// Role: shared (daemon, runner and acp-wrapper)
//
// # Key types
//
//   - [Trace] — one session's bring-up, started with [New] or picked up
//     again in another process with [Resume]; carried in the context with
//     [With] and [From].
//   - [Span] — one timed phase, from [Trace.Begin] or
//     [Trace.BeginConcurrent], closed with [Span.End].
//   - [Options] — trace id, kind, sandbox and log sink.
//   - [RunFunc], [OutputFunc] — the command-runner shapes that
//     [Trace.Run]/[Trace.Output] (and the [Span] forms) wrap to log each
//     command they run.
//
// # Collaborators
//
// No internal imports. Used by internal/daemon (starts traces for concierge
// requests, `:session` and task dispatch), internal/runner (sandbox create
// and session setup phases) and internal/acpwrapper (preflight phases).
package lifecycle
