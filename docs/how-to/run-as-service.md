# Run workingman as a service (macOS launchd)

```sh
orch setup --ssh-key-ref 'op://<vault>/SSH github/private key?ssh-format=openssh' \
           --ssh-atko-key-ref 'op://<vault>/SSH github okta/private key?ssh-format=openssh'   # once; or none
post-office setup                  # once (orch setup runs it too)
brew services start workingman     # start now and at every login
brew services info workingman      # is it running?
brew services restart workingman
brew services stop workingman
```

`brew services start workingman` runs `workingman-service` (service.sh)
under launchd with KeepAlive. That one foreground process owns everything the
daemon needs, for as long as it runs:

1. **post-office** (`post-office serve --listen 127.0.0.1:7077`), started first
   because the MCP gateway attaches post-office while it starts up;
2. the **launch config** `orch setup` wrote, `~/.workingman/daemon.yaml`: the
   1Password references of the signing keys and the extra CA bundle
   ([setup.md § daemon.yaml](setup.md#daemonyaml));
3. a **private ssh-agent** holding the signing keys, loaded straight from
   1Password with op-read ([ssh-signing.md](ssh-signing.md));
4. the one-time **setup**: sandboxd restarted bound to that agent,
   `workingman-check-signing --yes`, a wait for the MCP gateway;
5. **`orch daemon`**, with the API on loopback, so `orch tui` and `orch gui-login`
   attach with no flags.

Everything it prints, and what post-office and the daemon print, goes to
`$(brew --prefix)/var/log/workingman/workingman.log`; the daemon's own log is
`~/orch/daemon.log`. The flags, variables and files are in
[reference/setup-scripts.md § service.sh](../reference/setup-scripts.md#servicesh).

launchd gives the job no login shell: PATH is the formula's (service.sh adds
the usual tool directories), nothing from your shell profile is set, and
there is no `OP_SERVICE_ACCOUNT_TOKEN`, so op-read takes the 1Password token
from the keychain item `workingman:service_account`
([ssh-signing.md § 2](ssh-signing.md#2-store-the-service-account-token)).
Anything per-laptop therefore belongs in daemon.yaml, never in the
environment.

The same goes for the terminal: the service's daemon has none of the
variables that say which terminal you use, so it opens terminal tabs
(`:session`, concierge `ix-` sandboxes, the host wolf) in the terminal of
the most recently attached `orch tui`, which reports it when it attaches.
With no TUI attached, set `terminal: ghostty` (or `wezterm`, `kitty`, `rex`)
in `~/.config/workingman/settings.yaml`, or tab launches fail with
`don't know how to open a terminal tab: no TUI is attached …`.
`orch status` shows the terminal last chosen and where it came from
([explanation/terminal-control.md § Which terminal](../explanation/terminal-control.md#which-terminal)).

## When something exits

A Homebrew formula has one service, so post-office and the daemon share one
launchd job, and launchd restarts the whole job when service.sh exits:

- **The daemon exits** (a crash, or any exit service.sh did not ask for):
  service.sh stops post-office and the agent and exits with the daemon's
  status. launchd starts the job again after its throttle interval (10s), so
  the new daemon gets a fresh agent, a sandboxd bound to it and a checked
  gateway, exactly as at login.
- **post-office exits**: service.sh restarts just post-office, after 5s,
  doubling up to 5 minutes while it keeps failing (no token from
  `post-office setup`, say). It holds no agent state, so the daemon keeps
  running, and sandboxd, whose restart stops every sandbox, is left alone.
- **`brew services stop`** (SIGTERM): service.sh stops the daemon, then
  post-office (which lets blocked tool calls finish; the formula gives the job
  60s), then kills the agent. ACP sessions keep running, as on any daemon
  shutdown, and the next daemon reconnects to them, though their sandboxes
  can't sign until it is back.

Rotating the post-office token (`post-office setup --rotate`, or `orch setup`
fixing a drifted vault copy) restarts the job with `launchctl kickstart -k`,
so it restarts the daemon too.

## What the formula declares

The formula lives in slimslenderslacks/homebrew-tap (`Formula/workingman.rb`).
Its install step links the scripts into `bin` as `workingman-<name>` and its
service runs `workingman-service`:

```ruby
scripts = %w[service check-signing check-ca sbx-create sbx-rm]
libexec.install scripts.map { |s| "#{s}.sh" }, "ssh-agent-helper.sh"
scripts.each { |s| bin.install_symlink libexec/"#{s}.sh" => "workingman-#{s}" }
pkgshare.install "examples"

service do
  run [opt_bin/"workingman-service"]
  keep_alive true
  throttle_interval 10
  stop_timeout 60
  working_dir Dir.home
  environment_variables PATH: std_service_path_env
  log_path var/"log/workingman/workingman.log"
  error_log_path var/"log/workingman/workingman.log"
end
```

## Run it from a checkout

`scripts/service.sh` in a terminal does the same in the foreground, after
rebuilding the binaries; Ctrl-C stops it. Arguments go to `orch daemon` after
its defaults, so `scripts/service.sh --require-ac` pauses on battery. Variables set
inline override daemon.yaml, for example
`ORCH_SSH_KEY_REF='op://…' scripts/service.sh`. It replaces a workingman that is
already running: it stops the brew service (`brew services stop workingman`;
start it again afterwards with `brew services start workingman`), another
service.sh, and a leftover orch daemon or post-office.

## Run the bare daemon

To run `orch daemon` without the service (no post-office, no private
ssh-agent, no gateway defaults), point it at a root and attach with `orch tui`
from another terminal:

```sh
mkdir -p ~/orch
orch daemon --root ~/orch --audit-log ~/orch/audit.log
```

Repeat `--root` for multiple trees. Watch the audit log in another shell:

```sh
tail -f ~/orch/audit.log
```

orch provisions each project's workspace with `wsp` at
`~/dev/workspaces/<branch>/`. The project's repos must be in wsp's registry
before the planning step finishes. orch adds missing `org`/`name` repos
itself, or you can add them by hand:

```sh
wsp registry add git@github.com:<org>/<repo>.git
```

### No wsp yet? Use stub mode

To try the orchestration without wsp or repos to clone:

```sh
orch daemon --root ~/orch --workspace-manager=stub
```

Task and commit agents then run in `$TMPDIR/orch-workspaces/<branch>/`, empty
directories the daemon creates on demand. The project and planning agents are
unaffected, because they don't need a wsp workspace.

## `orch service` is retired

`orch service install` used to write a second LaunchAgent,
`com.workingman.orch`, that ran `orch daemon --require-ac` directly: no
private ssh-agent, so commit signing failed, and none of the gateway setup.
There is now one way to run the daemon under launchd, the brew service.
`orch service install` prints how to use it and exits 2. `orch service
status` says whether the brew service and a leftover `com.workingman.orch`
are loaded (exit 3 if the brew service is not, or a leftover exists), and
`orch service uninstall` boots out and removes the leftover. A leftover plist
runs `orch --headless …`, which still works but warns; remove it rather than
run two daemons.

## Pause on battery: `--require-ac`

`--require-ac` is off by default, for the brew service and for a plain
`orch daemon`, and does nothing off macOS. To turn it on, pass it after
`scripts/service.sh` (the brew service's command line is the formula's). It polls `pmset -g batt` every 30s. **On battery the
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
