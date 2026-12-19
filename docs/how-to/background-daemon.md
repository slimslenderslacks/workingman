# Run the daemon in the background and attach with `orch tui`

`orch daemon` is the only way to run the daemon. It has no TUI of its own, so
you can leave it in the background and attach a client when you want one:
`orch tui` attaches over the daemon's API socket, and `orch gui` opens the web
GUI against a loopback API. Both show the same projects, tasks, live state and
ACP tabs.

## Start the daemon

The usual way is the Homebrew service, `brew services start workingman`
([run-as-service.md](run-as-service.md)). It runs `workingman-service`, which
loads the signing keys named in `~/.workingman/daemon.yaml` into a private
ssh-agent, starts post-office, does the sandboxd and gateway setup, and runs
`orch daemon` under launchd, at login and again whenever it exits. Stop it
with `brew services stop workingman`. Output goes to
`$(brew --prefix)/var/log/workingman/workingman.log` and `~/orch/daemon.log`.
The daemon serves the API on loopback, so `orch gui` works too, and `orch tui`
finds it with no flags. In a checkout, `./service.sh` does the same in the
foreground of a terminal.

To run `orch daemon` by hand instead:

```sh
orch daemon --root ~/orch --acp-image <image> --audit-log ~/.workingman/logs/audit.log &
# or, to survive logout and keep the terminal quiet:
nohup orch daemon --root ~/orch --acp-image <image> \
  --audit-log ~/.workingman/logs/audit.log > /dev/null 2>&1 &
```

`orch daemon -h` lists its flags. `--api` defaults to `unix`: the API listens
on the socket `~/.workingman/api.sock` (mode 0600). A bare `orch --headless …`,
as in launchd plists written by an older `orch service install`, still runs as
`orch daemon` with a deprecation warning; any other bare `orch --root …` is an
error.

Once it is up, it prints one line on stderr:

```
orch daemon: running as pid 12345, API on unix:/Users/you/.workingman/api.sock; attach with `orch tui` (log: /Users/you/.workingman/logs/daemon.log)
```

What it does in the background:

- It ignores SIGHUP, so closing the terminal does not stop it. Stray terminal
  I/O (SIGTTIN, SIGTTOU) does not stop it either, and it never reads stdin.
- Its log output goes to `daemon.log`, in the same directory as the audit log
  (`--audit-log`). The `--audit-log` default is `logs/audit.log`, a relative
  path, so the log ends up under whatever directory you started it in. Pass an
  absolute `--audit-log` as in the example above.
- It refuses to start when another daemon already answers on the same API
  socket. Attach to that one, or stop it first. A stale socket that nothing
  answers on is replaced.
- With `--api=off` it only prints a warning, but then nothing can attach.

A daemon started by hand does not go through `workingman-service`, so it has
no private ssh-agent, no post-office and none of that script's defaults.
Start it from a shell where `SSH_AUTH_SOCK` points at an agent that holds the
signing key, and pass the flags you need (`--acp-image`,
`--mcp-gateway-url`, …) yourself. See
[run-as-service.md](run-as-service.md) and [ssh-signing.md](ssh-signing.md).

## Stop it

For the brew service, run `brew services stop workingman`: service.sh stops
the daemon cleanly, then post-office and the private ssh-agent. (Killing the
`orch daemon` process directly makes service.sh exit too, and launchd then
starts the whole job again.) For `./service.sh` in a terminal, press Ctrl-C.
For a daemon started by hand, send SIGINT or SIGTERM to the pid from the start line, for example
`kill 12345`. Both shut the daemon down cleanly. ACP sessions keep running,
and the next daemon reconnects to them. If you have lost the pid, use
`pgrep -fl 'orch daemon'`. `orch tui` also prints the pid of the daemon it
attaches to, and lists every daemon's pid when more than one is running.

## Attach with `orch tui`

```sh
orch tui                                  # attach to the running daemon, if there is exactly one
orch tui --api ~/.workingman/api.sock     # attach to this daemon
orch tui --api 127.0.0.1:7078             # a daemon started with --api=loopback
orch tui --no-api --root ~/orch           # the file-based TUI, even when a daemon is running
```

Every daemon with an API listener records itself in `~/.workingman/daemons`
(`$WORKINGMAN_DAEMONS_DIR` overrides it). Plain `orch tui` looks there:

- **One daemon running**: it attaches to it, as if `--api` named it, and
  prints `orch tui: attaching to the running daemon: pid … --api … roots …`.
  This includes the brew service's daemon, which serves the API on loopback.
- **None running**: it falls back to the file-based TUI. It reads the project
  files with no daemon, so there are no ACP tabs, no live state and no
  `:session`.
- **Several running**: it lists them (pid, address, roots, start time) and
  exits. Choose one with `--api <address>`.

`--root` or `--no-api` (equivalently `--api=off`) skips discovery and opens the
file-based TUI. `--root` and `--api` cannot be combined, because an attached TUI
shows the daemon's roots. `--api` takes a unix socket path, or a loopback
`host:port` (`127.0.0.1`, `[::1]` or `localhost`). Any other address is
refused, so the token never leaves the machine.

When attached, reads and the live event stream go over the API, ACP tabs go
through the session relay, and every write (`:stop`, `:start`, `:wolf`,
Inbox answers, `:session`, …) is an API call. A refused action shows the same
message the web GUI gives. `:concierge` summons the concierge through
`POST /agents/concierge/summon` and opens its tab through the relay.

An attached `orch tui` also tells the daemon which terminal it runs in
(`POST /api/v1/tui-clients`, renewed every 15 s while it is attached). The
daemon then opens its terminal tabs (`:session`, `:orch`, `:workspace`,
concierge `ix-` sandboxes, the host wolf) in that terminal, the one of the
most recently attached TUI, even though a background daemon usually has no
terminal of its own. With no TUI attached it falls back to its own
environment, then to `terminal:` in `~/.config/workingman/settings.yaml`.
If reporting fails, `orch tui` prints a warning when it exits. See
[explanation/terminal-tabs.md § Which terminal](../explanation/terminal-tabs.md#which-terminal).

## The API token

Every API request needs the bearer token in `~/.workingman/api/token`. The
daemon creates the file when the API starts. You can also create it ahead of
time with `orch api token` (or `orch setup`). With `--api`, `orch tui` takes
the token from the first of these that is set:

1. `--api-token <token>`
2. `--api-token-file <file>`
3. `$WORKINGMAN_API_TOKEN`
4. the token file beside the socket (`<dir of api.sock>/api/token`). For a
   loopback address, this is `~/.workingman/api/token`.

A discovered daemon needs no flags: `orch tui` uses the token file named in
the daemon's registry record.

`orch api token --rotate` replaces the token. The running daemon picks the new
one up, and clients holding the old one get 401 from their next request. A TUI
that gets 401 says so and points at `orch api token`. Restart it to read the
new token.

## And the launchd service?

That is the brew service above ([run-as-service.md](run-as-service.md)). The
retired `orch service install` agent, `com.workingman.orch`, ran
`orch daemon --require-ac` without the private ssh-agent; if one is left over,
remove it with `orch service uninstall`.
