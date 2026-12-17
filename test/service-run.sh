#!/usr/bin/env bash
# Exercises service.sh as the formula's foreground service: it runs (stub)
# post-office and orch daemon with the private agent, refuses a second
# instance, restarts a crashed post-office in place, exits when orch daemon
# dies, and on SIGTERM stops both and the agent. Runs the scripts from a copy
# with no go.mod beside them (like Homebrew's libexec), so nothing is built,
# and with stub sbx/orch/post-office/op-read on PATH, so the real sandboxd is
# never touched. HOME is a temp dir.
set -euo pipefail
HERE="$(cd "$(dirname "$0")/.." && pwd)"
T="$(mktemp -d)"
SVC=""
cleanup() {
  # Best effort: never leave a service, child or agent behind on failure.
  [ -z "$SVC" ] || kill -TERM "$SVC" 2>/dev/null || true
  sleep 0.5
  pkill -f "$T/" 2>/dev/null || true
  rm -rf "$T"
}
trap cleanup EXIT
fail() { echo "FAIL: $*" >&2; [ -f "$T/service.log" ] && sed 's/^/  service.log: /' "$T/service.log" >&2; exit 1; }

mkdir -p "$T/libexec" "$T/bin" "$T/home"
cp "$HERE/service.sh" "$HERE/ssh-agent-helper.sh" "$T/libexec/"
ssh-keygen -q -t ed25519 -N '' -f "$T/key" -C test
ssh-keygen -q -t ed25519 -N '' -f "$T/atko" -C atko

cat > "$T/bin/op-read" <<STUB
#!/usr/bin/env bash
case "\$1" in *atko*) cat "$T/atko" ;; *) cat "$T/key" ;; esac
STUB
printf '#!/bin/sh\nexit 0\n' > "$T/bin/sbx"
printf '#!/bin/sh\nexit 0\n' > "$T/bin/acp-wrapper"
# Stub orch: `setup --print-env` prints daemon.yaml's exports; `daemon` records
# its args and agent, prints the startup line and runs until SIGTERM, or exits
# 3 when $T/orch-crash appears. ORCH_STUB_FAIL=1 makes it die at startup.
cat > "$T/bin/orch" <<STUB
#!/usr/bin/env bash
if [ "\$1 \$2" = "setup --print-env" ]; then
  printf "export ORCH_SSH_KEY_REF='op://v/key/f'\nexport ORCH_SSH_ATKO_KEY_REF='op://v/atko/f'\n"
  exit 0
fi
[ "\${ORCH_STUB_FAIL:-0}" = 1 ] && { echo "orch: boom" >&2; exit 3; }
printf '%s\n' "\$*" > "$T/orch-args"
printf '%s\n' "\$SSH_AUTH_SOCK" > "$T/orch-sock"
printf '%s\n' "\${ORCH_SSH_DEFAULT_PUB:-}" "\${ORCH_SSH_ATKO_PUB:-}" > "$T/orch-pubs"
echo \$\$ > "$T/orch-pid"
trap 'echo stopped > "$T/orch-stopped"; exit 0' TERM
echo "orch daemon: running as pid \$\$, API on 127.0.0.1:7078" >&2
while :; do
  [ -e "$T/orch-crash" ] && { echo "orch: crashed" >&2; exit 3; }
  sleep 0.2
done
STUB
# Stub post-office: records each start and runs until SIGTERM.
cat > "$T/bin/post-office" <<STUB
#!/usr/bin/env bash
printf '%s\n' "\$*" > "$T/po-args"
echo \$\$ >> "$T/po-starts"
trap 'echo stopped >> "$T/po-stopped"; exit 0' TERM
while :; do sleep 0.2; done
STUB
chmod +x "$T/bin/"*

# start_svc [ENV...]: run service.sh in the background (as launchd would).
start_svc() {
  rm -f "$T/orch-args" "$T/orch-stopped" "$T/orch-crash" "$T/po-starts" "$T/po-stopped"
  env HOME="$T/home" TMPDIR="$T" PATH="$T/bin:$PATH" WORKINGMAN_MCP_GATEWAY_URL='' \
    ORCH_SERVICE_PO_DELAY=1 "$@" "$T/libexec/service.sh" --some-flag >"$T/service.log" 2>&1 &
  SVC=$!
}
# wait_for COND...: poll until COND succeeds (10s).
wait_for() {
  local i=0
  until "$@"; do
    [ "$i" -lt 50 ] || return 1
    sleep 0.2
    i=$((i + 1))
  done
}
exists() { [ -e "$1" ]; }
gone() { ! kill -0 "$1" 2>/dev/null; }
lines() { [ "$(wc -l < "$1" 2>/dev/null || echo 0)" -ge "$2" ]; }

