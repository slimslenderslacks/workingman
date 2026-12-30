#!/usr/bin/env bash
# service.sh (workingman-service) — run workingman in the foreground: the
# private ssh-agent, post-office and `orch daemon`, all owned by this one
# process until it gets SIGTERM.
#
# It is the Homebrew formula's service (`brew services start workingman`
# runs it under launchd with KeepAlive), and in a source checkout you run it
# in a terminal (`scripts/service.sh`, Ctrl-C to stop). Either way, attach with
# `orch tui` (or `orch gui-login`). In order, it:
#
#   1. replaces a workingman that is already running: stops the brew service
#      (unless this is it), another service.sh (~/.workingman/service.pid), and
#      a leftover orch daemon or post-office (e.g. from the retired start.sh);
#   2. in a source checkout, rebuilds orch, acp-wrapper, op-read and post-office;
#   3. starts post-office (`post-office serve --listen 127.0.0.1:7077`) first,
#      because the MCP gateway attaches it at its own startup;
#   4. reads the launch config `orch setup` wrote (~/.workingman/daemon.yaml,
#      through `orch setup --print-env`): the 1Password references of the
#      signing keys and the extra CA bundle. Variables already set in the
#      environment win, so ORCH_SSH_KEY_REF=… scripts/service.sh still overrides;
#   5. starts the private ssh-agent and loads the keys with op-read
#      (ssh-agent-helper.sh), exporting SSH_AUTH_SOCK and ORCH_SSH_*_PUB;
#   6. restarts sandboxd bound to that agent, verifies it (check-signing.sh
#      --yes) and waits for the MCP gateway;
#   7. runs `orch daemon` and supervises both children.
#
# Crashes (one launchd job owns both servers, and launchd restarts the whole
# job when this process exits):
#
#   - orch daemon exits (crash, or any exit we did not ask for): stop
#     post-office and the agent and exit with the daemon's status. launchd then
#     reruns everything, so the restarted daemon gets a fresh agent, a sandboxd
#     bound to it and a checked gateway, as on a first start.
#   - post-office exits: restart just post-office, after a delay that starts at
#     ORCH_SERVICE_PO_DELAY (5s) and doubles up to 300s while it keeps failing
#     (it resets once a run lasts 60s). post-office holds no agent state, so
#     there is no reason to stop the daemon, or to restart sandboxd (which
#     stops every running sandbox), for it.
#   - SIGTERM or SIGINT (`brew services stop`, Ctrl-C): stop orch daemon and
#     post-office, wait for both, kill the agent, exit 0. ACP sessions keep
#     running, as on any daemon shutdown, and the next daemon reconnects.
#
# launchd gives the job no login shell: PATH is whatever the plist sets
# (Homebrew's std_service_path_env), and there is no OP_SERVICE_ACCOUNT_TOKEN,
# so op-read takes the token from the keychain, as it does from a terminal.
# The usual tool directories are appended to PATH below in case the plist's is
# shorter.
#
# Installed command names. The scripts run either from a workingman checkout
# (scripts/service.sh etc.) or from a Homebrew install, which keeps them under their
# own names in libexec and links them into bin:
#
#   bin (on PATH)              -> libexec script
#   workingman-service         -> service.sh
#   workingman-check-signing   -> check-signing.sh
#   workingman-check-ca        -> check-ca.sh
#   workingman-sbx-create      -> sbx-create.sh
#   workingman-sbx-rm          -> sbx-rm.sh
#   (none)                        ssh-agent-helper.sh (sourced, not run)
#
# The binaries orch, acp-wrapper, op-read and post-office go in bin under
# those names. The scripts resolve their own directory through symlinks, so
# they find each other in libexec. Binaries: ORCH_BIN, ORCH_ACP_WRAPPER,
# ORCH_POST_OFFICE (and ORCH_OP_READ, see ssh-agent-helper.sh) if set, else
# $BIN_DIR/<name> if executable (the checkout's bin/, i.e. the build output,
# when run as scripts/service.sh in a checkout; else the scripts' own
# directory, e.g. libexec), else <name> on PATH.
# See docs/reference/setup-scripts.md.
#
# Usage:
#   service.sh [<orch daemon flags>...]   run until SIGTERM / Ctrl-C
#   service.sh --check-agent              load the keys into a private agent,
#                                         print its status, tear it down, exit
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
# In a checkout the scripts live in scripts/ and the build output in bin/ at
# the checkout root (go.mod and cmd/ one level up); in an installed copy (e.g.
# Homebrew's libexec) the binaries sit beside the scripts. BIN_DIR is where
# find_bin (and ssh-agent-helper.sh's op-read lookup) looks first.
CHECKOUT=""
if [ -f "$HERE/../go.mod" ] && [ -d "$HERE/../cmd" ]; then
  CHECKOUT="$(cd -P "$HERE/.." && pwd)"
