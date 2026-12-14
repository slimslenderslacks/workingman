#!/usr/bin/env bash
# start.sh — start the orch daemon in the background, bound to a private
# ssh-agent, and return. Attach with `orch tui` (or `orch gui`); stop it with
# `start.sh --stop` (workingman-start --stop).
#
# How the background run works: after the one-time setup below (build, sbx
# restart, gateway wait), start.sh re-runs itself under nohup as a detached
# *supervisor* (_WORKINGMAN_SUPERVISE=1). The supervisor runs `orch daemon` in
# the foreground, takes over ownership of the private ssh-agent, and when the
# daemon exits (SIGTERM from --stop, or a crash) kills the agent and removes
# its socket dir. The launching start.sh waits for the daemon's startup line,
# prints how to attach, and exits without touching the agent. Files:
#
#   ~/.workingman/start.pid   supervisor pid (what --stop signals)
#   ~/orch/start.log          supervisor + daemon stderr (previous run: start.log.prev)
#   ~/orch/daemon.log         the daemon's own log (beside --audit-log)
#
# The supervisor is the same shape a launchd job would take: one long-lived
# foreground process that owns the agent for the daemon's lifetime.
#
# Installed command names. These scripts run either from a workingman checkout
# (./start.sh etc., as today) or from a Homebrew install, which keeps the
# scripts under their own names in libexec and links them into bin:
#
#   bin (on PATH)              -> libexec script
#   workingman-start           -> start.sh
#   workingman-start-okta      -> start-okta.sh
#   workingman-start-personal  -> start-personal.sh
#   workingman-check-signing   -> check-signing.sh
#   workingman-check-ca        -> check-ca.sh
#   workingman-sbx-create      -> sbx-create.sh
#   workingman-sbx-rm          -> sbx-rm.sh
#   (none)                        ssh-agent-helper.sh (sourced, not run)
#
# The binaries orch, acp-wrapper, op-read and post-office go in bin under
# those names. The scripts resolve their own directory through symlinks, so
# they find each other in libexec. start.sh builds orch, acp-wrapper and
# op-read only in a source checkout (go.mod and cmd/ beside it) with go on
# PATH. Otherwise it uses $HERE/<name> if present, else <name> on PATH;
# ORCH_BIN and ORCH_ACP_WRAPPER override both (ORCH_OP_READ likewise, see
# ssh-agent-helper.sh). See docs/reference/setup-scripts.md.
set -euo pipefail

