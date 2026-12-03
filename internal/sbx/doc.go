// Package sbx holds the shared helpers for the sbx sandbox CLI: sandbox-name
// rules, the robust runner for sbx's JSON-output commands, and the
// `sbx ls --json` existence check.
//
// Role: shared (daemon, runner, TUI, prompts and acp-wrapper)
//
// Naming: a sandbox name becomes a Docker container name, so sbx rejects
// anything over [MaxNameLen] (63) characters and any underscore. Every
// producer of a sandbox name goes through [SanitizeName], so the name we ask
// for, the name we log and the name sbx registers are the same string.
// [FitNameTo] shortens deterministically (kept prefix plus a 7-hex digest of
// the full name), so a task maps to the same sandbox across daemon restarts
// and long names that share a prefix stay distinct. [NameBudget] says how
// much room a "<prefix>-<suffix>" name leaves for the suffix. The task
// package and the planning prompts use it to limit task names.
//
// JSON calls: [Client] runs every sbx command whose stdout is parsed as JSON
// (`sbx ls --json` via [Client.List], `sbx secret ls --json` via
// [Client.SecretList]/[Client.GatewayConfigured]). It decodes stdout only
// (stderr is quoted in errors), skipping `WARN: ...` lines and JSON log lines
// before and after the document and decoding just the first value of the
// expected shape, so sbx's docker hub refresh warnings under concurrent
// starts never read as the payload or as trailing garbage. A non-zero exit or
// undecodable output is retried with jittered exponential backoff (5
// attempts from 200ms), and each invocation, never a backoff sleep, holds a
// host-wide advisory flock: [LockPath] beside a sessions root, or
// [DefaultLockPath] (~/.workingman/locks/sbx.lock, the default sessions
// root's) for callers without one. A lock that can't be had is logged and
// skipped. Exhaustion names the command (`sbx ls --json failed after 5
// attempts: ...`).
//
// Liveness: [Alive] runs `sbx ls --json` through a [Client] and reports
// whether a named sandbox exists. A non-nil error means the check was
// inconclusive, not that the sandbox is gone. [DecodeList] accepts both the
// old {"sandboxes": [...]} and the newer bare-array output. [ListCache]
// reuses one `sbx ls` answer for a few seconds ([DefaultListTTL]), for a
// reader that asks often: the daemon's API.
//
// LLM gateway secret: [Client.GatewayConfigured] tells acp-wrapper and
// `:session` launches whether to set ANTHROPIC_BASE_URL ([DecodeSecretList]
// finds the secrets document). [GatewaySecretScopes] is the single-attempt,
// unlocked form.
//
// Extra CA: [LoadExtraCA] reads and validates the optional per-laptop PEM
// bundle (`orch --extra-ca-certs`, else [ExtraCAEnv]) that sandboxes must
// trust behind a TLS-inspecting VPN. An unreadable, empty or non-PEM file
// (with a DER conversion hint) or a bad certificate is an error. Expired,
// not-yet-valid and non-CA certificates are only warnings. The returned
// [ExtraCA] carries the normalized PEM (CERTIFICATE blocks only).
// [EnsureExtraCA] installs it into a sandbox's system trust store by running
// [ExtraCAScript] over `sbx exec` ([ExtraCAInstallArgs]); it is idempotent,
// so every create and reuse path calls it on every launch. See
// docs/sandbox-custom-ca.md.
//
// LLM proxy: [LLMProxyPolicyRules] are the allow rules a sandbox needs for
// the daemon's LLM proxy port, [ProbeLLMProxy] checks from inside a sandbox
// that the proxy answers its per-sandbox /healthz ([LLMProxyProbeScript]),
// [RedactLLMProxyURL] hides a per-sandbox URL's token in logs, and the
// LLMRoute* and LLMProxyFallback* constants name the routes and fallbacks
// (docs/capsule-llm-proxy.md §5.4).
//
// # Key types
//
//   - [Sandbox] — one `sbx ls --json` entry (name and workspaces).
//   - [Client] — the retrying, serialized runner for sbx JSON commands.
//   - [ListCache] — `sbx ls` cached for a TTL, shared by concurrent callers.
//   - [Alive] — existence check used by the TUI's ACP watcher and the
//     daemon's session reconciliation.
//   - [SanitizeName], [FitNameTo], [NameBudget], [CheckName] — the naming
//     rules.
//   - [ExtraCA] — a validated extra-CA bundle, from [LoadExtraCA];
//     installed with [EnsureExtraCA].
//
// # Collaborators
//
// Imports only internal/policy (the LLM proxy's allow rules). Used by internal/task (task-name budget),
// internal/prompts (quotes that budget to agents), internal/runner and
// internal/acpwrapper (sandbox names; acpwrapper also re-validates the extra
// CA per launch), cmd/orch (the extra CA at startup), internal/daemon
// (reconciling sessions against live sandboxes, and the API's sandbox
// liveness) and internal/tui (ACP
// watcher). Most other sbx calls
// are still made directly by those callers; docs/sandbox-provider-design.md
// proposes moving them all behind one sandbox.Provider interface.
package sbx
