#!/usr/bin/env bash
# check-signing.sh — diagnose (and, on confirmation, fix) commit signing inside
# sbx sandboxes.
#
# Background: the orch commit agent SSH-signs commits using a key held by the
# private ssh-agent that service.sh (workingman-service) starts (key loaded from
# 1Password by op-read with a service account, never on disk) and exports as
# SSH_AUTH_SOCK. sbx exposes an agent inside
# every sandbox at /run/ssh-agent.sock, but only by proxying whatever agent the
# *sandboxd daemon* was launched with. If Docker Desktop later restarts sandboxd
# (an update, a crash, a sleep/wake that bounces the VM), it comes back bound to
# launchd's empty system agent, and every sandbox loses the signing key for the
# rest of the session. This script detects that and offers to re-point sandboxd.
#
# The private agent socket is taken from SSH_AUTH_SOCK in this shell if it is a
# live non-system agent, otherwise from the environment of the running
# `orch daemon` process (service.sh starts it with the private agent's socket).
#
# The agent holds two identities (see ssh-agent-helper.sh): the default key
# and, optionally, the atko* key. Their public halves sit beside the socket as
# default.pub / atko.pub; every identity found there must be present both in
# the private agent and in the agent sandboxes see. No atko.pub is reported as
# a warning (atko* repos cannot sign), not a failure. An agent with neither
# file (one you supplied yourself) only needs to hold some key.
#
# It distinguishes the failure modes:
#   - no private agent / agent lacks an identity -> restart the service
#     (`brew services restart workingman`); no sandboxd restart helps.
#   - sandboxd forwarding an empty (or another) agent -> restart sandboxd with
#     that socket.
#
# Usage:
#   scripts/check-signing.sh            # detect; prompt before restarting sandboxd
#   scripts/check-signing.sh --check    # detect only; never restart (exit 3 if broken)
#   scripts/check-signing.sh --yes      # detect; restart without prompting (for cron)
set -euo pipefail

AGENT_SOCK=""
PROBE="signing-doctor-$$"
ASSUME_YES=0
CHECK_ONLY=0

for arg in "$@"; do
  case "$arg" in
    -y|--yes)   ASSUME_YES=1 ;;
    --check)    CHECK_ONLY=1 ;;
    -h|--help)  sed -n '2,35p' "$0"; exit 0 ;;
    *) echo "unknown argument: $arg" >&2; exit 2 ;;
  esac
done

log()  { printf '%s\n' "$*"; }
fail() { printf 'ERROR: %s\n' "$*" >&2; exit 1; }

# --- locate the private agent socket ---------------------------------------
# Echoes the socket path of the private agent, or nothing.
detect_agent_sock() {
  local cand pid
  cand="${SSH_AUTH_SOCK:-}"
  if [ -n "$cand" ] && [ -S "$cand" ] && [[ "$cand" != *com.apple.launchd* ]]; then
    printf '%s\n' "$cand"; return
  fi
  # Fall back to the environment of the running orch daemon (ps eww prints
  # it). Not service.sh's own: it exports SSH_AUTH_SOCK only after it starts.
  for pid in $(pgrep -f '(^|/)orch daemon( |$)' 2>/dev/null || true); do
    cand="$(ps eww -p "$pid" 2>/dev/null | tr ' ' '\n' | sed -n 's/^SSH_AUTH_SOCK=//p' | head -n1)"
    if [ -n "$cand" ] && [ -S "$cand" ] && [[ "$cand" != *com.apple.launchd* ]]; then
      printf '%s\n' "$cand"; return
    fi
  done
}

