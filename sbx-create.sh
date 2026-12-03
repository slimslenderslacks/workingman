#!/usr/bin/env bash
# sbx-create.sh --name <sandbox> [options] [workspace...]
#
# Creates a sandbox wired to its own MCP sub-gateway on the host's
# standalone-codemode gateway, the same way workingman does:
#
#   1. POST <gateway>/gateways {"servers":[...],"dynamic":true}
#      (default: github; dynamic adds mcp-find/mcp-add over the whole catalog)
#   2. MCP_URL = the returned URL, localhost rewritten to host.docker.internal
#   3. sbx create ... --kit $ACP_KIT -e MCP_URL=... plus acp-wrapper's claude
#      env (gateway model aliases, and ANTHROPIC_BASE_URL=https://llm.es.atko.services
#      when sbx holds a secret for that host); allow the gateway port
#   3a. with --llm-proxy-url (the orch daemon's LLM proxy, from
#      $WORKINGMAN_LLM_PROXY_URL): probe <url>/healthz from the host, point
#      ANTHROPIC_BASE_URL at this sandbox's own proxy URL
#      (<url>/s/<sandbox>/<token>, token = HMAC of the name with
#      --llm-proxy-key) instead of the gateway, and allow the proxy's port;
#      when the probe fails, warn and keep the gateway logic.
#      See docs/capsule-llm-proxy.md
#   3b. with --extra-ca-certs: install the CA into the sandbox's trust store
#      (the daemon's own idempotent step, docs/sandbox-custom-ca.md §4.3)
#   4. sbx run --name <sandbox> -e ...   (attach; skip with --no-run)
#
# The gateway is recorded at $WORKINGMAN_GATEWAY_STATE/<sandbox>.json
# (default ~/.workingman/gateways, workingman's own record format), which
# sbx-rm.sh reads to DELETE it.
#
# Options:
#   --name NAME          sandbox name (required)
#   --servers a,b        catalog servers for the gateway (default: github)
#   --static             no mcp-find/mcp-add (default: a dynamic gateway)
#   --gateway-url URL    host gateway (default $WORKINGMAN_MCP_GATEWAY_URL,
#                        else http://localhost:3333)
#   --image IMAGE        template image (default $ACP_IMAGE, else
#                        slimslenderslacks/claude-code-acp:0.90.0)
#   --kit KIT            acp-kit mixin (default $ACP_KIT, else this workspace's
#                        ../acp-kit, else ~/dev/repos/slimslenderslacks/acp-kit;
#                        "" for none). The kit's install step rewrites
#                        claude-acp-client, so it must be as new as the image.
#   --agent AGENT        sbx agent (default: claude)
#   --extra-ca-certs PEM extra CA bundle (a TLS-inspecting VPN's root) to install
#                        into the sandbox (default $WORKINGMAN_EXTRA_CA_CERTS;
#                        "" for none). See docs/sandbox-custom-ca.md
#   --llm-proxy-url URL  the orch daemon's LLM proxy as the host reaches it,
#                        e.g. http://127.0.0.1:7079 (default
#                        $WORKINGMAN_LLM_PROXY_URL; "" for none: the gateway)
#   --llm-proxy-key FILE the proxy's HMAC key (default
#                        ~/.workingman/llm-proxy/key)
#   --no-run             create only; don't attach
#   workspace...         paths to mount (default: current directory)
set -euo pipefail

usage() { sed -n '2,/^set -euo/p' "$0" | sed '$d; s/^# \{0,1\}//'; }
die() { echo "sbx-create: $*" >&2; exit 1; }

# llm_proxy_token NAME KEYFILE: the sandbox's LLM proxy token,
# base64url(HMAC-SHA256(key, name))[:22] — llmproxy.TokenFor, which a Go
# test compares this with. The key is raw bytes, so it goes to openssl as hex;
# only its first 32 bytes count, as in llmproxy.LoadOrCreateKey.
llm_proxy_token() {
  local hexkey
  hexkey=$(head -c 32 "$2" | od -An -v -tx1 | tr -d ' \n')
  printf '%s' "$1" | openssl dgst -sha256 -mac HMAC -macopt "hexkey:$hexkey" -binary |
    base64 | tr '+/' '-_' | tr -d '=\n' | cut -c1-22
}
# For that test only: print the token and exit.
if [ "${1:-}" = "--print-llm-proxy-token" ]; then llm_proxy_token "$2" "$3"; exit 0; fi

