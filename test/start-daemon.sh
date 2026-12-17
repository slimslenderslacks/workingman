#!/usr/bin/env bash
# Exercises the detached start: start-personal.sh launches a background
# supervisor running (a stub) orch daemon, the private agent outlives the
# launcher, a second start is refused, and start.sh --stop tears it all down.
# Runs the scripts from a copy with no go.mod beside them (like Homebrew's
# libexec), so nothing is built, and with stub sbx/orch/op-read on PATH, so the
# real sandboxd is never touched. HOME is a temp dir.
set -euo pipefail
HERE="$(cd "$(dirname "$0")/.." && pwd)"
T="$(mktemp -d)"
cleanup() {
  # Best effort: never leave a supervisor or agent behind on failure.
  if [ -f "$T/home/.workingman/start.pid" ]; then kill -TERM "$(cat "$T/home/.workingman/start.pid")" 2>/dev/null || true; sleep 1; fi
  pkill -f "$T/libexec/start.sh" 2>/dev/null || true
  pkill -f "orch-ssh.*$T" 2>/dev/null || true
  rm -rf "$T"
}
trap cleanup EXIT
fail() { echo "FAIL: $*" >&2; [ -f "$T/home/orch/start.log" ] && sed 's/^/  start.log: /' "$T/home/orch/start.log" >&2; exit 1; }

mkdir -p "$T/libexec" "$T/bin" "$T/home"
cp "$HERE/start.sh" "$HERE/start-personal.sh" "$HERE/ssh-agent-helper.sh" "$T/libexec/"
ssh-keygen -q -t ed25519 -N '' -f "$T/key" -C test
ssh-keygen -q -t ed25519 -N '' -f "$T/atko" -C atko

# Stub op-read: start-personal.sh's default atko ref (the "SSH github okta"
# item) gets the atko key, anything else the default key.
cat > "$T/bin/op-read" <<STUB
#!/usr/bin/env bash
case "\$1" in *'SSH github okta'*) cat "$T/atko" ;; *) cat "$T/key" ;; esac
STUB
printf '#!/bin/sh\nexit 0\n' > "$T/bin/sbx"
printf '#!/bin/sh\nexit 0\n' > "$T/bin/acp-wrapper"
# Stub orch: records its args and agent, prints the daemon's startup line, and
# runs until SIGTERM. ORCH_STUB_FAIL=1 makes it die at startup instead.
cat > "$T/bin/orch" <<STUB
#!/usr/bin/env bash
[ "\${ORCH_STUB_FAIL:-0}" = 1 ] && { echo "orch: boom" >&2; exit 3; }
printf '%s\n' "\$*" > "$T/orch-args"
printf '%s\n' "\$SSH_AUTH_SOCK" > "$T/orch-sock"
printf '%s\n' "\${ORCH_SSH_DEFAULT_PUB:-}" "\${ORCH_SSH_ATKO_PUB:-}" > "$T/orch-pubs"
trap 'echo stopped > "$T/orch-stopped"; exit 0' TERM
echo "orch daemon: running as pid \$\$, API on 127.0.0.1:7078" >&2
while :; do sleep 0.2; done
STUB
chmod +x "$T/bin/"*

run() {
  env HOME="$T/home" TMPDIR="$T" PATH="$T/bin:$PATH" ORCH_SSH_KEY_REF='op://x/y/z' \
    WORKINGMAN_MCP_GATEWAY_URL='' ORCH_START_WAIT=10 ORCH_STOP_WAIT=10 "$@"
}

out="$(run "$T/libexec/start-personal.sh" --some-flag 2>&1)" || fail "start failed: $out"
grep -q 'running in the background' <<<"$out" || fail "no background message: $out"
sup="$(cat "$T/home/.workingman/start.pid")"
kill -0 "$sup" 2>/dev/null || fail "supervisor $sup not running after launcher exited"
grep -q -- '^daemon .*--api=loopback.*--some-flag$' "$T/orch-args" || fail "orch args: $(cat "$T/orch-args")"
sock="$(cat "$T/orch-sock")"
case "$sock" in "$T"/orch-ssh.*/agent.sock) ;; *) fail "orch did not get the private agent: $sock" ;; esac
SSH_AUTH_SOCK="$sock" ssh-add -l | grep -q ED25519 || fail "private agent gone after the launcher exited"
# orch gets both identities' public keys, beside the socket, each the right key.
d="$(dirname "$sock")"
[ "$(cat "$T/orch-pubs")" = "$(printf '%s\n' "$d/default.pub" "$d/atko.pub")" ] || fail "orch pub paths: $(cat "$T/orch-pubs")"
[ "$(cut -d' ' -f2 "$d/default.pub")" = "$(cut -d' ' -f2 "$T/key.pub")" ] || fail "default.pub is not the default key"
[ "$(cut -d' ' -f2 "$d/atko.pub")" = "$(cut -d' ' -f2 "$T/atko.pub")" ] || fail "atko.pub is not the atko key"
[ "$(SSH_AUTH_SOCK="$sock" ssh-add -l | wc -l)" -eq 2 ] || fail "private agent does not hold both identities"

# A second start is refused, and leaves the running agent alone.
if err="$(run "$T/libexec/start-personal.sh" 2>&1)"; then fail "second start succeeded"; fi
grep -q 'already running' <<<"$err" || fail "second start error: $err"
SSH_AUTH_SOCK="$sock" ssh-add -l >/dev/null || fail "second start killed the first agent"
[ "$(ls -d "$T"/orch-ssh.* | wc -l)" -eq 1 ] || fail "second start leaked an agent dir"

out="$(run "$T/libexec/start.sh" --stop 2>&1)" || fail "--stop failed: $out"
[ -f "$T/orch-stopped" ] || fail "orch did not get SIGTERM"
! kill -0 "$sup" 2>/dev/null || fail "supervisor still running"
[ ! -e "$(dirname "$sock")" ] || fail "agent socket dir not removed"
[ ! -e "$T/home/.workingman/start.pid" ] || fail "pid file not removed"
run "$T/libexec/start.sh" --stop | grep -q 'no workingman daemon' || fail "--stop when stopped"

# orch dying at startup: the launcher reports it and nothing is left behind.
if err="$(run env ORCH_STUB_FAIL=1 "$T/libexec/start-personal.sh" 2>&1)"; then fail "start succeeded with a failing orch"; fi
grep -q 'failed to start' <<<"$err" && grep -q 'boom' <<<"$err" || fail "startup failure not reported: $err"
sleep 0.5
[ -z "$(ls -d "$T"/orch-ssh.* 2>/dev/null)" ] || fail "agent dir left after failed start"
echo "PASS"