# --- fix: restart sandboxd bound to the private agent ----------------------
# Guarded by a confirmation prompt unless --yes was passed. Stops running
# sandboxes (they are recreated on demand), so we ask first.
restart_sandboxd() {
  if [ "$CHECK_ONLY" -eq 1 ]; then
    log "  (--check: not restarting; re-run without --check to fix)"
    return 1
  fi
  if [ "$ASSUME_YES" -ne 1 ]; then
    if [ ! -t 0 ]; then
      fail "signing is broken but stdin is not a TTY; re-run with --yes to allow the sandboxd restart"
    fi
    printf 'Restart sandboxd with the private ssh-agent? This stops running sandboxes (recreated on demand) [y/N] '
    read -r reply
    case "$reply" in
      y|Y|yes|YES) ;;
      *) log "aborted; sandboxd left as-is"; return 1 ;;
    esac
  fi
  log "restarting sandboxd bound to the private ssh-agent ($AGENT_SOCK)..."
  sbx daemon stop >/dev/null 2>&1 || true
  SSH_AUTH_SOCK="$AGENT_SOCK" sbx daemon start -d >/dev/null 2>&1 || fail "sbx daemon start failed"
  return 0
}

# --- preflight ------------------------------------------------------------
command -v sbx >/dev/null 2>&1 || fail "sbx not found on PATH"
AGENT_SOCK="$(detect_agent_sock)"
[ -n "$AGENT_SOCK" ] || fail "no private ssh-agent found: SSH_AUTH_SOCK is unset/the system agent and no running orch daemon has one. Start workingman with \`brew services start workingman\` (or scripts/service.sh in a checkout), which starts the private agent."

# Does the private agent itself hold the key right now? ssh-add -l exits
# 0 (has identities), 1 (none — empty), or 2 (cannot connect).
if AGENT_KEYS="$(SSH_AUTH_SOCK="$AGENT_SOCK" ssh-add -l 2>&1)"; then
  :
else
  case $? in
    1) fail "private ssh-agent at $AGENT_SOCK has NO identities — restart the service (brew services restart workingman; check op-read can authenticate non-interactively); a sandboxd restart will not help." ;;
    *) fail "cannot connect to the private ssh-agent at $AGENT_SOCK — the service may have stopped (the agent dies with it)." ;;
  esac
fi

# The identities the agent should hold: "name fingerprint" per line, from the
# public-key files beside the socket (ssh-agent-helper.sh's contract).
AGENT_DIR="$(dirname "$AGENT_SOCK")"
IDENTITIES=""
for name in default atko; do
  pub="$AGENT_DIR/$name.pub"
  [ -f "$pub" ] || continue
  fp="$(ssh-keygen -lf "$pub" 2>/dev/null | awk '{print $2}')"
  [ -n "$fp" ] || fail "$pub is not a readable public key"
  IDENTITIES="$IDENTITIES$name $fp"$'\n'
done
if [ -z "$IDENTITIES" ]; then
  log "note: no default.pub/atko.pub beside $AGENT_SOCK (agent not started by service.sh); only checking that it holds a key."
elif [ ! -f "$AGENT_DIR/atko.pub" ]; then
  log "warning: the private agent has no atko identity (ORCH_SSH_ATKO_KEY_REF was 'none' or failed to load at startup); commits in atko* repos will fail to sign."
fi

# missing_identities KEYLIST: echoes the names of expected identities whose
# fingerprint is not in KEYLIST (ssh-add -l output).
missing_identities() {
  local name fp
  while read -r name fp; do
    [ -n "$name" ] || continue
    printf '%s\n' "$1" | grep -qF -- "$fp" || printf '%s ' "$name"
  done <<<"$IDENTITIES"
}

missing="$(missing_identities "$AGENT_KEYS")"
[ -z "$missing" ] || fail "private ssh-agent at $AGENT_SOCK is missing identities: ${missing% } — restart the service (brew services restart workingman); a sandboxd restart will not help."
names="$(printf '%s' "$IDENTITIES" | awk '{printf "%s%s", sep, $1; sep=" + "}')"
log "private ssh-agent: OK (holds ${names:-a key}) at $AGENT_SOCK"

# --- probe the agent as a sandbox sees it ---------------------------------
# The truth we care about is what ssh-keygen sees inside a sandbox, i.e. what
# sandboxd's forwarder serves at /run/ssh-agent.sock. Probe with a throwaway
# sandbox so the check reflects the real commit-agent path. Always cleaned up.
PROBE_WS="$(mktemp -d)"
cleanup() {
  sbx rm --force "$PROBE" >/dev/null 2>&1 || true
  rmdir "$PROBE_WS" 2>/dev/null || true
}
trap cleanup EXIT

