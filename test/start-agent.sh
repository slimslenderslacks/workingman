#!/usr/bin/env bash
# Exercises start-personal.sh --check-agent (private agent + start.sh) and
# ssh-agent-helper.sh's two identities (default + atko) and their public-key
# files, with a stub op-read and throwaway keys.
set -euo pipefail
HERE="$(cd "$(dirname "$0")/.." && pwd)"
T="$(mktemp -d)"; trap 'rm -rf "$T"' EXIT
mkdir "$T/bin"
ssh-keygen -q -t ed25519 -N '' -f "$T/key" -C test
ssh-keygen -q -t ed25519 -N '' -f "$T/atko" -C atko
# Stub op-read: one ref per key; any other ref fails like a missing item.
cat > "$T/bin/op-read" <<STUB
#!/usr/bin/env bash
[ "\$#" -eq 1 ] || exit 2
echo "\$1" >> "$T/op-read-calls"
case "\$1" in
  'op://x/y/z?ssh-format=openssh') cat "$T/key" ;;
  'op://x/atko/z?ssh-format=openssh') cat "$T/atko" ;;
  *) echo "op-read: no such item: \$1" >&2; exit 1 ;;
esac
STUB
chmod +x "$T/bin/op-read"
fail() { echo "FAIL: $*" >&2; exit 1; }
KEY='op://x/y/z?ssh-format=openssh'
ATKO='op://x/atko/z?ssh-format=openssh'

out="$(ORCH_OP_READ="$T/bin/op-read" TMPDIR="$T" ORCH_SSH_KEY_REF="$KEY" ORCH_SSH_ATKO_KEY_REF="$ATKO" "$HERE/start-personal.sh" --check-agent)"
sock="$(sed -n 's/^SSH_AUTH_SOCK=//p' <<<"$out")"
pid="$(sed -n 's/^SSH_AGENT_PID=//p' <<<"$out")"
[ -n "$sock" ] && [ -n "$pid" ] || fail "no sock/pid reported: $out"
case "$sock" in "$T"/orch-ssh.*/agent.sock) ;; *) fail "SSH_AUTH_SOCK not the private agent: $sock" ;; esac
[ "$(grep -c 'ED25519' <<<"$out")" -ge 2 ] || fail "both keys not loaded: $out"
grep -q 'PRIVATE KEY' <<<"$out" && fail "private key leaked"
[ "$(wc -l < "$T/op-read-calls")" -eq 2 ] || fail "op-read called $(wc -l < "$T/op-read-calls") times; want exactly 2 (one per identity)"
! kill -0 "$pid" 2>/dev/null || fail "agent $pid still running"
[ ! -e "$sock" ] && [ ! -e "$(dirname "$sock")" ] || fail "socket dir not removed"

# helper RUN...: source ssh-agent-helper.sh in a child bash with the given env
# assignments, start the private agent, and print the contract (the agent is
# torn down by the helper's EXIT trap when the child exits).
helper() {
  env TMPDIR="$T" ORCH_OP_READ="$T/bin/op-read" "$@" bash -c '
    set -euo pipefail
    HERE="$1"; . "$HERE/ssh-agent-helper.sh"
    start_private_agent >/dev/null
    printf "sock=%s\n" "$SSH_AUTH_SOCK"
    printf "default=%s\n" "${ORCH_SSH_DEFAULT_PUB:-}"
    printf "atko=%s\n" "${ORCH_SSH_ATKO_PUB:-}"
    for f in "$ORCH_SSH_DEFAULT_PUB" ${ORCH_SSH_ATKO_PUB:+"$ORCH_SSH_ATKO_PUB"}; do
      printf "mode=%s\n" "$(stat -c %a "$f" 2>/dev/null || stat -f %Lp "$f")"
      printf "pub=%s\n" "$(cut -d" " -f1,2 "$f")"
    done
    printf "agentkeys=%s\n" "$(ssh-add -L | wc -l | tr -d " ")"
    ls "$(dirname "$SSH_AUTH_SOCK")" | sed "s/^/file=/"
  ' _ "$HERE"
}
want_default="pub=$(cut -d' ' -f1,2 "$T/key.pub")"
want_atko="pub=$(cut -d' ' -f1,2 "$T/atko.pub")"

