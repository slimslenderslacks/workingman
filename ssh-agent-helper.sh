# Sourced by start-okta.sh and start-personal.sh (not executable on its own).
#
# Starts a private ssh-agent used only by this orch daemon and loads the
# signing key into it straight from 1Password, never touching disk. 1Password's
# own SSH agent needs a human to unlock/approve every signing operation, so
# unattended runs would hang.
#
# The key is read by op-read (cmd/op-read), which uses the 1Password Go SDK
# authenticated as a 1Password *service account*: no `op` CLI, no `op signin`,
# no biometric prompt. The caller must set ORCH_SSH_KEY_REF (the op:// reference
# to the openssh-format private key, in a vault the service account can read —
# never Personal) before calling start_private_agent. ORCH_OP_READ overrides
# the op-read binary (tests point it at a stub); by default it is $HERE/op-read
# when present (a checkout's build output), else op-read on PATH (Homebrew's
# bin).
#
# op-read runs exactly once per start; the key then lives only in the private
# agent's memory. start.sh only needs the exported SSH_AUTH_SOCK. Because the
# start-*.sh scripts `exec` start.sh, the agent is handed over by exporting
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
  # The key flows op-read -> pipe -> ssh-add; never a file, argv, or stdout.
  # op-read's own errors (no token, no access to the vault) go to stderr.
  # (pipefail makes a failed op-read fail the pipeline.)
  if ! "$ORCH_OP_READ" "$ORCH_SSH_KEY_REF" | SSH_AUTH_SOCK="$sock" ssh-add - >/dev/null 2>&1; then
    echo "start: error: failed to read the key from 1Password ($ORCH_SSH_KEY_REF) and load it into the private agent." >&2
    echo "start: op-read needs a 1Password service account token (OP_SERVICE_ACCOUNT_TOKEN, or the keychain item workingman:service_account / jim.clark) for a service account that can read that vault; see docs/explanation/ssh-agent.md." >&2
    exit 1
  fi
  if ! SSH_AUTH_SOCK="$sock" ssh-add -l >/dev/null 2>&1; then
    echo "start: error: private ssh-agent has no keys after load" >&2
    exit 1
  fi
  export SSH_AUTH_SOCK="$sock" ORCH_AGENT_PID="$_agent_pid" ORCH_AGENT_DIR="$_agent_dir"
  echo "start: private ssh-agent ready (pid $_agent_pid); loaded key:"
  ssh-add -l
}

# exec start.sh, handing it ownership of the agent (its EXIT trap kills it).
exec_start() {
  trap - EXIT INT TERM
  exec "$HERE/start.sh" "$@"
}