probe_forwarded() {
  # echoes "ok" if the forwarded agent has every expected identity (any key,
  # when none are known), "empty" if not, "createfail" if the sandbox couldn't
  # even be created (sandboxd itself unhealthy).
  if ! sbx create claude --name "$PROBE" "$PROBE_WS" >/dev/null 2>&1; then
    echo createfail; return
  fi
  local out
  out="$(sbx exec "$PROBE" -- ssh-add -l 2>&1 || true)"
  if ! printf '%s' "$out" | grep -q "SHA256:"; then echo empty; return; fi
  if [ -n "$(missing_identities "$out")" ]; then echo empty; else echo ok; fi
}

# Push needs more than a key: github must accept it. github answers `ssh -T`
# with exit 1 even on success, so judge by the text. Runs in the probe sandbox.
#
# The probe sandbox is a bare `sbx create claude` with no task policies, and
# sbx's network default is deny — so github.com:22 is blocked and the probe
# would report "unreachable" on a perfectly healthy agent. Real pushing tasks
# allow it in their own `policies:` (`resource: github.com`); grant the probe
# the same rule so this measures whether github accepts the forwarded key,
# not the default egress policy. The rule is scoped to the probe sandbox and
# goes away with it in cleanup().
probe_push() {
  local out
  if ! sbx policy allow network --sandbox "$PROBE" github.com >/dev/null 2>&1; then
    echo policyfail; return
  fi
  out="$(sbx exec "$PROBE" -- sh -c 'ssh -T -o BatchMode=yes -o StrictHostKeyChecking=accept-new -o ConnectTimeout=10 git@github.com 2>&1' 2>&1 || true)"
  if printf '%s' "$out" | grep -qi "successfully authenticated"; then
    echo ok
  elif printf '%s' "$out" | grep -qi "permission denied"; then
    echo denied
  else
    echo unreachable
  fi
}

log "probing the agent forwarded into sandboxes (creating a throwaway sandbox)..."
result="$(probe_forwarded)"

case "$result" in
  ok)
    log "sandbox agent: OK — the signing identities are reachable inside sandboxes."
    push="$(probe_push)"
    case "$push" in
      ok) log "ssh push: OK — github.com accepts the forwarded key. Nothing to fix."; exit 0 ;;
      denied) fail "ssh push: github.com rejected every forwarded key (Permission denied). Neither the ORCH_SSH_KEY_REF nor the ORCH_SSH_ATKO_KEY_REF key is authorised on github.com; a sandboxd restart will not help." ;;
      policyfail) fail "ssh push: could not add the github.com network rule to the probe sandbox ('sbx policy allow network --sandbox $PROBE github.com'); cannot test push." ;;
      *) fail "ssh push: could not reach github.com:22 from the sandbox (firewall? try 'sbx policy log'); a sandboxd restart will not help." ;;
    esac
    ;;
  empty)
    log "sandbox agent: BROKEN — the private agent has the identities, but sandboxes see an EMPTY (or a different) agent."
    log "  => sandboxd is forwarding the wrong agent (it was likely restarted since orch launched)."
    ;;
  createfail)
    log "sandbox agent: could not create a probe sandbox — sandboxd may be unhealthy."
    ;;
esac

# Broken. Clean up the (possibly created) probe before touching the daemon so
# the restart isn't fighting a live sandbox, then attempt the fix.
cleanup
trap - EXIT

if ! restart_sandboxd; then
  exit 3
fi

# --- confirm the fix worked ----------------------------------------------
PROBE_WS="$(mktemp -d)"
trap cleanup EXIT
log "re-probing after restart..."
if [ "$(probe_forwarded)" = "ok" ]; then
  log "FIXED — the signing identities are now reachable inside sandboxes."
  exit 0
fi
fail "still broken after restart — check that sandboxd inherited SSH_AUTH_SOCK=$AGENT_SOCK"