start_svc
wait_for exists "$T/orch-args" || fail "orch daemon never started"
[ "$(cat "$T/home/.workingman/service.pid")" = "$SVC" ] || fail "pid file does not hold the service pid"
grep -q -- '^daemon .*--api=loopback.*--some-flag$' "$T/orch-args" || fail "orch args: $(cat "$T/orch-args")"
[ "$(cat "$T/po-args")" = "serve --listen 127.0.0.1:7077" ] || fail "post-office args: $(cat "$T/po-args")"
sock="$(cat "$T/orch-sock")"
case "$sock" in "$T"/orch-ssh.*/agent.sock) ;; *) fail "orch did not get the private agent: $sock" ;; esac
[ "$(SSH_AUTH_SOCK="$sock" ssh-add -l | wc -l)" -eq 2 ] || fail "private agent does not hold both identities"
d="$(dirname "$sock")"
[ "$(cat "$T/orch-pubs")" = "$(printf '%s\n' "$d/default.pub" "$d/atko.pub")" ] || fail "orch pub paths: $(cat "$T/orch-pubs")"
[ "$(cut -d' ' -f2 "$d/atko.pub")" = "$(cut -d' ' -f2 "$T/atko.pub")" ] || fail "atko.pub is not the atko key"

# A second instance is refused before touching anything.
if err="$(env HOME="$T/home" TMPDIR="$T" PATH="$T/bin:$PATH" "$T/libexec/service.sh" 2>&1)"; then fail "second instance started"; fi
grep -q 'already running' <<<"$err" || fail "second instance error: $err"
[ "$(cat "$T/home/.workingman/service.pid")" = "$SVC" ] || fail "second instance clobbered the pid file"
SSH_AUTH_SOCK="$sock" ssh-add -l >/dev/null || fail "second instance killed the agent"

# post-office crashes: restarted in place; the daemon and agent are untouched.
orch_pid="$(cat "$T/orch-pid")"
kill -KILL "$(head -n1 "$T/po-starts")"
wait_for lines "$T/po-starts" 2 || fail "post-office not restarted after a crash"
kill -0 "$orch_pid" 2>/dev/null || fail "orch daemon stopped when post-office crashed"
[ ! -e "$T/orch-stopped" ] || fail "orch daemon got SIGTERM when post-office crashed"
SSH_AUTH_SOCK="$sock" ssh-add -l >/dev/null || fail "agent gone after a post-office crash"

# SIGTERM (brew services stop): both children stopped, agent and pid file gone, exit 0.
kill -TERM "$SVC"
rc=0; wait "$SVC" || rc=$?
SVC=""
[ "$rc" -eq 0 ] || fail "service exited $rc on SIGTERM"
[ -f "$T/orch-stopped" ] || fail "orch did not get SIGTERM"
[ -f "$T/po-stopped" ] || fail "post-office did not get SIGTERM"
gone "$(tail -n1 "$T/po-starts")" || fail "post-office still running"
[ ! -e "$d" ] || fail "agent socket dir not removed"
[ ! -e "$T/home/.workingman/service.pid" ] || fail "pid file not removed"

# orch daemon crashes: the service stops post-office and the agent and exits
# non-zero, so launchd restarts the whole job.
start_svc
wait_for exists "$T/orch-args" || fail "orch daemon never started (second run)"
d="$(dirname "$(cat "$T/orch-sock")")"
touch "$T/orch-crash"
rc=0; wait "$SVC" || rc=$?
SVC=""
[ "$rc" -eq 3 ] || fail "service exited $rc after an orch crash; want orch's 3"
[ -f "$T/po-stopped" ] || fail "post-office not stopped after an orch crash"
[ ! -e "$d" ] || fail "agent socket dir not removed after an orch crash"
grep -q 'orch daemon (pid [0-9]*) exited with status 3' "$T/service.log" || fail "orch crash not logged"

# orch dying at startup: same, and nothing is left behind.
start_svc ORCH_STUB_FAIL=1
rc=0; wait "$SVC" || rc=$?
SVC=""
[ "$rc" -ne 0 ] || fail "service exited 0 with a failing orch"
grep -q 'boom' "$T/service.log" || fail "orch startup failure not in the log"
[ -f "$T/po-stopped" ] || fail "post-office not stopped after a failed start"
[ -z "$(ls -d "$T"/orch-ssh.* 2>/dev/null)" ] || fail "agent dir left after failed start"
[ ! -e "$T/home/.workingman/service.pid" ] || fail "pid file left after failed start"
echo "PASS"