fi
BIN_DIR="$HERE"
[ -z "$CHECKOUT" ] || BIN_DIR="$CHECKOUT/bin"

# launchd's PATH may lack Homebrew, Docker's sbx or ocm; append what exists.
for d in /opt/homebrew/bin /usr/local/bin "$HOME/.docker/bin" "$HOME/.local/bin" /usr/bin /bin /usr/sbin /sbin; do
  case ":${PATH:-}:" in *":$d:"*) ;; *) [ -d "$d" ] && PATH="${PATH:+$PATH:}$d" ;; esac
done
export PATH

PID_FILE="$HOME/.workingman/service.pid"
PO_LISTEN="127.0.0.1:7077"

log() { printf 'service: %s\n' "$*"; }
err() { printf 'service: error: %s\n' "$*" >&2; }

CHECK_AGENT=0
if [ "${1:-}" = "--check-agent" ]; then
  CHECK_AGENT=1
  shift
fi

# proc_alive PID: PID is a live, non-zombie process.
proc_alive() {
  local stat
  stat="$(ps -p "$1" -o stat= 2>/dev/null)" || return 1
  [ -n "$stat" ] && [ "${stat#Z}" = "$stat" ]
}

# running_service: print the pid of another live service.sh from PID_FILE, or
# fail. The command check guards against a recycled pid.
running_service() {
  local pid
  pid="$(cat "$PID_FILE" 2>/dev/null)" || return 1
  case "$pid" in '' | *[!0-9]* | "$$") return 1 ;; esac
  proc_alive "$pid" || return 1
  case "$(ps -p "$pid" -o command= 2>/dev/null)" in *service.sh* | *workingman-service*) ;; *) return 1 ;; esac
  printf '%s\n' "$pid"
}

ORCH_PID=""
PO_PID=""
STOPPING=0
SLEEP_PID=""

# stop_child PID NAME: SIGTERM PID and wait for it.
stop_child() {
  [ -n "$1" ] || return 0
  kill -TERM "$1" 2>/dev/null || return 0
  local rc=0
  wait "$1" 2>/dev/null || rc=$?
  # A signal can interrupt `wait`; keep waiting for the real exit.
  while kill -0 "$1" 2>/dev/null; do
    wait "$1" 2>/dev/null || rc=$?
  done
  log "$2 (pid $1) stopped (status $rc)"
}

cleanup() {
  trap - EXIT INT TERM
  stop_child "$ORCH_PID" "orch daemon"
  stop_child "$PO_PID" post-office
  if declare -F _agent_cleanup >/dev/null; then
    _agent_cleanup
  fi
  if [ "$(cat "$PID_FILE" 2>/dev/null)" = "$$" ]; then
    rm -f "$PID_FILE"
  fi
}
trap cleanup EXIT
# During setup a signal just exits (128+n); the EXIT trap stops what started.
trap 'exit 130' INT
trap 'exit 143' TERM

# The private ssh-agent helpers (start_private_agent, _agent_cleanup); see
# ssh-agent-helper.sh. cleanup() above tears the agent down.
# shellcheck source=SCRIPTDIR/ssh-agent-helper.sh
. "$HERE/ssh-agent-helper.sh"

