# Sandbox lifecycle log

Every sandbox the daemon brings up is timed phase by phase in `daemon.log`, so
you can see where the wait goes between asking for a sandbox and its agent
being usable. Each phase is one line starting `sandbox lifecycle:`, in
key=value form so grep and awk can pull it out. The code is
`internal/lifecycle`. The trace starts where the daemon picks the request up
and travels down in the `context.Context`.

```
orch 2026/12/10 20:53:01.204113 sandbox lifecycle: id=lc-3f9a01c2 kind=concierge sandbox=ix-demo event=cmd phase=sbx:create offset_ms=812 duration_ms=4210 in=sandbox_create outcome=ok
```

## Fields

| Field | Meaning |
|---|---|
| `id` | Correlation id of one creation (`lc-` + 8 hex digits). Every line of that creation has it, including the ones the acp-wrapper writes. |
| `kind` | What is being created: `concierge`, `session`, `task-session`, `interactive` (a launch with no caller trace), or the agent kind (`task`, `planning`, `commit`, …). |
| `sandbox` | The sandbox name, `-` until it is known. |
| `event` | `begin` (request picked up), `phase` (one step), `cmd` (one external command), `mark` (a milestone), `end` (the whole creation). |
| `phase` | The step's name. On a `cmd` line, the command: the program's base name and its subcommand words (`sbx:create`, `sbx:policy:allow`, `sbx:secret:ls`, `sbx:exec`). |
| `offset_ms` | When the step started, in ms since the request was picked up. Not on `mark`/`end`. |
| `duration_ms` | How long the step took. On `mark` and `end`, the time since the request was picked up. |
| `in` | On `cmd` lines, the innermost open phase (`-` for none), or the concurrent phase that ran the command. |
| `outcome` | `ok` or `error`. Not on `begin`/`mark`. |
| `error` | The error, Go-quoted, last on the line, cut at 200 characters, with credential-looking values (`token=…`, `Authorization: …`, `Bearer …`) masked. |
| `start` | On `begin` only: when the request was picked up (RFC 3339, UTC). |

Command arguments are never logged, only the subcommand words. That keeps
`-e` values, sandbox mounts and secrets out of the log. A command retried by
`sbx.Client` (`sbx ls`, `sbx secret ls`) gets one `cmd` line per attempt. The
wait for the cross-process sbx lock is part of the enclosing phase, not the
command.

## Interactive sandboxes (concierge, `:session`)

The trace begins when the concierge executor picks up `requests/<id>.yaml`
(before it takes the one-launch-at-a-time lock), or when `:session` is
called. Phases, in order:

| Phase | What |
|---|---|
| `request_checked` (mark) | the concierge request passed its checks (parse, workspaces, rate) |
| `workspace_provision` | `:session` only: `Workspaces.Create` |
| `request_validate`, `git_identity` | `OpenConciergeSandbox`'s validation; reading the host git identity and signing key |
| `conflict_check` | `NoRecreate`'s `sbx ls`, before any tab opens. The setup reuses this list and does not run `sbx ls` again |
| `close_failed_tab` | closing a tab left over from a failed earlier attempt (can wait up to 2 s) |
| `tab_open`, `tab_visible` (mark) | the tab opens and shows the setup's progress |
| `sandbox_ensure` | the whole of `ensureSessionSandbox`, made of the phases below |
| `extra_ca_load`, `gateway_wait` | load the extra CA bundle, wait for the MCP gateway |
| `llm_secret_check`, `sandbox_list` | `sbx secret ls` and `sbx ls`, concurrent with `gateway_wait` (and, for a new sandbox, `gateway_prepare`). `sandbox_list` is missing when the conflict check's list was reused |
| `sandbox_remove` | only when the mounts changed: `sbx rm --force` |
| `gateway_prepare`, `sandbox_create`, `policy_apply`, `gateway_save` | a new sandbox: mint the gateway, `sbx create`, the gateway's two `sbx policy` rules in one call, record the gateway. The minted gateway is then used as is, without `gateway_ensure` |
| `policy_reapply` | a reused sandbox instead |
| `gateway_ensure` | a reused sandbox (or a failed mint): reuse or replace the gateway |
| `sandbox_prepare` | one `sbx exec` for all the in-sandbox work: the extra CA install, writing `MCP_URL` into the sandbox's env file, `ssh-add -L` for signing (each chosen key must be listed), and the transcript probe that picks `--resume` (a reused sandbox only; a new one always gets `--session-id`). `outcome=error` is a failed CA install (the launch fails) or `signing off for it` (the agent lacks a chosen key; the repos that needed it run unsigned) |
| `handoff`, `attach_handed` (mark) | the tab is handed its `sbx run` command |
| `tab_attached` (mark) | the tab has read that command and is starting `sbx run` (it polls every 0.2 s) |
| `end` | `LaunchInteractive` returns |

`sbx run` itself runs inside the tab, so the daemon cannot time it. The time
from `tab_attached` until claude's prompt shows is not in this log.
`tab_attached` is logged after `end`. It is not logged if the tab is closed
first, or after 10 minutes.

