#!/usr/bin/env bash
set -euo pipefail

HERE="$(cd "$(dirname "$0")" && pwd)"

export WORKINGMAN_EXTRA_CA_CERTS=~/.workingman/extra-ca.pem

# Start the private ssh-agent, load the signing key from the "workingman" vault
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
export ORCH_SSH_KEY_REF="${ORCH_SSH_KEY_REF:-op://workingman/SSH github/private key?ssh-format=openssh}"

# shellcheck source=ssh-agent-helper.sh
. "$HERE/ssh-agent-helper.sh"
start_private_agent
exec_start "$@"