NAME=""
SERVERS="github"
GATEWAY_URL="${WORKINGMAN_MCP_GATEWAY_URL:-http://localhost:3333}"
IMAGE="${ACP_IMAGE-slimslenderslacks/claude-code-acp:0.90.0}"
HERE="$(cd "$(dirname "$0")" && pwd)"
if [ -f "$HERE/../acp-kit/spec.yaml" ]; then DEFAULT_KIT="$(cd "$HERE/../acp-kit" && pwd)"
else DEFAULT_KIT="$HOME/dev/repos/slimslenderslacks/acp-kit"; fi
KIT="${ACP_KIT-$DEFAULT_KIT}"
AGENT="claude"
EXTRA_CA="${WORKINGMAN_EXTRA_CA_CERTS-}"
LLM_PROXY_URL="${WORKINGMAN_LLM_PROXY_URL-}"
LLM_PROXY_KEY="$HOME/.workingman/llm-proxy/key"
DYNAMIC=true
RUN=1
WORKSPACES=()
while [ $# -gt 0 ]; do
  case "$1" in
    --name) NAME="${2:?--name needs a value}"; shift 2 ;;
    --name=*) NAME="${1#*=}"; shift ;;
    --servers) SERVERS="${2:?--servers needs a value}"; shift 2 ;;
    --servers=*) SERVERS="${1#*=}"; shift ;;
    --gateway-url) GATEWAY_URL="${2:?--gateway-url needs a value}"; shift 2 ;;
    --gateway-url=*) GATEWAY_URL="${1#*=}"; shift ;;
    --image) IMAGE="${2?--image needs a value}"; shift 2 ;;
    --image=*) IMAGE="${1#*=}"; shift ;;
    --kit) KIT="${2?--kit needs a value}"; shift 2 ;;
    --kit=*) KIT="${1#*=}"; shift ;;
    --agent) AGENT="${2:?--agent needs a value}"; shift 2 ;;
    --extra-ca-certs) EXTRA_CA="${2?--extra-ca-certs needs a value}"; shift 2 ;;
    --extra-ca-certs=*) EXTRA_CA="${1#*=}"; shift ;;
    --llm-proxy-url) LLM_PROXY_URL="${2?--llm-proxy-url needs a value}"; shift 2 ;;
    --llm-proxy-url=*) LLM_PROXY_URL="${1#*=}"; shift ;;
    --llm-proxy-key) LLM_PROXY_KEY="${2:?--llm-proxy-key needs a value}"; shift 2 ;;
    --llm-proxy-key=*) LLM_PROXY_KEY="${1#*=}"; shift ;;
    --no-run) RUN=0; shift ;;
    --static) DYNAMIC=false; shift ;;
    -h|--help) usage; exit 0 ;;
    -*) die "unknown option $1 (see --help)" ;;
    *) WORKSPACES+=("$1"); shift ;;
  esac