# stop_pid PID NAME: SIGTERM a process we did not start and wait for it to go
# (ORCH_STOP_WAIT seconds, default 60), then SIGKILL it.
stop_pid() {
  local i=0 wait_s="${ORCH_STOP_WAIT:-60}"
  proc_alive "$1" || return 0
  log "stopping $2 (pid $1)"
  kill -TERM "$1" 2>/dev/null || return 0
  while proc_alive "$1"; do
    if [ "$i" -ge $((wait_s * 2)) ]; then
      log "warning: $2 (pid $1) still running after ${wait_s}s; killing it" >&2
      kill -KILL "$1" 2>/dev/null || true
      sleep 1
      break
    fi
    sleep 0.5
    i=$((i + 1))
  done
}

# brew_job_label: print the label of the loaded brew launchd job for
# workingman, or fail. Older Homebrew uses homebrew.mxcl.<name>.
brew_job_label() {
  local l
  for l in sh.brew.workingman homebrew.mxcl.workingman; do
    if launchctl print "gui/$(id -u)/$l" >/dev/null 2>&1; then
      printf '%s\n' "$l"
      return 0
    fi
  done
  return 1
}

# replace_running: stop whatever workingman is already running so this run
# takes over: the brew launchd job (unless that is us), another service.sh,
# and leftovers it does not own (an orch daemon from the retired start.sh and
# its supervisor, a post-office on PO_LISTEN). This has to happen before
# sandboxd is touched: restarting it rebinds the running daemon's sandboxes to
# this run's agent.
replace_running() {
  local label pid ppid cmd pcmd
  # The brew job first: it has KeepAlive, so killing its process alone would
  # just have launchd start it again.
  if label="$(brew_job_label)" && [ "${XPC_SERVICE_NAME:-}" != "$label" ]; then
    log "stopping the brew service ($label) so this run replaces it"
    if ! brew services stop workingman >/dev/null 2>&1; then
      launchctl bootout "gui/$(id -u)/$label" 2>/dev/null || true
    fi
    if brew_job_label >/dev/null; then
      err "could not stop the brew service ($label); run \`brew services stop workingman\` and retry."
      exit 1
    fi
  fi
  if pid="$(running_service)"; then
    stop_pid "$pid" "the running service.sh"
  fi
  # Leftover orch daemons on this root (e.g. started by the retired start.sh).
  # Stop a start.sh supervisor first, so it does not restart the daemon.
  while read -r pid ppid cmd; do
    case "$cmd" in *orch\ daemon\ *--root\ "$HOME/orch"\ * | *orch\ daemon\ *--root\ "$HOME/orch") ;; *) continue ;; esac
    pcmd="$(ps -p "$ppid" -o command= 2>/dev/null || true)"
    case "$pcmd" in *start.sh*) stop_pid "$ppid" "start.sh supervisor" ;; esac
    stop_pid "$pid" "orch daemon"
  done < <(ps -axo pid=,ppid=,command=)
  # A post-office still listening on PO_LISTEN (this run's would fail to bind).
  for pid in $(lsof -nP -iTCP:"${PO_LISTEN##*:}" -sTCP:LISTEN -t 2>/dev/null || true); do
    case "$(ps -p "$pid" -o command= 2>/dev/null)" in *post-office\ serve*) stop_pid "$pid" post-office ;; esac
  done
}

# Take over from a running instance before touching sandboxd.
if [ "$CHECK_AGENT" != 1 ]; then
  replace_running
  mkdir -p "$(dirname "$PID_FILE")"
  echo "$$" > "$PID_FILE"
fi

# In a source checkout, rebuild the binaries so the running ones always match
# HEAD. The daemon execs acp-wrapper fresh per session, so a stale binary
# silently changes agent behaviour (commit signing, sandbox wiring) until
# someone remembers to `task build`. go's build cache makes this near-instant
# when nothing changed. Abort on a build failure (set -e) rather than launch a
# stale binary; only skip when go isn't on PATH. An installed copy (no
# go.mod/cmd/ one level up, e.g. Homebrew's libexec) just uses the prebuilt ones.
if [ "$CHECK_AGENT" != 1 ] && [ -n "$CHECKOUT" ]; then
  if command -v go >/dev/null 2>&1; then
    log "building orch, acp-wrapper, op-read and post-office from source..."
    ( cd "$CHECKOUT" && for b in orch acp-wrapper op-read post-office; do go build -o "bin/$b" "./cmd/$b"; done )
  else
    log "warning: go not found on PATH; launching prebuilt binaries (may be stale)" >&2
  fi