# Both identities: each .pub holds its own key (by ref, not agent order), mode 0600, beside the socket.
# The atko key is loaded second here; also load it first under ORCH_SSH_KEY_REF to show files follow the ref.
o="$(helper ORCH_SSH_KEY_REF="$KEY" ORCH_SSH_ATKO_KEY_REF="$ATKO")"
s="$(sed -n 's/^sock=//p' <<<"$o")"; d="$(dirname "$s")"
grep -qx "default=$d/default.pub" <<<"$o" || fail "ORCH_SSH_DEFAULT_PUB not beside the socket: $o"
grep -qx "atko=$d/atko.pub" <<<"$o" || fail "ORCH_SSH_ATKO_PUB not beside the socket: $o"
[ "$(sed -n 2p < <(grep '^pub=' <<<"$o"))" = "$want_atko" ] || fail "atko.pub is not the atko key: $o"
[ "$(grep '^pub=' <<<"$o" | head -n1)" = "$want_default" ] || fail "default.pub is not the default key: $o"
[ "$(grep -c '^mode=600$' <<<"$o")" -eq 2 ] || fail "pub files not mode 0600: $o"
grep -qx 'agentkeys=2' <<<"$o" || fail "agent does not hold two keys: $o"
grep -q 'PRIVATE' <<<"$o" && fail "private key in output"
grep '^file=' <<<"$o" | grep -qv -e '=agent.sock$' -e '=default.pub$' -e '=atko.pub$' && fail "unexpected file in agent dir: $o"
o="$(helper ORCH_SSH_KEY_REF="$ATKO" ORCH_SSH_ATKO_KEY_REF="$KEY")"
[ "$(grep '^pub=' <<<"$o" | head -n1)" = "$want_atko" ] || fail "default.pub does not follow ORCH_SSH_KEY_REF: $o"
[ "$(grep '^pub=' <<<"$o" | sed -n 2p)" = "$want_default" ] || fail "atko.pub does not follow ORCH_SSH_ATKO_KEY_REF: $o"

# Missing atko key: a warning, not an error; default only, no atko.pub, a stale inherited ORCH_SSH_ATKO_PUB is cleared.
err="$(helper ORCH_SSH_KEY_REF="$KEY" ORCH_SSH_ATKO_KEY_REF='op://x/missing/z' ORCH_SSH_ATKO_PUB=/stale/atko.pub 2>&1 >"$T/o")" || fail "startup failed without the atko key: $err"
o="$(cat "$T/o")"
grep -q 'warning: could not load the atko key' <<<"$err" || fail "no warning for a missing atko key: $err"
grep -qx 'atko=' <<<"$o" || fail "ORCH_SSH_ATKO_PUB set without an atko key: $o"
grep -qx 'file=atko.pub' <<<"$o" && fail "atko.pub written without an atko key"
grep -qx "$want_default" <<<"$o" && grep -qx 'agentkeys=1' <<<"$o" || fail "default key not loaded alone: $o"

# ORCH_SSH_ATKO_KEY_REF=none (or unset, when sourcing the helper directly): skipped without a warning or an op-read call.
: > "$T/op-read-calls"
err="$(helper ORCH_SSH_KEY_REF="$KEY" ORCH_SSH_ATKO_KEY_REF=none 2>&1 >"$T/o")" || fail "startup failed with ORCH_SSH_ATKO_KEY_REF=none: $err"
grep -q 'warning' <<<"$err" && fail "warning with ORCH_SSH_ATKO_KEY_REF=none: $err"
grep -qx 'atko=' "$T/o" || fail "ORCH_SSH_ATKO_PUB set with none"
[ "$(wc -l < "$T/op-read-calls")" -eq 1 ] || fail "op-read called for the atko key with none"

# The same key under both refs is not a second identity: warn, no atko.pub.
err="$(helper ORCH_SSH_KEY_REF="$KEY" ORCH_SSH_ATKO_KEY_REF="$KEY" 2>&1 >"$T/o")" || fail "startup failed with a duplicate atko key: $err"
grep -q 'warning: could not load the atko key' <<<"$err" || fail "no warning for a duplicate atko key: $err"
grep -qx 'atko=' "$T/o" || fail "ORCH_SSH_ATKO_PUB set for a duplicate key"
[ -z "$(ls -d "$T"/orch-ssh.* 2>/dev/null)" ] || fail "helper runs left agent dirs behind"

# Failure path: op-read fails -> startup aborts, nothing left behind.
printf '#!/bin/sh\nexit 1\n' > "$T/bin/op-read"
if ORCH_OP_READ="$T/bin/op-read" TMPDIR="$T" "$HERE/start-personal.sh" --check-agent >/dev/null 2>&1; then fail "expected abort when op-read fails"; fi
[ -z "$(ls -d "$T"/orch-ssh.* 2>/dev/null)" ] || fail "leftover agent dir after failure"

# Missing binary -> startup aborts with a build hint, nothing left behind.
err="$(ORCH_OP_READ="$T/bin/no-such-op-read" TMPDIR="$T" "$HERE/start-personal.sh" --check-agent 2>&1 >/dev/null)" && fail "expected abort when op-read is missing"
grep -q 'op-read' <<<"$err" || fail "missing-binary error does not name op-read: $err"
[ -z "$(ls -d "$T"/orch-ssh.* 2>/dev/null)" ] || fail "leftover agent dir after missing binary"
echo "PASS"
