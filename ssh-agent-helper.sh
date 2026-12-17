# Sourced by start-okta.sh and start-personal.sh (not executable on its own).
#
# Starts a private ssh-agent used only by this orch daemon and loads its two
# identities into it straight from 1Password, never touching disk. 1Password's
# own SSH agent needs a human to unlock/approve every signing operation, so
# unattended runs would hang.
#
# The identities:
#   default  ORCH_SSH_KEY_REF       required; for every repo outside the atko*
#                                   orgs (e.g. slimslenderslacks)
#   atko     ORCH_SSH_ATKO_KEY_REF  optional; for repos in the atko* (Okta)
#                                   orgs. If it cannot be loaded, startup only
#                                   warns: personal-only setups keep working,
#                                   and atko repos then fail to sign. Set it to
#                                   `none` to skip it without the warning.
#
# The keys are read by op-read (cmd/op-read), which uses the 1Password Go SDK
# authenticated as a 1Password *service account*: no `op` CLI, no `op signin`,
# no biometric prompt. The refs are op:// references to openssh-format private
# keys, in a vault the service account can read (never Personal); the caller
# sets both before calling start_private_agent. ORCH_OP_READ overrides the
# op-read binary (tests point it at a stub); by default it is $HERE/op-read
# when present (a checkout's build output), else op-read on PATH (Homebrew's
# bin).
#
# Public-key contract (what orch and the sandboxes' signing config rely on).
# The public half of each loaded identity is written beside the agent socket,
# mode 0600, and its path exported:
#
#   ORCH_SSH_DEFAULT_PUB=<agent dir>/default.pub   always set
#   ORCH_SSH_ATKO_PUB=<agent dir>/atko.pub         set only if the atko key loaded
#
# <agent dir> is the directory of SSH_AUTH_SOCK, so a process that only knows
# the socket (check-signing.sh) finds the same files. Each file holds one
# `ssh-add -L` line. Which line is which is decided by load order (the agent's
# key list is diffed before and after each ssh-add), never by the agent's
# listing order. Inherited values of both variables are always cleared first.
# The files go away with the agent dir when the daemon stops.
#
# op-read runs once per identity per start; the keys then live only in the
# private agent's memory. start.sh only needs the exported SSH_AUTH_SOCK (and
# passes the ORCH_SSH_*_PUB variables on to orch). Because the start-*.sh
# scripts `exec` start.sh, the agent is handed over by exporting
# ORCH_AGENT_PID and ORCH_AGENT_DIR, which tells start.sh it owns the agent.
# start.sh passes ownership on to its background supervisor, which kills the
# agent (and removes the socket dir) when orch daemon exits.

if [ -z "${ORCH_OP_READ:-}" ]; then
  if [ -x "$HERE/op-read" ]; then
    ORCH_OP_READ="$HERE/op-read"
  else
    ORCH_OP_READ="$(command -v op-read 2>/dev/null || echo "$HERE/op-read")"
  fi
fi

_agent_pid=""
_agent_dir=""

_agent_cleanup() {
  if [ -n "$_agent_pid" ]; then
    SSH_AGENT_PID="$_agent_pid" ssh-agent -k >/dev/null 2>&1 || kill "$_agent_pid" 2>/dev/null || true
  fi
  if [ -n "$_agent_dir" ]; then
    rm -rf "$_agent_dir"
  fi
}