fi

# find_bin NAME: $BIN_DIR/NAME if executable (a checkout's bin/, or
# Homebrew's libexec), else NAME on PATH (Homebrew's bin), else nothing.
find_bin() {
  if [ -x "$BIN_DIR/$1" ]; then
    printf '%s\n' "$BIN_DIR/$1"
  else
    command -v "$1" 2>/dev/null || true
  fi
}

ORCH_BIN="${ORCH_BIN:-$(find_bin orch)}"
ORCH_ACP_WRAPPER="${ORCH_ACP_WRAPPER:-$(find_bin acp-wrapper)}"
ORCH_POST_OFFICE="${ORCH_POST_OFFICE:-$(find_bin post-office)}"
need=("orch:$ORCH_BIN")
[ "$CHECK_AGENT" = 1 ] || need+=("acp-wrapper:$ORCH_ACP_WRAPPER" "post-office:$ORCH_POST_OFFICE")
for b in "${need[@]}"; do
  if [ -z "${b#*:}" ] || [ ! -x "${b#*:}" ]; then
    err "${b%%:*} not found (not in $BIN_DIR, not on PATH); install workingman with Homebrew, or build it with 'task build' in a checkout."
    exit 1
  fi
done

# post-office: start it now, and restart it (with backoff) whenever it exits.
PO_DELAY_MIN="${ORCH_SERVICE_PO_DELAY:-5}"
PO_DELAY="$PO_DELAY_MIN"
PO_STARTED=0
PO_RESTART_AT=0
start_post_office() {
  "$ORCH_POST_OFFICE" serve --listen "$PO_LISTEN" </dev/null &
  PO_PID=$!
  PO_STARTED=$SECONDS
  log "post-office started (pid $PO_PID, $PO_LISTEN)"
}
# check_post_office: notice a post-office exit and schedule or do its restart.
check_post_office() {
  if [ -n "$PO_PID" ]; then
    kill -0 "$PO_PID" 2>/dev/null && return 0
    local rc=0
    wait "$PO_PID" 2>/dev/null || rc=$?
    if [ $((SECONDS - PO_STARTED)) -ge 60 ]; then PO_DELAY="$PO_DELAY_MIN"; fi
    log "post-office (pid $PO_PID) exited with status $rc; restarting it in ${PO_DELAY}s (if it says there is no token, run \`post-office setup\`)" >&2
    PO_PID=""
    PO_RESTART_AT=$((SECONDS + PO_DELAY))
    PO_DELAY=$((PO_DELAY * 2))
    [ "$PO_DELAY" -le 300 ] || PO_DELAY=300
  elif [ "$SECONDS" -ge "$PO_RESTART_AT" ]; then
    start_post_office
  fi
}
[ "$CHECK_AGENT" = 1 ] || start_post_office

# The launch config. Values already in the environment win over the file.
saved_key="${ORCH_SSH_KEY_REF:-}" saved_atko="${ORCH_SSH_ATKO_KEY_REF:-}" saved_ca="${WORKINGMAN_EXTRA_CA_CERTS:-}" saved_repos="${WORKINGMAN_GITHUB_REPOS:-}"
if ! launch_env="$("$ORCH_BIN" setup --print-env)"; then
  err "could not read the launch config (orch setup --print-env failed; see above). Fix or remove ~/.workingman/daemon.yaml and re-run orch setup."
  exit 1
fi
eval "$launch_env"
[ -z "$saved_key" ] || ORCH_SSH_KEY_REF="$saved_key"
[ -z "$saved_atko" ] || ORCH_SSH_ATKO_KEY_REF="$saved_atko"
[ -z "$saved_ca" ] || WORKINGMAN_EXTRA_CA_CERTS="$saved_ca"
[ -z "$saved_repos" ] || WORKINGMAN_GITHUB_REPOS="$saved_repos"
if [ -z "${ORCH_SSH_KEY_REF:-}" ]; then
  err "no signing key reference: daemon.yaml has no ssh_key_ref. Run \`orch setup --ssh-key-ref 'op://<vault>/SSH github/private key?ssh-format=openssh' --ssh-atko-key-ref 'op://<vault>/SSH github okta/private key?ssh-format=openssh'\` (or --ssh-atko-key-ref none), then restart."
  exit 1
