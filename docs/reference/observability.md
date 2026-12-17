# Observability: logs, sessions, files the daemon writes

## Logs and views

- **Audit log** (`--audit-log`; default `logs/audit.log` relative to where
  `orch` runs, or `~/orch/audit.log` under `workingman-service`): one line per event.
  The TUI doesn't display it, so `tail -f` it in a separate terminal.
  `daemon.log`, `channels.log` and `acp-wrapper.log` are written next to it.
  Under `brew services` the stdout/stderr of service.sh, post-office and the
  daemon go to `$(brew --prefix)/var/log/workingman/workingman.log`.
- **Terminal tabs**: agents that run on the host instead of under ACP (the
  wolf with `--wolf-host`, and every agent without `--acp-image`) each get a
  terminal tab named after their project. Press Enter on the session row in
  the TUI to switch to it. See
  [explanation/terminal-tabs.md](../explanation/terminal-tabs.md).
- **ACP sessions** (`--acp-image`): the planning, task, commit, review and
  archive agents, and by default the wolf, run as ACP sessions. Press `a` in
  the TUI for the tab view (or Enter on a session row). The wolf's tab is
  interactive: press Enter to type to it. `--wolf-host` runs the wolf on the
  host in a terminal tab instead, with full host access but reachable only
  from that tab. Each tab keeps the most recent ~5000 lines of its session's
  output. See [tui.md § ACP view keys](tui.md#acp-view-keys).
- **Workingman agent** (`--workingman-agent`, needs `--acp-image`): an always-on
  assistant in its own sandbox. It answers questions about the orch state
  (projects, tasks, the wolf, the logs) for a human on a messaging channel or
  in the TUI. When asked, and after confirming, it changes that state by
  editing the orch roots: it can stop or start a work stream, summon the wolf,
  retry a task, unblock a project, queue intake work, or start a new project.
  It is on automatically whenever `--acp-image` is set, with or without
  channels. The snapshot, the logs and every session's stream are mounted
  read-only. See [agents.md §8](../../agents.md#8-workingman-agent).
- **State snapshot** (`--state-file`, `orch status`): the daemon's in-memory
  state (live sessions, the wolf in progress, failure counters, review polls)
  published as JSON for other programs to read. See
  [state-snapshot.md](state-snapshot.md).
- **Inbox** (`I` in the TUI, from any mode where you are not typing): requests
  and notifications from agents with the `post-office` MCP, with the `✉` badge
  shown in every mode. See
  [how-to/messaging.md](../how-to/messaging.md#the-tui-inbox).
- **Web GUI**: `service.sh` runs the daemon with `--api=loopback`, which serves
  the GUI on `127.0.0.1:7078`. Open it with `orch gui`
  ([how-to/setup.md § service.sh](../how-to/setup.md#servicesh)).

## Files the daemon writes

Inside each agent's working directory:

```
.orch/
  context.yaml       # paths + branch + task name (whatever applies to this Kind)
  instructions.md    # rendered prompt the agent reads at startup
```

In the project root:

```
tasks/*.yaml         # written by the planning agent; observed in audit
intake/              # created empty by the daemon when the project is first seen
```

Writes the daemon makes itself carry `updated_by: daemon` in `project.yaml`,
so the daemon ignores its own fsnotify events.

Under `~/.workingman/`:

| Path | What |
|---|---|
| `sessions/<id>/` | one directory per ACP session (`session.json`, `agent.sock`, the stream log) |
| `gateways/<sandbox>.json` | the MCP sub-gateway recorded for each sandbox; `gateways/daemon/` holds the daemon's own |
| `locks/sbx.lock` | serializes JSON-parsed sbx calls across wrappers and the daemon |
| `post-office/` | post-office's store and bearer `token` |
| `concierge/` | the concierge's `summon` marker, requests and results |
| `channels.yaml`, `secrets.yaml` | channel configuration ([channels-config.md](channels-config.md)) |
| `api.json` | where the daemon API / web GUI listens (`orch gui` reads it) |