done
[ -n "$NAME" ] || die "--name is required (see --help)"
case "$NAME" in */*|.|..) die "invalid sandbox name '$NAME'" ;; esac
[ ${#WORKSPACES[@]} -gt 0 ] || WORKSPACES=("$PWD")
for bin in sbx curl jq; do command -v "$bin" >/dev/null || die "'$bin' not found on PATH"; done

# The extra CA is validated before anything is minted or created. Only its
# CERTIFICATE blocks are sent, as the daemon sends its normalized bundle.
EXTRA_CA_B64=""
if [ -n "$EXTRA_CA" ]; then
  [ -r "$EXTRA_CA" ] || die "--extra-ca-certs: cannot read '$EXTRA_CA'"
  grep -q -- '-----BEGIN CERTIFICATE-----' "$EXTRA_CA" ||
    die "--extra-ca-certs: no PEM certificate in '$EXTRA_CA' (DER? convert with: openssl x509 -inform DER -in '$EXTRA_CA' -out '$EXTRA_CA.pem')"
  EXTRA_CA_B64=$(sed -n '/-----BEGIN CERTIFICATE-----/,/-----END CERTIFICATE-----/p' "$EXTRA_CA" | base64 | tr -d '\n')
fi
# Byte-identical to sbx.ExtraCAScript (internal/sbx/extraca.go); a Go test
# keeps the two in sync.
EXTRA_CA_SCRIPT=$(cat <<'WORKINGMAN_EXTRA_CA_EOF'
set -eu
dst=${WORKINGMAN_EXTRA_CA_DST:-/usr/local/share/ca-certificates/workingman-extra-ca.crt}
bundle=${WORKINGMAN_EXTRA_CA_BUNDLE:-/etc/ssl/certs/ca-certificates.crt}
tmp=$(mktemp)
trap 'rm -f "$tmp"' EXIT
printf '%s' "$1" | base64 -d >"$tmp"
grep -q -- '-----BEGIN CERTIFICATE-----' "$tmp" || { echo "workingman-extra-ca: no PEM certificate in input" >&2; exit 2; }
if [ "$(id -u)" = 0 ]; then as_root=; else as_root="sudo -n"; fi
first=$(sed -n 2p "$tmp")
if cmp -s "$tmp" "$dst" && grep -qxF "$first" "$bundle"; then
  echo "workingman-extra-ca: already installed" >&2; exit 0
fi
$as_root install -m 0644 "$tmp" "$dst"
$as_root update-ca-certificates >/dev/null
grep -qxF "$first" "$bundle" || { echo "workingman-extra-ca: $bundle does not contain the extra CA after update-ca-certificates" >&2; exit 1; }
echo "workingman-extra-ca: installed $dst" >&2
WORKINGMAN_EXTRA_CA_EOF
)

STATE_DIR="${WORKINGMAN_GATEWAY_STATE:-$HOME/.workingman/gateways}"
RECORD="$STATE_DIR/$NAME.json"
GATEWAY_URL="${GATEWAY_URL%/}"

if sbx ls --json 2>/dev/null | jq -e --arg n "$NAME" '(if type == "array" then .[] else .sandboxes[]? end) | select(.name == $n)' >/dev/null; then
  die "sandbox '$NAME' already exists; remove it first with ./sbx-rm.sh --name $NAME"
fi
curl -fsS -m 5 "$GATEWAY_URL/healthz" >/dev/null || die "gateway not reachable at $GATEWAY_URL/healthz"

# 1. Mint the sub-gateway.
body=$(jq -cn --arg s "$SERVERS" --argjson d "$DYNAMIC" '{servers: ($s | split(",") | map(select(length > 0))), dynamic: $d}')
resp=$(curl -sS -m 120 -w '\n%{http_code}' -X POST "$GATEWAY_URL/gateways" \
  -H 'Content-Type: application/json' -d "$body")
code=${resp##*$'\n'}; resp=${resp%$'\n'*}
[ "$code" = 201 ] || die "POST $GATEWAY_URL/gateways $body -> $code: $resp"
GW_ID=$(jq -r .id <<<"$resp"); GW_URL=$(jq -r .url <<<"$resp")
echo "sbx-create: gateway $GW_ID over [$SERVERS] (dynamic: $DYNAMIC)"

delete_gateway() { curl -sS -m 15 -o /dev/null -X DELETE "$GATEWAY_URL/gateways/$GW_ID" || true; }
trap 'echo "sbx-create: failed; deleting gateway $GW_ID" >&2; delete_gateway' ERR

# 2. The sandbox reaches the host's loopback as host.docker.internal.
MCP_URL=$(sed -E 's#^(https?://)(localhost|127\.0\.0\.1|\[::1\])([:/]|$)#\1host.docker.internal\3#' <<<"$GW_URL")
PORT=$(sed -E 's#^https?://[^/]*:([0-9]+).*#\1#' <<<"$GW_URL")
[[ "$PORT" =~ ^[0-9]+$ ]] || PORT=80
echo "sbx-create: MCP_URL=$MCP_URL"

# 3. Create the sandbox with MCP_URL and acp-wrapper's claude env (claudeEnv,
# and ANTHROPIC_BASE_URL only when sbx can authenticate to the LLM gateway:
# its proxy swaps in the real credential only for requests to that host).
LLM_GATEWAY_HOST=llm.es.atko.services
CLAUDE_ENV=(
  -e "MCP_URL=$MCP_URL"
  -e "ANTHROPIC_DEFAULT_OPUS_MODEL=claude-opus-5-5[1m]"
  -e "ANTHROPIC_DEFAULT_SONNET_MODEL=claude-sonnet-5-5[1m]"
  -e "ANTHROPIC_DEFAULT_HAIKU_MODEL=claude-haiku-5-5"
  -e "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1"
  -e "CLAUDE_CODE_DISABLE_EXPERIMENTAL_BETAS=1"
)
# With the orch daemon's LLM proxy (3a), the sandbox reaches it as
# host.docker.internal:<port> on its own per-sandbox URL; the gateway secret
# and its policy stay as the fallback route.
LLM_PROXY_SANDBOX_URL=""
LLM_PROXY_PORT=""
if [ -n "$LLM_PROXY_URL" ]; then
  LLM_PROXY_URL="${LLM_PROXY_URL%/}"
  LLM_PROXY_PORT=$(sed -E 's#^https?://[^/]*:([0-9]+).*#\1#' <<<"$LLM_PROXY_URL")
  if ! [[ "$LLM_PROXY_PORT" =~ ^[0-9]+$ ]]; then
    echo "sbx-create: WARNING --llm-proxy-url $LLM_PROXY_URL has no port; not using the LLM proxy" >&2
  elif [ ! -r "$LLM_PROXY_KEY" ]; then
    echo "sbx-create: WARNING LLM proxy key $LLM_PROXY_KEY not readable (does orch run with --llm-proxy?); not using the LLM proxy" >&2
  elif ! command -v openssl >/dev/null; then
    echo "sbx-create: WARNING 'openssl' not found; not using the LLM proxy" >&2
  elif ! curl -fsS -m 5 -o /dev/null "$LLM_PROXY_URL/healthz"; then
    echo "sbx-create: WARNING LLM proxy not answering at $LLM_PROXY_URL/healthz; using the gateway logic" >&2
  else
    LLM_PROXY_SANDBOX_URL="http://host.docker.internal:$LLM_PROXY_PORT/s/$NAME/$(llm_proxy_token "$NAME" "$LLM_PROXY_KEY")"
  fi
fi
if [ -n "$LLM_PROXY_SANDBOX_URL" ]; then
  CLAUDE_ENV+=(-e "ANTHROPIC_BASE_URL=$LLM_PROXY_SANDBOX_URL")
  echo "sbx-create: LLM proxy http://host.docker.internal:$LLM_PROXY_PORT/s/$NAME/…"
elif sbx secret ls --json 2>/dev/null | jq -e --arg h "$LLM_GATEWAY_HOST" --arg n "$NAME" \
    '.custom_secrets[]? | select(.scope == "global" or .scope == $n) | select(.targets | index($h))' >/dev/null; then
  CLAUDE_ENV+=(-e "ANTHROPIC_BASE_URL=https://$LLM_GATEWAY_HOST")
  echo "sbx-create: LLM gateway $LLM_GATEWAY_HOST"
else
  echo "sbx-create: WARNING no sbx secret targets $LLM_GATEWAY_HOST; using the default Anthropic API" >&2
fi
args=(create "$AGENT" --name "$NAME" "${CLAUDE_ENV[@]}")
[ -n "$KIT" ] && args+=(--kit "$KIT")
[ -n "$IMAGE" ] && args+=(-t "$IMAGE" --pull missing)
sbx "${args[@]}" "${WORKSPACES[@]}"
sbx policy allow network --sandbox "$NAME" "host.docker.internal:$PORT,localhost:$PORT" >/dev/null
if [ -n "$LLM_PROXY_SANDBOX_URL" ]; then
  sbx policy allow network --sandbox "$NAME" "host.docker.internal:$LLM_PROXY_PORT,localhost:$LLM_PROXY_PORT" >/dev/null
fi
if [ -n "$EXTRA_CA_B64" ]; then
  sbx exec "$NAME" -- sh -c "$EXTRA_CA_SCRIPT" sh "$EXTRA_CA_B64"
  echo "sbx-create: extra CA $EXTRA_CA installed"
fi

mkdir -p "$STATE_DIR"
jq -n --arg sandbox "$NAME" --arg base "$GATEWAY_URL" --arg id "$GW_ID" --arg url "$GW_URL" \
  --arg surl "$MCP_URL" --arg s "$SERVERS" --argjson d "$DYNAMIC" --arg now "$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
  '($s | split(",") | map(select(length > 0))) as $servers |
   {sandbox: $sandbox, base_url: $base, id: $id, url: $url, sandbox_url: $surl,
    requested: $servers, servers: $servers, dynamic: $d, created_at: $now}' >"$RECORD"
trap - ERR
echo "sbx-create: sandbox $NAME created (gateway recorded in $RECORD)"

# 4. Attach.
if [ "$RUN" = 1 ]; then
  exec sbx run --name "$NAME" "${CLAUDE_ENV[@]}"
fi