## Task, planning and other ACP agent sandboxes

The trace begins at dispatch (`launchTaskAgent`, or `startSession` for the
other kinds). The daemon and runner log:

| Phase | What |
|---|---|
| `worktree_prep` | task only: cut or reuse the task worktree, including the wait for the worktree lock |
| `workspace_resolve`, `planning_worktree` | `wsp` workspace provisioning for the agent and for its source mount |
| `instructions_write` | render the prompt and write `.orch/` |
| `session_record`, `wrapper_spawn` | write the initial `session.json` and start the `acp-wrapper` process |
| `session_tracked` (mark) | the daemon registered the session |

The runner passes the trace to the wrapper with `--lifecycle-id`,
`--lifecycle-start` and `--lifecycle-log <daemon.log>`. The wrapper appends its
own lines to `daemon.log` under the same id. Those lines start
`acp-wrapper <time>` instead of `orch <time>`, and their offsets also count
from the daemon's pickup:

| Phase | What |
|---|---|
| `extra_ca_load`, `gateway_wait` | as above |
| `sandbox_ensure` | `ensureSandbox`: `sandbox_list`, then either `policy_reapply` and `extra_ca_install` (reuse), or `sandbox_remove`, then `gateway_prepare`, `sandbox_create`, `policy_apply`, `extra_ca_install`, `gateway_save` |
| `gateway_ensure`, `okta_preflight` | the MCP gateway; `okta_preflight` only with `--require-okta-gateway` |
| `gateway_sweep` | release the gateways of sandboxes that are gone |
| `llm_secret_check`, `sandbox_checks` | `sbx secret ls`, then one `sbx exec` running the LLM and git TLS probes and, when signing is configured, `ssh-add -L`. A mixed-org session then runs `signing_install`, one `sbx exec` that writes its per-repo signing includes |
| `llm_tls_preflight`, `git_tls_preflight`, `signing_preflight` | only when the `sandbox_checks` exec itself failed: the same checks, one exec each |

The three chains — `gateway_ensure`→`okta_preflight`, `gateway_sweep`, and
`llm_secret_check`→`sandbox_checks` — run at the same time, so their lines
interleave and their offsets overlap. The launch then fails on the first
failed check in the old order: okta, LLM secret, LLM TLS, git TLS. A failed
signing check never fails it: signing is turned off for the session.
| `acp_client_start` | start `sbx exec … claude-acp-client` (also logged as a `cmd` line) |
| `socket_listen` | bind `agent.sock` |
| `agent_ready` (mark), `end` | `session.json` says running and the socket accepts connections |

Without `--lifecycle-log` (a wrapper started by an older daemon) the
wrapper's lines go to its stderr, i.e. `acp-wrapper.log`. A wrapper started
without `--lifecycle-id` begins its own trace.

On the legacy terminal-tab path (no `--acp-image`), the runner logs
`sandbox_ensure` and `gateway_ensure` and ends the trace itself.

## Image prewarm

With `--prewarm-image` (the default), the daemon checks at start, in the
background, that sbx holds `--acp-image`. It logs that as a trace of
`kind=prewarm` whose sandbox is the throwaway `orch-prewarm-<hash>`:

| Phase | What |
|---|---|
| `template_check` | `sbx template ls`. The trace ends here when the image is listed |
| `prewarm_create`, `prewarm_remove` | otherwise: `sbx create -t <image> --pull missing` from an empty directory, which pulls the image, then `sbx rm --force` |

The audit log records the result as `image_prewarm` (`result=cached` or
`pulled`) or `image_prewarm_failed`.

## Turning daemon.log into a table

One row per line of each creation (id, sandbox, event, phase, offset,
duration, outcome):

```sh
awk '/sandbox lifecycle:/{delete f; for(i=1;i<=NF;i++) if(split($i,kv,"=")==2) f[kv[1]]=kv[2]; if(f["event"]!="begin") print f["id"], f["sandbox"], f["event"], f["phase"], (f["offset_ms"]==""?"-":f["offset_ms"]), f["duration_ms"], (f["outcome"]==""?"-":f["outcome"])}' logs/daemon.log | column -t
```

Count, average and maximum per phase across all creations:

```sh
awk '/sandbox lifecycle:/{delete f; for(i=1;i<=NF;i++) if(split($i,kv,"=")==2) f[kv[1]]=kv[2]; if(f["event"]!="begin"){k=f["event"]" "f["phase"]; n[k]++; s[k]+=f["duration_ms"]; if(f["duration_ms"]+0>m[k]+0) m[k]=f["duration_ms"]}} END{print "event phase count avg_ms max_ms"; for(k in n) printf "%s %d %.0f %d\n", k, n[k], s[k]/n[k], m[k]}' logs/daemon.log | column -t
```

Add `grep 'id=lc-…'` in front to look at one creation, or
`grep 'kind=concierge'` for one kind. (`daemon.log` sits next to the audit
log: `logs/` under the directory orch was started in, unless `--audit-log`
says otherwise.)
