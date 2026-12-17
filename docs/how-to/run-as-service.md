# Run orch in the background (macOS launchd)

```sh
orch service install --root ~/orch [-- <daemon flags>]
orch service status
orch service uninstall
```

`orch service install` writes a launchd LaunchAgent
(`~/Library/LaunchAgents/com.workingman.orch.plist`). It runs
`orch daemon --require-ac` at login and restarts it if it dies. Logs go to
`~/.workingman/logs` (`--log-dir`). Everything after `--` is passed to the
daemon, for example
`orch service install --root ~/orch -- --extra-ca-certs ~/.workingman/extra-ca.pem`.
`orch service status` checks the agent and `orch service uninstall` removes it.

The launchd agent does not go through `workingman-start` (start.sh), so it has no private
ssh-agent: commit signing and the daemon's ssh push fail, and the daemon logs
`ssh_auth_sock_unusable` ([ssh-signing.md](ssh-signing.md)). It also gets none
of `workingman-start`'s MCP gateway defaults. Pass `--mcp-gateway-url` and the other
flags after `--`.

The service serves the API on `orch daemon`'s default unix socket
(`~/.workingman/api.sock`), so plain `orch tui` attaches to it
([background-daemon.md](background-daemon.md#attach-with-orch-tui)). Pass
`--api=loopback` after `--` for the web GUI (`orch gui`). A plist written by an
older `orch service install` runs `orch --headless …`, which still works but
warns that it is deprecated; re-run `orch service install` to update it. To run the daemon in the background without
launchd, use `orch daemon` ([background-daemon.md](background-daemon.md)).

post-office runs as its own service (`brew services start workingman`, see
[messaging.md § Set up post-office](messaging.md#set-up-post-office)). It
keeps serving while orch restarts.

## Pause on battery: `--require-ac`

`--require-ac` is on for the service and off for a plain `orch daemon`, and does
nothing off macOS. It polls `pmset -g batt` every 30s. **On battery the
daemon pauses instead of exiting**:

- No new agents are dispatched. Running sessions are left alone.
- Each cron firing is recorded as a missed tick instead of firing, so
  sleepy-head reports it like a tick lost to sleep.

Back on AC power, deferred projects are dispatched again. Pausing was chosen
over exiting and restarting because it needs no power-aware launchd keepalive,
and it keeps state, sessions and channels alive. If the `pmset` result can't
be read, the previous state is kept.

## Missed schedules and sleepy-head

robfig/cron keeps no history, so a tick that passes while the daemon is down
or the laptop is asleep is simply lost. The daemon therefore records when each
cron project last fired. The record is `cron_state.json` in the orch state
directory, outside the watched roots. Ticks that went by unobserved are
collapsed into one **missed-schedule** record per project, with the tick
count, the last fire and the most recent missed tick. The daemon checks at
startup. While it runs, it also notices a wall-clock jump (lid closed) and
counts the ticks that sleep swallowed. Nothing is fired for missed ticks
automatically.

When the daemon starts and any project is behind, it opens one interactive
**sleepy-head** agent. Like the wolf, it is a persistent ACP session in its own
`sleepy-head` sandbox (it gets a host terminal tab only without `--acp-image`).
You can talk to it from its TUI tab or from a messaging channel: reply to its
announcement message, or bind a chat to it with `/sleepy`. It reports which
projects are behind and offers to catch them up.

For each project you approve, it creates a `catchup-request` file beside the
project file. The sandbox mounts only the behind projects' orch directories
writable. On the host you can do the same yourself:

```
orch catchup <path/to/project.yaml>
```

This drops a `catchup-request` marker beside the project file. The running
daemon consumes the marker and fires that project's cron callback **once**,
however many ticks were missed, so the planner re-plans a single time. The
request is ignored if the project is no longer behind, so repeating it can't
fire twice. On battery it is deferred. `cron_max_runs` is charged only if the
firing really started a cycle.

How detection works in the daemon:
[explanation/state-machine.md § Missed schedules, sleepy-head and catch-up](../explanation/state-machine.md#missed-schedules-sleepy-head-and-catch-up).
