# Route agents through the LLM gateway ("Self-signed certificate detected")

Every ACP agent talks to Claude through the LLM gateway
(`ANTHROPIC_BASE_URL=https://llm.es.atko.services`) **only when**
`sbx secret ls --json` lists a custom secret that targets
`llm.es.atko.services` and is `global` or scoped to that sandbox. Without one,
acp-wrapper leaves `ANTHROPIC_BASE_URL` unset and the agent goes to
`api.anthropic.com` directly.

On a network with a TLS-inspecting proxy (Okta's "Forward Trust" CA), that
direct path presents a certificate chain the sandbox does not trust, and every
agent reply reads `Unable to connect to API: Self-signed certificate detected`.
The gateway path works, because the sbx proxy re-signs the gateway host with
its own CA, which sandboxes do trust. To make the direct path work as well,
see [custom-ca.md](custom-ca.md).

## Using a personal Anthropic account instead

The gateway is optional. If you have no gateway access, create no gateway
secret and store your own Anthropic credential with sbx instead
(`sbx secret set -g anthropic`; keep it global, for the reason below).
acp-wrapper then leaves `ANTHROPIC_BASE_URL` unset and agents use
`api.anthropic.com` with that credential. On a TLS-inspecting network this
direct path needs [custom-ca.md](custom-ca.md). The rest of this page is about
the gateway path.

## Create the gateway secret

Allow the gateway host through the sbx network policy, then create the global
custom secret. sbx runs `ocm` on the host to mint the token, injects it as
`ANTHROPIC_AUTH_TOKEN`, and refreshes it every 10 minutes:

```bash
sbx policy allow network llm.es.atko.services
sbx secret set-custom \
  --host llm.es.atko.services \
  --env ANTHROPIC_AUTH_TOKEN \
  --command '/usr/local/bin/ocm auth litellm --site llm.es.atko.services --key-type all' \
  --refresh 10m
```

## Keep the gateway secret global

sbx deletes a sandbox-scoped secret when that sandbox is removed. acp-wrapper
recreates sandboxes (the persistent `workingman-agent` sandbox, for example,
whenever its kit, image or gateway settings change), so a scoped secret is
silently lost. acp-wrapper warns about this before it recreates a sandbox.

## Check it

```bash
sbx secret ls --json | jq '.custom_secrets[] | select(.targets | index("llm.es.atko.services")) | .scope'
grep -E 'LLM gateway|LLM TLS' ~/orch/acp-wrapper.log | tail
```

The first command should print `"global"`.

## What every launch checks

- **LLM TLS preflight.** Before the agent starts, acp-wrapper runs `curl` from
  inside the sandbox to the endpoint the agent will use. If that fails, the
  launch fails with the diagnosis (`LLM TLS preflight FAILED` in
  `acp-wrapper.log`, and in the session's error) instead of starting an agent
  that cannot reach the API.
- **git TLS preflight.** Next, acp-wrapper runs `git ls-remote` of github.com
  from inside the sandbox. A rejected certificate fails the launch
  (`git TLS preflight FAILED`) with a hint to set `--extra-ca-certs` /
  `WORKINGMAN_EXTRA_CA_CERTS`, or saying that the configured CA is wrong or
  expired. `workingman-check-ca` tests a CA end to end ([custom-ca.md](custom-ca.md)).

## `sbx ls --json` / `sbx secret ls --json` retries

Every sbx call whose output is parsed as JSON is retried. That covers
`sbx ls --json`, which finds the sandbox to reuse, and `sbx secret ls --json`.
When many sessions start at once (`max_parallel_tasks`), concurrent sbx calls
compete for sbx's docker hub refresh lock. A call can then fail, or print
`WARN: docker hub refresh lock held by another process` (plain, or as a JSON
log line) before or after the document.

Workingman handles this as follows:

- It reads stdout only and skips those lines on either side.
- It decodes only the first value of the expected shape.
- It retries up to 5 times with jittered backoff.
- It runs one such call at a time across wrappers and the daemon. A lock file
  at `~/.workingman/locks/sbx.lock`, beside the sessions root, is held only
  while the call runs.

If every attempt fails, the launch fails with
`sbx ls --json failed after 5 attempts` (or `sbx secret ls --json ...`). It
does not die on `invalid character 'W' after top-level value`, and it does not
quietly fall back to `api.anthropic.com`. The full table of sbx calls is in
[explanation/sandbox-provider-design.md](../explanation/sandbox-provider-design.md).