start_private_agent() {
  # Until start.sh takes over, a failure here must not leak the agent.
  trap _agent_cleanup EXIT
  trap 'exit 130' INT
  trap 'exit 143' TERM

  # Short path: macOS unix socket paths are limited to ~104 chars.
  _agent_dir="$(mktemp -d "${TMPDIR:-/tmp}/orch-ssh.XXXXXX")"
  chmod 700 "$_agent_dir"
  local sock="$_agent_dir/agent.sock" out
  out="$(ssh-agent -a "$sock" -s)" || { echo "start: ssh-agent failed to start" >&2; exit 1; }
  # Take only the numeric pid from the agent's output; don't eval it.
  _agent_pid="$(printf '%s\n' "$out" | sed -n 's/^SSH_AGENT_PID=\([0-9][0-9]*\);.*/\1/p' | head -n1)"
  if [ -z "$_agent_pid" ] || [ ! -S "$sock" ]; then
    echo "start: could not determine private ssh-agent pid/socket" >&2
    exit 1
  fi

  if [ ! -x "$ORCH_OP_READ" ]; then
    echo "start: error: $ORCH_OP_READ not found or not executable; cannot load the signing key. Install workingman with Homebrew (it puts op-read on PATH), or in a checkout build it with 'task op-read' (or 'go build -o op-read ./cmd/op-read')." >&2
    exit 1
  fi
  unset ORCH_SSH_DEFAULT_PUB ORCH_SSH_ATKO_PUB
  local pub
  if ! pub="$(_load_identity "$sock" "$ORCH_SSH_KEY_REF")"; then
    echo "start: error: failed to read the default key from 1Password ($ORCH_SSH_KEY_REF) and load it into the private agent." >&2
    echo "start: op-read needs a 1Password service account token (OP_SERVICE_ACCOUNT_TOKEN, or the keychain item workingman:service_account / jim.clark) for a service account that can read that vault; see docs/explanation/ssh-agent.md." >&2
    exit 1
  fi
  _write_pub "$_agent_dir/default.pub" "$pub"
  export ORCH_SSH_DEFAULT_PUB="$_agent_dir/default.pub"

  case "${ORCH_SSH_ATKO_KEY_REF:-none}" in
    none)
      echo "start: no atko key (ORCH_SSH_ATKO_KEY_REF=none); atko* repos cannot be signed this run."
      ;;
    *)
      if pub="$(_load_identity "$sock" "$ORCH_SSH_ATKO_KEY_REF")"; then
        _write_pub "$_agent_dir/atko.pub" "$pub"
        export ORCH_SSH_ATKO_PUB="$_agent_dir/atko.pub"
      else
        echo "start: warning: could not load the atko key ($ORCH_SSH_ATKO_KEY_REF) into the private agent; continuing with the default key only. Commits in atko* repos will fail to sign. Set ORCH_SSH_ATKO_KEY_REF to the right op:// reference, or to 'none' to silence this." >&2
      fi
      ;;
  esac

  if ! SSH_AUTH_SOCK="$sock" ssh-add -l >/dev/null 2>&1; then
    echo "start: error: private ssh-agent has no keys after load" >&2
    exit 1
  fi
  export SSH_AUTH_SOCK="$sock" ORCH_AGENT_PID="$_agent_pid" ORCH_AGENT_DIR="$_agent_dir"
  echo "start: private ssh-agent ready (pid $_agent_pid); loaded keys:"
  ssh-add -l
  echo "start: ORCH_SSH_DEFAULT_PUB=$ORCH_SSH_DEFAULT_PUB"
  echo "start: ORCH_SSH_ATKO_PUB=${ORCH_SSH_ATKO_PUB:-(none)}"
}

# _load_identity SOCK REF: load the private key at REF into the agent at SOCK
# and print the public key line it added (one `ssh-add -L` line). Fails if
# op-read or ssh-add fails, or if the key added no new identity (e.g. it is
# already loaded under the other ref).
_load_identity() {
  local sock="$1" ref="$2" before after line
  before="$(SSH_AUTH_SOCK="$sock" ssh-add -L 2>/dev/null || true)"
  # The key flows op-read -> pipe -> ssh-add; never a file, argv, or stdout.
  # op-read's own errors (no token, no access to the vault) go to stderr.
  # (pipefail makes a failed op-read fail the pipeline.)
  if ! "$ORCH_OP_READ" "$ref" | SSH_AUTH_SOCK="$sock" ssh-add - >/dev/null 2>&1; then
    return 1
  fi
  after="$(SSH_AUTH_SOCK="$sock" ssh-add -L 2>/dev/null)" || return 1
  # The new line(s): in after but not before.
  line="$(printf '%s\n' "$after" | while IFS= read -r l; do
    [ -n "$l" ] || continue
    printf '%s\n' "$before" | grep -qxF -- "$l" || printf '%s\n' "$l"
  done)"
  if [ -z "$line" ]; then
    echo "start: $ref added no new key to the private agent (is it the same key as another identity?)" >&2
    return 1
  fi
  if [ "$(printf '%s\n' "$line" | wc -l)" -ne 1 ]; then
    echo "start: $ref added more than one key to the private agent" >&2
    return 1
  fi
  printf '%s\n' "$line"
}

# _write_pub FILE LINE: write a public key line to FILE, mode 0600.
_write_pub() {
  ( umask 077 && printf '%s\n' "$2" > "$1" )
  chmod 600 "$1"
}

# exec start.sh, handing it ownership of the agent (its EXIT trap kills it).
exec_start() {
  trap - EXIT INT TERM
  exec "$HERE/start.sh" "$@"
}
