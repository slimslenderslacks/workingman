#!/usr/bin/env bash
set -euo pipefail

HERE="$(cd "$(dirname "$0")" && pwd)"

# start.sh with a private ssh-agent holding the signing key read from the
# "workingman-personal" vault. The 1Password service account must have read
# access to that vault. Arguments pass through to start.sh. See
# ssh-agent-helper.sh.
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
export ORCH_SSH_KEY_REF="${ORCH_SSH_KEY_REF:-op://workingman-personal/SSH github/private key?ssh-format=openssh}"

# shellcheck source=ssh-agent-helper.sh
. "$HERE/ssh-agent-helper.sh"
start_private_agent
exec_start "$@"
