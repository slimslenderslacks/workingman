#!/usr/bin/env bash
set -euo pipefail

# Resolve this script's real directory through symlinks (a brew bin link
# points into libexec, where ssh-agent-helper.sh and start.sh live).
# Portable: macOS has no `readlink -f`.
src="${BASH_SOURCE[0]}"
while [ -L "$src" ]; do
  dir="$(cd -P "$(dirname "$src")" && pwd)"
  src="$(readlink "$src")"
  case "$src" in /*) ;; *) src="$dir/$src" ;; esac
done
HERE="$(cd -P "$(dirname "$src")" && pwd)"

export WORKINGMAN_EXTRA_CA_CERTS=~/.workingman/extra-ca.pem

# Start the private ssh-agent, load the two signing keys from the "workingman" vault
# via op-read, and export SSH_AUTH_SOCK for start.sh. See ssh-agent-helper.sh.
# A service account cannot see a Personal vault, so the item must live in a
# shared vault granted to the service account.
# The service account token comes from OP_SERVICE_ACCOUNT_TOKEN if set, else the
# macOS keychain item with service "workingman:service_account" and account
# "jim.clark" (override with OP_SA_KEYCHAIN_SERVICE / OP_SA_KEYCHAIN_ACCOUNT /
# OP_SA_KEYCHAIN). standalone-codemode-setup stores it; to seed it by hand,
# copy the token to the clipboard and run
#
#   printf 'add-generic-password -U -a jim.clark -s workingman:service_account -w %s\n' "$(pbpaste)" | security -i
#
# (not `security add-generic-password -w` with no value: its prompt keeps only
# 128 characters, and a service account token is far longer). To keep it in a
# separate keychain file instead of the login keychain, put its name after %s
# in the format and set OP_SA_KEYCHAIN=<name>.keychain-db.
# ORCH_SSH_KEY_REF: the op:// reference to the openssh-format default signing
# key, used for every repo outside the atko* orgs.
# Set it to read the key from a different vault or item, e.g.
#
#   ORCH_SSH_KEY_REF='op://<vault>/SSH github/private key?ssh-format=openssh' ./start-okta.sh
#
# Unset, it defaults to the "workingman" vault below. start-okta.sh and
# start-personal.sh both read this variable, so prefer setting it inline over
# exporting it from a shell profile.
DEFAULT_SSH_KEY_REF='op://workingman/SSH github/private key?ssh-format=openssh'
if [ -n "${ORCH_SSH_KEY_REF:-}" ]; then
  echo "start: using ORCH_SSH_KEY_REF from the environment: $ORCH_SSH_KEY_REF"
else
  ORCH_SSH_KEY_REF="$DEFAULT_SSH_KEY_REF"
  echo "start: using default Okta key reference: $ORCH_SSH_KEY_REF (set ORCH_SSH_KEY_REF to override)"
fi
export ORCH_SSH_KEY_REF

# ORCH_SSH_ATKO_KEY_REF: the op:// reference to the second identity, the key
# for repos in the atko* (Okta) orgs (the private half of
# ~/.ssh/github-okta.pub). Unset, it defaults to the "SSH github okta" item in
# the same vault. If it cannot be loaded, startup warns and continues with the
# default key only (atko* repos then fail to sign); set it to `none` to skip it
# without the warning.
DEFAULT_SSH_ATKO_KEY_REF='op://workingman/SSH github okta/private key?ssh-format=openssh'
if [ -n "${ORCH_SSH_ATKO_KEY_REF:-}" ]; then
  echo "start: using ORCH_SSH_ATKO_KEY_REF from the environment: $ORCH_SSH_ATKO_KEY_REF"
else
  ORCH_SSH_ATKO_KEY_REF="$DEFAULT_SSH_ATKO_KEY_REF"
  echo "start: using default atko key reference: $ORCH_SSH_ATKO_KEY_REF (set ORCH_SSH_ATKO_KEY_REF to override, or to 'none' to skip)"
fi
export ORCH_SSH_ATKO_KEY_REF

# shellcheck source=ssh-agent-helper.sh
. "$HERE/ssh-agent-helper.sh"
start_private_agent
exec_start "$@"