fi
export ORCH_SSH_KEY_REF
# Unset means no atko identity (ssh-agent-helper.sh says so at startup).
export ORCH_SSH_ATKO_KEY_REF="${ORCH_SSH_ATKO_KEY_REF:-none}"
if [ -n "${WORKINGMAN_EXTRA_CA_CERTS:-}" ]; then export WORKINGMAN_EXTRA_CA_CERTS; fi
if [ -n "${WORKINGMAN_GITHUB_REPOS:-}" ]; then export WORKINGMAN_GITHUB_REPOS; fi
log "ssh_key_ref=$ORCH_SSH_KEY_REF ssh_atko_key_ref=$ORCH_SSH_ATKO_KEY_REF extra_ca_certs=${WORKINGMAN_EXTRA_CA_CERTS:-<none>}"

# The private ssh-agent, holding the keys; cleanup() kills it on any exit.
start_private_agent

if [ "$CHECK_AGENT" = 1 ]; then
  # Dry run for tests: report the agent, then exit (cleanup tears it down).
  echo "SSH_AUTH_SOCK=$SSH_AUTH_SOCK"
  echo "SSH_AGENT_PID=$_agent_pid"
  exit 0
fi

# sbx exposes an SSH agent inside every sandbox at /run/ssh-agent.sock,
# proxied to whatever agent the *sandboxd daemon* was launched with — NOT the
# sbx client's and NOT a bind-mounted host socket (a macOS unix socket has no
# listener reachable across the Docker VM boundary). If sandboxd is already
# running under another agent, the commit agent's ssh-keygen sees the wrong
# keys and signing fails. Restart it so it adopts the private agent in
# SSH_AUTH_SOCK. This stops running sandboxes; they are recreated on demand,
# so it's safe at startup. A sandboxd that did not restart makes every
# signature fail later, so abort here with an actionable message instead.
if command -v sbx >/dev/null 2>&1; then
  sbx daemon stop >/dev/null 2>&1 || true
  if ! sbx daemon start -d >/dev/null 2>&1; then
    err "'sbx daemon start -d' failed; sandboxd is not bound to the private ssh-agent ($SSH_AUTH_SOCK). Fix sbx and restart."
    exit 1
  fi
  # Verify sandboxd forwards the private agent (probes via a throwaway
  # sandbox), restarting it bound to the agent if not (--yes). Skip with
  # ORCH_SKIP_AGENT_CHECK=1.
  if [ "${ORCH_SKIP_AGENT_CHECK:-0}" != 1 ] && [ -x "$HERE/check-signing.sh" ]; then
    if ! "$HERE/check-signing.sh" --yes; then
      err "sandboxd does not forward the private ssh-agent; commit signing would fail. Run workingman-check-signing --yes, or set ORCH_SKIP_AGENT_CHECK=1 to ignore."
      exit 1
    fi
  fi
else
  log "warning: sbx not found on PATH ($PATH); sandboxd was not bound to the private agent" >&2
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
# codemode gateway (see "MCP gateway" in README.md). Without a URL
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
# The gateway listens only after attaching its whole catalog (post-office
# included, which is why post-office started first), so right after a restart
# or a login it refuses connections for a while. orch relaunches agents (a
# blocked project's wolf, say) as soon as it starts, so wait for the gateway
# here rather than have those agents come up without it. acp-wrapper also
# waits (--mcp-gateway-wait) and fails a launch rather than run without it.
if [ -n "$WORKINGMAN_MCP_GATEWAY_URL" ]; then
  gw_health="${WORKINGMAN_MCP_GATEWAY_URL%/}/healthz"
  gw_wait="${WORKINGMAN_MCP_GATEWAY_WAIT:-120}"
  waited=0
  until curl -fsS -m 3 -o /dev/null "$gw_health" 2>/dev/null; do
    if [ "$waited" -eq 0 ]; then
      log "waiting up to ${gw_wait}s for the MCP gateway at $gw_health (start it with: brew services start codemode)..." >&2
    fi
    if [ "$waited" -ge "$gw_wait" ]; then
      log "warning: MCP gateway still not answering at $gw_health after ${gw_wait}s;" >&2
      log "agents will wait for it at launch and fail if it never comes up." >&2
      break
    fi
    sleep 2
    waited=$((waited + 2))
    check_post_office
  done
  if [ "$waited" -gt 0 ] && [ "$waited" -lt "$gw_wait" ]; then
    log "MCP gateway ready after ${waited}s" >&2
  fi