# Resolve this script's real directory through symlinks (a brew bin link
# points into libexec). Portable: macOS has no `readlink -f`.
src="${BASH_SOURCE[0]}"
while [ -L "$src" ]; do
  dir="$(cd -P "$(dirname "$src")" && pwd)"
  src="$(readlink "$src")"
  case "$src" in /*) ;; *) src="$dir/$src" ;; esac
done
HERE="$(cd -P "$(dirname "$src")" && pwd)"

PID_FILE="$HOME/.workingman/start.pid"
START_LOG="$HOME/orch/start.log"
SUPERVISE="${_WORKINGMAN_SUPERVISE:-0}"

# proc_alive PID: PID is a live, non-zombie process.
proc_alive() {
  local stat
  stat="$(ps -p "$1" -o stat= 2>/dev/null)" || return 1
  [ -n "$stat" ] && [ "${stat#Z}" = "$stat" ]
}

# running_supervisor: print the pid of a live supervisor from PID_FILE, or fail.
# The command check guards against a recycled pid.
running_supervisor() {
  local pid
  pid="$(cat "$PID_FILE" 2>/dev/null)" || return 1
  case "$pid" in '' | *[!0-9]*) return 1 ;; esac
  proc_alive "$pid" || return 1
  case "$(ps -p "$pid" -o command= 2>/dev/null)" in *start.sh*) ;; *) return 1 ;; esac
  printf '%s\n' "$pid"
}

# --stop: SIGTERM the supervisor, which stops orch daemon cleanly and then the
# private agent; wait for it. Needs no agent, so it runs before anything else.
# ACP sessions keep running, as on any daemon shutdown.
if [ "${1:-}" = "--stop" ]; then
  if ! pid="$(running_supervisor)"; then
    echo "start: no workingman daemon started by start.sh is running (no live pid in $PID_FILE)."
    if pgrep -fl 'orch daemon' 2>/dev/null; then
      echo "start: the orch daemon process(es) above were not started by start.sh; stop them with kill <pid>."
    fi
    exit 0
  fi
  echo "start: stopping workingman daemon (supervisor pid $pid)..."
  kill -TERM "$pid"
  stop_wait="${ORCH_STOP_WAIT:-60}"
  i=0
  while proc_alive "$pid"; do
    if [ "$i" -ge $((stop_wait * 2)) ]; then
      echo "start: error: supervisor $pid still running after ${stop_wait}s; see $START_LOG (kill -KILL $pid as a last resort; that leaves the private ssh-agent running)." >&2
      exit 1
    fi
    sleep 0.5
    i=$((i + 1))
  done
  echo "start: stopped."
  exit 0
fi

# --check-agent (or ORCH_CHECK_AGENT=1): verify the ssh-agent from
# SSH_AUTH_SOCK, print status, tear down an agent we own, and exit — no build, no sbx restart, no orch.
CHECK_AGENT="${ORCH_CHECK_AGENT:-0}"
if [ "${1:-}" = "--check-agent" ]; then
  CHECK_AGENT=1
  shift
fi

# Commit signing needs an SSH key held by an unattended ssh-agent (1Password's
# own agent needs a human to approve every signing operation). start.sh does not
# start or load one itself: start-okta.sh / start-personal.sh start a private
# agent, load the key from 1Password via op-read, export SSH_AUTH_SOCK and exec
# this script (the only 1Password dependency in workingman; see
# ssh-agent-helper.sh). Here we just require that agent's socket.
#
# When those scripts started the agent they also export ORCH_AGENT_PID and
# ORCH_AGENT_DIR, handing us ownership: we kill it and remove its socket dir on
# exit — unless we pass ownership on to the background supervisor, which then
# does so when the daemon exits. An agent that arrives without them (e.g.
# SSH_AUTH_SOCK exported by the user) is never killed.
AGENT_DIR="${ORCH_AGENT_DIR:-}"
AGENT_PID="${ORCH_AGENT_PID:-}"
ORCH_PID=""

cleanup() {
  trap - EXIT INT TERM
  if [ -n "$AGENT_PID" ]; then
    SSH_AGENT_PID="$AGENT_PID" ssh-agent -k >/dev/null 2>&1 || kill "$AGENT_PID" 2>/dev/null || true
  fi
  if [ -n "$AGENT_DIR" ]; then
    rm -rf "$AGENT_DIR"
  fi
  if [ "$SUPERVISE" = 1 ] && [ "$(cat "$PID_FILE" 2>/dev/null)" = "$$" ]; then
    rm -f "$PID_FILE"
  fi
}
# Signals during setup: exit (status 128+n), which runs the EXIT trap.
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

# Supervisor mode (internal; set by the launching start.sh below, never by
# hand): run orch daemon in the foreground and own the agent until it exits.
# The launcher has done all the setup and passes ORCH_BIN, ORCH_ACP_WRAPPER,
# ACP_IMAGE and ACP_KIT in the environment. nohup ignores SIGHUP, and as a
# background job of a non-interactive shell we also ignore SIGINT (a Ctrl-C in
# the launching terminal does not reach us); SIGTERM is the stop signal.
if [ "$SUPERVISE" = 1 ]; then
  mkdir -p "$(dirname "$PID_FILE")"
  echo "$$" > "$PID_FILE"
  echo "start: supervisor pid $$ starting orch daemon (ssh-agent $SSH_AUTH_SOCK${AGENT_PID:+, pid $AGENT_PID})"
  # --api=loopback serves the API and the web GUI on 127.0.0.1:7078 (`orch
  # gui`); `orch tui` discovers a loopback daemon too. Any other arguments go
  # to orch after the defaults, and the last value of a flag wins, so
  # `./start.sh --api=unix` or `--api-listen 127.0.0.1:0` overrides it.
  "$ORCH_BIN" daemon \
    --root ~/orch \
    --audit-log ~/orch/audit.log \
    --acp-kit "${ACP_KIT:-}" \
    --acp-image "${ACP_IMAGE:-}" \
    --acp-wrapper "$ORCH_ACP_WRAPPER" \
    --api=loopback \
    --concierge-dir-root ~/Desktop \
    --concierge-dir-root ~/dev \
    --concierge-dir-root ~/Documents \
    "$@" </dev/null &
  ORCH_PID=$!
  # Forward SIGTERM for a clean shutdown and preserve orch's exit status.
  trap 'kill -TERM "$ORCH_PID" 2>/dev/null || true' TERM
  rc=0
  wait "$ORCH_PID" || rc=$?
  # A forwarded signal interrupts `wait` early; keep waiting for the real status.
  while kill -0 "$ORCH_PID" 2>/dev/null; do
    wait "$ORCH_PID" || rc=$?
  done
  echo "start: orch daemon (pid $ORCH_PID) exited with status $rc; stopping the private ssh-agent"
  exit "$rc"
fi

# Refuse a second start before touching sandboxd: restarting it would rebind
# the running daemon's sandboxes to this run's agent (and stop them).
if [ "$CHECK_AGENT" != 1 ] && pid="$(running_supervisor)"; then
  echo "start: error: a workingman daemon is already running (supervisor pid $pid). Attach with \`orch tui\`, or stop it first with \`start.sh --stop\` (workingman-start --stop)." >&2
  exit 1
fi

# In a source checkout, rebuild orch, acp-wrapper and op-read so the running
# binaries always match HEAD. The daemon execs acp-wrapper fresh per session,
# so a stale binary here silently changes agent behaviour (commit signing,
# sandbox wiring) until someone remembers to `task build` — a footgun we hit
# more than once. go's build cache makes this near-instant when nothing
# changed. Abort on a build failure (set -e) rather than launch a stale
# binary; only skip when go isn't on PATH, where launching the prebuilt binary
# beats not starting at all. An installed copy (no go.mod/cmd/ beside it, e.g.
# Homebrew's libexec) has no source and just uses the prebuilt binaries.
if [ "$CHECK_AGENT" = 1 ]; then
  :
elif [ -f "$HERE/go.mod" ] && [ -d "$HERE/cmd" ]; then
  if command -v go >/dev/null 2>&1; then
    echo "building orch, acp-wrapper and op-read from source..."
    ( cd "$HERE" && go build -o orch ./cmd/orch && go build -o acp-wrapper ./cmd/acp-wrapper && go build -o op-read ./cmd/op-read )
  else
    echo "start: warning: go not found on PATH; launching prebuilt binaries (may be stale)" >&2
  fi
fi

# find_bin NAME: $HERE/NAME if executable (a checkout's build output), else
# NAME on PATH (Homebrew's bin), else nothing.
find_bin() {
  if [ -x "$HERE/$1" ]; then
    printf '%s\n' "$HERE/$1"
  else
    command -v "$1" 2>/dev/null || true
  fi
}

if [ -z "${SSH_AUTH_SOCK:-}" ] || [ ! -S "$SSH_AUTH_SOCK" ]; then
  echo "start: error: SSH_AUTH_SOCK is unset or not a socket; start via start-okta.sh or start-personal.sh (workingman-start-okta / workingman-start-personal when installed with Homebrew), which start the private ssh-agent and load the signing key." >&2
  exit 1
fi
if ! ssh-add -l >/dev/null 2>&1; then
  echo "start: error: the ssh-agent at $SSH_AUTH_SOCK has no keys (or is unreachable); commit signing needs the key loaded. Start via start-okta.sh or start-personal.sh (workingman-start-okta / workingman-start-personal)." >&2
  exit 1
fi
echo "start: using ssh-agent at $SSH_AUTH_SOCK${AGENT_PID:+ (pid $AGENT_PID)}; loaded key:"
ssh-add -l

if [ "$CHECK_AGENT" = 1 ]; then
  # Dry run for tests: report the agent, then exit (trap tears down an agent we own).
  echo "SSH_AUTH_SOCK=$SSH_AUTH_SOCK"
  echo "SSH_AGENT_PID=$AGENT_PID"
  exit 0
fi

# sbx exposes an SSH agent inside every sandbox at /run/ssh-agent.sock,
# proxied to whatever agent the *sandboxd daemon* was launched with — NOT the
# sbx client's and NOT a bind-mounted host socket (a macOS unix socket has no
# listener reachable across the Docker VM boundary). If sandboxd is already
# running under another agent, the commit agent's ssh-keygen sees the wrong
# keys and signing fails. Restart it so it adopts the private agent in
# SSH_AUTH_SOCK. This stops running sandboxes; they are recreated on demand, so
# it's safe at orchestrator startup.
# Failures are no longer swallowed: a sandboxd that did not restart (or came up
# without our SSH_AUTH_SOCK) makes every ssh push/sign fail later, so abort here
# with an actionable message instead.
if command -v sbx >/dev/null 2>&1; then
  sbx daemon stop >/dev/null 2>&1 || true
  if ! sbx daemon start -d >/dev/null 2>&1; then
    echo "start: error: 'sbx daemon start -d' failed; sandboxd is not bound to the private ssh-agent ($SSH_AUTH_SOCK). Fix sbx and re-run." >&2
    exit 1
  fi
  # Verify sandboxd is bound to the private agent (probes via a throwaway
  # sandbox) and, if sandboxd runs without our SSH_AUTH_SOCK, restarts it bound
  # to the private agent (--yes). Skip with ORCH_SKIP_AGENT_CHECK=1.
  if [ "${ORCH_SKIP_AGENT_CHECK:-0}" != 1 ] && [ -x "$HERE/check-signing.sh" ]; then
    if ! "$HERE/check-signing.sh" --yes; then
      echo "start: error: sandboxd does not forward the private ssh-agent; ssh push/signing would fail. Run check-signing.sh --yes (workingman-check-signing --yes), or set ORCH_SKIP_AGENT_CHECK=1 to ignore." >&2
      exit 1
    fi
  fi
fi

# Create every ACP sandbox from acp-kit's prebuilt image
# slimslenderslacks/claude-code-acp. It bakes the ACP bridge
# (claude-agent-acp), its claude-acp-client entrypoint and the `claude` shim,
# so the image is all an ACP sandbox needs: no acp-kit checkout on the host and
# no per-create `npm install`. The image is published on Docker Hub, and sbx
# creates with `--pull missing`, so the first create pulls it into the sandbox
# runtime's own image store and later creates reuse it offline. To run a
# locally built image instead, load it into that store (`sbx template load`,
# see docs/explanation/mcp-gateway.md#loading-the-image).
#
# The tag is acp-kit's IMAGE_VERSION, versioned independently of the bridge
# version its Dockerfile pins and bumped whenever anything baked into the
# image changes (0.90.0 adds the `claude` shim, so the interactive `claude`
# from `sbx run` also registers `okta-gateway` and drops the stock
# `mcp-gateway` MCP server, as claude-acp-client already does for ACP
# sessions). Only a NEW tag gets a new image; an already-cached tag is reused
# as-is, and existing sandboxes are not rebuilt when this changes (see
# docs/explanation/mcp-gateway.md).
#
# ACP_KIT optionally layers an sbx kit on top (`--acp-kit`), e.g. an acp-kit
# checkout under development. Its install step rewrites claude-acp-client, so a
# kit older than the image undoes the image's okta-gateway client; orch warns
# about a stale or image-mismatched kit at startup. Setting ACP_IMAGE="" (with
# no ACP_KIT) turns ACP off: agents fall back to terminal tabs running
# `sbx exec claude -p`.
export ACP_IMAGE="${ACP_IMAGE-slimslenderslacks/claude-code-acp:0.90.0}"
ACP_KIT="${ACP_KIT-}"

# Route every sandbox's MCP traffic through its own sub-gateway on the host's
# standalone-codemode gateway (see "MCP gateway" in README.md). Without a URL
# orch sets no MCP_URL, so claude-acp-client keeps the stock `mcp-gateway` MCP server
# instead of `okta-gateway`. The servers are the default set for a task with
# no static_mcps, and the workingman agent's starting set; wolf, task and
# workingman-agent gateways also get mcp-find/mcp-add over the whole catalog,
# so those agents can attach more servers (e.g. Slack) themselves.
# WORKINGMAN_AGENT_MCP_DYNAMIC=0 makes the workingman agent's gateway static;
# WORKINGMAN_MCP_GATEWAY_STATIC=1 makes every gateway static. Changing either
# recreates the persistent workingman-agent sandbox on its next launch.
# Set WORKINGMAN_MCP_GATEWAY_URL="" to turn the gateway off.
export WORKINGMAN_MCP_GATEWAY_URL="${WORKINGMAN_MCP_GATEWAY_URL-http://localhost:3333}"
export WORKINGMAN_MCP_GATEWAY_SERVERS="${WORKINGMAN_MCP_GATEWAY_SERVERS-github}"
export WORKINGMAN_AGENT_MCP_DYNAMIC="${WORKINGMAN_AGENT_MCP_DYNAMIC-1}"
# The gateway listens only after attaching its whole catalog, so right after
# a restart it refuses connections for a while. orch relaunches agents (a
# blocked project's wolf, say) as soon as it starts, so wait for the gateway
# here rather than have those agents come up without it. acp-wrapper also
# waits (--mcp-gateway-wait) and fails a launch rather than run without it.
if [ "$CHECK_AGENT" != 1 ] && [ -n "$WORKINGMAN_MCP_GATEWAY_URL" ]; then
  gw_health="${WORKINGMAN_MCP_GATEWAY_URL%/}/healthz"
  gw_wait="${WORKINGMAN_MCP_GATEWAY_WAIT:-120}"
  waited=0
  until curl -fsS -m 3 -o /dev/null "$gw_health" 2>/dev/null; do
    if [ "$waited" -eq 0 ]; then
      echo "start: waiting up to ${gw_wait}s for the MCP gateway at $gw_health (start standalone-codemode's bin/gateway)..." >&2
    fi
    if [ "$waited" -ge "$gw_wait" ]; then
      echo "start: warning: MCP gateway still not answering at $gw_health after ${gw_wait}s;" >&2
      echo "start: agents will wait for it at launch and fail if it never comes up." >&2
      break
    fi
    sleep 2
    waited=$((waited + 2))
  done
  if [ "$waited" -gt 0 ] && [ "$waited" -lt "$gw_wait" ]; then
    echo "start: MCP gateway ready after ${waited}s" >&2
  fi
fi

# orch reads WORKINGMAN_EXTRA_CA_CERTS (the per-laptop VPN root, see
# docs/explanation/sandbox-custom-ca.md) itself, so it needs no flag here; just echo it.
# Say which image, kit and gateway this run uses: the usual answer to "why does
# a sandbox have mcp-gateway instead of okta-gateway" is one of these three.
echo "start: acp-image=${ACP_IMAGE:-<none>} acp-kit=${ACP_KIT:-<none>} mcp-gateway-url=${WORKINGMAN_MCP_GATEWAY_URL:-<none: sandboxes keep mcp-gateway>} mcp-gateway-servers=${WORKINGMAN_MCP_GATEWAY_SERVERS:-<none>} workingman-agent-mcp-dynamic=$WORKINGMAN_AGENT_MCP_DYNAMIC extra-ca-certs=${WORKINGMAN_EXTRA_CA_CERTS:-<none>}" >&2

ORCH_BIN="${ORCH_BIN:-$(find_bin orch)}"
ORCH_ACP_WRAPPER="${ORCH_ACP_WRAPPER:-$(find_bin acp-wrapper)}"
for b in "orch:$ORCH_BIN" "acp-wrapper:$ORCH_ACP_WRAPPER"; do
  if [ -z "${b#*:}" ] || [ ! -x "${b#*:}" ]; then
    echo "start: error: ${b%%:*} not found (not in $HERE, not on PATH); install workingman with Homebrew, or build it with 'task build' in a checkout." >&2
    exit 1
  fi
done

# Launch the supervisor detached (see the header): nohup + background job, so
# closing this terminal or pressing Ctrl-C here does not reach it. Arguments go
# through to orch daemon. Ownership of the private agent moves to the
# supervisor, so clear ours first: from here on our EXIT trap leaves it alone.
mkdir -p "$(dirname "$START_LOG")" "$(dirname "$PID_FILE")"
if [ -f "$START_LOG" ]; then mv -f "$START_LOG" "$START_LOG.prev"; fi
AGENT_PID=""
AGENT_DIR=""
_WORKINGMAN_SUPERVISE=1 ACP_KIT="$ACP_KIT" ORCH_BIN="$ORCH_BIN" ORCH_ACP_WRAPPER="$ORCH_ACP_WRAPPER" \
  nohup "$HERE/start.sh" "$@" </dev/null >"$START_LOG" 2>&1 &
SUP_PID=$!

# Wait for orch daemon's startup line ("orch daemon: running as pid …"), which
# it prints once the API is listening, or for the supervisor to die.
start_wait="${ORCH_START_WAIT:-60}"
i=0
until grep -q '^orch daemon: running as pid' "$START_LOG" 2>/dev/null; do
  if ! proc_alive "$SUP_PID"; then
    echo "start: error: orch daemon failed to start; last lines of $START_LOG:" >&2
    tail -n 20 "$START_LOG" >&2 || true
    exit 1
  fi
  if [ "$i" -ge $((start_wait * 2)) ]; then
    echo "start: error: orch daemon has not reported ready after ${start_wait}s; it is still running (supervisor pid $SUP_PID). See $START_LOG, and stop it with \`start.sh --stop\` if it is stuck." >&2
    exit 1
  fi
  sleep 0.5
  i=$((i + 1))
done

grep '^orch daemon: running as pid' "$START_LOG" | tail -n 1
echo "start: workingman daemon running in the background (supervisor pid $SUP_PID, log $START_LOG)."
echo "start:   attach:  $ORCH_BIN tui     (web GUI: $ORCH_BIN gui)"
echo "start:   stop:    $HERE/start.sh --stop     (workingman-start --stop)"
exit 0