fi

# Prompt overrides (docs/proposals/agent-extensibility.md X.1): orch reads the
# colon-separated WORKINGMAN_PROMPTS_DIR itself, after any --prompts-dir given
# below, and with neither uses ~/.config/workingman/prompts when it exists.
# WORKINGMAN_PROMPTS_STRICT=1 adds --prompts-strict: an invalid prompt set then
# fails the launch instead of falling back to the last good one.
if [ -n "${WORKINGMAN_PROMPTS_DIR:-}" ]; then export WORKINGMAN_PROMPTS_DIR; fi
prompts_args=()
if [ "${WORKINGMAN_PROMPTS_STRICT:-0}" = 1 ]; then prompts_args+=(--prompts-strict); fi
log "prompts-dir=${WORKINGMAN_PROMPTS_DIR:-<default>} prompts-strict=${WORKINGMAN_PROMPTS_STRICT:-0}" >&2

# orch reads WORKINGMAN_EXTRA_CA_CERTS (the per-laptop VPN root, see
# docs/explanation/sandbox-custom-ca.md) itself, so it needs no flag here.
# Say which image, kit and gateway this run uses: the usual answer to "why does
# a sandbox have mcp-gateway instead of okta-gateway" is one of these three.
log "acp-image=${ACP_IMAGE:-<none>} acp-kit=${ACP_KIT:-<none>} mcp-gateway-url=${WORKINGMAN_MCP_GATEWAY_URL:-<none: sandboxes keep mcp-gateway>} mcp-gateway-servers=${WORKINGMAN_MCP_GATEWAY_SERVERS:-<none>} workingman-agent-mcp-dynamic=$WORKINGMAN_AGENT_MCP_DYNAMIC" >&2

# --api=loopback serves the API and the web GUI on 127.0.0.1:7078 (`orch
# gui`); `orch tui` discovers a loopback daemon too. Any other arguments go to
# orch after the defaults, and the last value of a flag wins, so
# `scripts/service.sh --api=unix` overrides it.
"$ORCH_BIN" daemon \
  --root ~/orch \
  --audit-log ~/orch/audit.log \
  --acp-kit "$ACP_KIT" \
  --acp-image "$ACP_IMAGE" \
  --acp-wrapper "$ORCH_ACP_WRAPPER" \
  --api=loopback \
  --concierge-dir-root ~/Desktop \
  --concierge-dir-root ~/dev \
  --concierge-dir-root ~/Documents \
  ${prompts_args[@]+"${prompts_args[@]}"} \
  "$@" </dev/null &
ORCH_PID=$!
log "orch daemon started (pid $ORCH_PID; ssh-agent $SSH_AUTH_SOCK, pid $_agent_pid)"

# Supervise. A trapped signal interrupts the `wait` on the 1s sleep at once.
trap 'STOPPING=1; [ -z "$SLEEP_PID" ] || kill "$SLEEP_PID" 2>/dev/null || true' INT TERM
rc=0
while [ "$STOPPING" = 0 ]; do
  if ! kill -0 "$ORCH_PID" 2>/dev/null; then
    wait "$ORCH_PID" 2>/dev/null || rc=$?
    log "orch daemon (pid $ORCH_PID) exited with status $rc; stopping post-office and the private ssh-agent" >&2
    ORCH_PID=""
    [ "$rc" -ne 0 ] || rc=1 # exits we did not ask for are failures
    break
  fi
  check_post_office
  sleep 1 &
  SLEEP_PID=$!
  wait "$SLEEP_PID" 2>/dev/null || true
  SLEEP_PID=""
done
if [ "$STOPPING" = 1 ]; then
  log "stopping (signal received)"
fi
exit "$rc"
