# SSH agent flow: signing in sandboxes, pushing from the host

How the private ssh-agent reaches sandboxes, what it is used for, and why no
sandbox pushes. The daemon is the only thing that pushes to git: sandboxes use
the forwarded agent to **sign** commits only, and every push runs in the
daemon, on the host, through `internal/hostgit`.

## How SSH_AUTH_SOCK flows

1. `start-okta.sh` / `start-personal.sh` (via `ssh-agent-helper.sh`) start a
   private `ssh-agent` (`$TMPDIR/orch-ssh.*/agent.sock`), load one key into it
   from 1Password (`op-read "$ORCH_SSH_KEY_REF" | ssh-add -`), export
   `SSH_AUTH_SOCK` to that socket and `exec start.sh`, handing it the agent via
   `ORCH_AGENT_PID` / `ORCH_AGENT_DIR` so it kills only an agent those scripts
   started. `start.sh` itself requires a live agent with a key in
   `SSH_AUTH_SOCK` and no longer touches 1Password.
2. `start.sh` then runs `sbx daemon stop; sbx daemon start -d` (output discarded, `|| true`)
   so **sandboxd inherits that SSH_AUTH_SOCK**, and starts `orch daemon` with
   it too.
3. sbx exposes an agent in every sandbox at `/run/ssh-agent.sock` (set as the
   sandbox's `SSH_AUTH_SOCK`), proxying to whatever agent *sandboxd* was launched
   with. Not the sbx client's env, not a bind-mounted host socket.
4. `acpwrapper` deliberately leaves `SSH_AUTH_SOCK` alone and only injects git
   signing config (`gitsign.Signing.EnvArgs`, `gpg.ssh.program=ssh-keygen`,
   each repo's key chosen by its project.yaml org, see
   [how-to/ssh-signing.md](../how-to/ssh-signing.md#inside-the-sandbox)), then
   runs the signing preflight (`gitsign.Preflight`, `ssh-add -L`: the agent
   must hold each key the session's repos sign with). Inside the sandbox the forwarded agent is used **for signing only**: a commit agent's
   commits and rebases, a task agent's commits on its task branch, the archive
   agent's final commit.
5. No sandbox pushes. The commit agent has no push mode, the archive agent
   only commits, and neither sandbox is granted egress to the git host, so a
   `git push` inside one fails at the network. There is no push preflight
   either: acp-wrapper has no `--push` flag and gitsign no push probe.
6. `wsp.go:sshURLFromIdentity` turns every wsp identity into `git@host:org/repo.git`,
   so repos cloned/registered by wsp have **ssh** remotes. The daemon pushes
   them from the host (next section), authenticating with its own
   `SSH_AUTH_SOCK` — the same private agent, reached directly rather than
   through sandboxd.

## Pushing from the host

Every push is the daemon's, and all of them go through one rule,
`publishAhead` (`internal/daemon/publish.go`): per repo, `hostgit.CheckAhead`
against the pinned URL, then `pushProjectBranch` for what is ahead. Three
things call it:

- the **review loop**, before every review-agent launch on a watched project
  (`review: true` or an open PR): `dispatchReviewAgent` takes the commit
  reservation and `publishThenReview` publishes every repo that is ahead of
  (or missing on) the remote, so a review agent never runs with
  committed-but-unpublished work. A repo whose remote is behind or diverged
  from the local branch (a reviewer's "Commit suggestion", GitHub's "Update
  branch") is not pushed: the project is blocked with that reason. What was
  published shows in the state snapshot as `review_poll.last_publish`;
- the **archive** (`:cleanup`), after the archive agent's session ends with
  `cleaned: true`, for each repo whose project branch is ahead of the remote
  (`internal/daemon/archive_push.go`); only then does the daemon write
  `archive: true`. This is the only publish a non-review project ever gets;
- a **push task** (`source.kind: pr-push`), now a manual/legacy path: the
  review agent no longer writes them, but an existing or hand-written one
  still runs, with no commit agent, when it reaches the head of the commit
  queue (`internal/daemon/push.go`). It gets the same behind/diverged
  pre-check, and a repo already level with the remote is an up-to-date
  success.

Each push is a plain fast-forward of `refs/heads/<project branch>`, never
forced, with an upstream recorded only on a first publish, verified afterwards
by reading the remote ref back, and audit-logged (`publish_check` per repo,
then `push`). A dirty shared checkout is audit-warned (`publish_dirty`) and
pushed anyway: only commits are published. A rejection blocks the project (and
a push task) or fails the cleanup with git's output; nothing retries it with
`--force`.

### Why on the host, and why hardened

Taking pushes out of sandboxes takes GitHub write access away from agents:
with no egress to the git host and no push step in any prompt, an agent can
only produce commits, and only the daemon decides what is published. (The
review agent's GitHub MCP is restricted separately; see
[mcp-gateway.md](mcp-gateway.md), "Review agent GitHub access".)

But the daemon's git on the host reads the very repos agents write. Task
sandboxes mount each repo's git common dir read-write, so an agent can edit
`.git/config`, `.git/hooks`, `.git/info/attributes` and the object
directory's alternates — and much of git's config names programs to run
(hooks, `core.fsmonitor`, `core.sshCommand`, credential helpers, filter and
merge drivers, `url.*.insteadOf` redirects to an `ext::` URL, …). A naive
`git push` by the daemon would run agent-controlled code on the host, or send
the branch wherever the agent pointed `origin`.

So every git command the daemon runs on the host goes through one helper,
`internal/hostgit` (pushes, the integration pre-checks in
`prepareIntegration`, `finishCommittedTask`'s ancestor checks, worktree
creation, the workspace manager's fetches, the review loop's git). It:

- **disables hooks**: `core.hooksPath=/dev/null`, and `--no-verify` on push;
- **neutralises program-running config**: `core.fsmonitor=false`, an empty
  `credential.helper` (clearing every helper configured before it) and
  `core.askPass`, pinned pager/editor, `core.alternateRefsCommand=true`,
  `core.attributesFile=/dev/null`, pinned `gpg.*program`s, every
  `filter.<driver>` made a pass-through, every `merge.<driver>.driver` and
  `hook.<name>.command` made a no-op, `--receive-pack`/`--upload-pack` pinned,
  `--no-ext-diff --no-textconv`, and `GIT_ALLOW_PROTOCOL=ssh:https:file` (no
  `ext::` or remote helpers). The overrides go in through
  `GIT_CONFIG_COUNT`/`KEY`/`VALUE`, which beat every config file;
- **pins the ssh command**: `GIT_SSH_COMMAND=ssh` and `core.sshCommand=ssh`,
  so a `core.sshCommand` in the repo's config is never run;
- **ignores the host's own git config** (`GIT_CONFIG_NOSYSTEM=1`,
  `GIT_CONFIG_GLOBAL=/dev/null`) and scrubs inherited `GIT_*` variables, so
  only the repo's config — neutralised as above — and the pinned values apply;
- **pins the remote URL**: a push never runs in the repo itself. It runs in a
  throwaway bare "clean room" repo that borrows the repo's objects through
  `objects/info/alternates`, against the URL derived from project.yaml's
  `org`/`name` (`hostgit.IdentityURL`, `git@github.com:<org>/<name>.git`), so
  `origin`, `remote.*.pushurl` and `url.*.insteadOf`/`pushInsteadOf` are never
  read for the network operation.

The full list, and what is not covered (submodules' own drivers, LFS), is in
the `internal/hostgit` package doc.

**Known gap.** Scrubbing inherited `GIT_*` variables also drops the
`GIT_SSH_COMMAND='ssh -o IdentityAgent=SSH_AUTH_SOCK'` that `orch` sets at
startup (`pinHostGitToPrivateAgent`, `cmd/orch/main.go`). hostgit's plain
`ssh` still reads the host user's `~/.ssh/config`, so on a host whose config
sets `IdentityAgent` to 1Password's agent, the daemon's pushes and fetches
authenticate through 1Password rather than the private agent. Where that
matters, scope the `IdentityAgent` line in `~/.ssh/config` so it does not
apply to `github.com`.

## 1Password usage

1Password is read exactly once, at startup: the start-okta.sh /
start-personal.sh `op-read "$ORCH_SSH_KEY_REF"` (step 1). The key then lives
only in the private agent's memory until the daemon stops (start.sh's background supervisor kills the agent when `orch daemon` exits, e.g. on `start.sh --stop`). Every later consumer reuses that agent and
never reaches 1Password:

| Site | When | Touches 1Password? |
|------|------|--------------------|
| `start-*.sh` `op-read \| ssh-add -` | once per start | **yes — the only call** |
| `start.sh` `sbx daemon stop/start -d`, `check-signing.sh --yes` | startup | no: binds sandboxd to the in-memory agent |
| `check-signing.sh` (manual / cron) restart of sandboxd | on demand | no: re-reads the agent *socket* from start.sh's env, never the key |
| `gitsign.Preflight` (`sbx exec ... ssh-add -L`) | every ACP / `:session` launch | no: queries the forwarded agent |
| sandbox `git commit` / `git rebase` | per commit | no: `gpg.ssh.program=ssh-keygen` + forwarded agent |
| daemon push / fetch through `hostgit` | per review-agent launch, push task or cleanup, per workspace fetch | no, unless `~/.ssh/config` sets `IdentityAgent` to 1Password's agent for github.com: plain `ssh` with the daemon's `SSH_AUTH_SOCK` (see the known gap above) |
| host-side `wsp` (workspace provisioning) | per workspace create / repo add | no: orch sets `GIT_SSH_COMMAND=... -o IdentityAgent=SSH_AUTH_SOCK` and `gpg.ssh.program=ssh-keygen` at startup, overriding a 1Password `IdentityAgent` in `~/.ssh/config` or `op-ssh-sign` in git config |
| `gitsign.Resolve` / `Identity` (`git config --get`) | per launch | no: reads config only |

If the private agent itself is empty or dead, the only fix is restarting
start-okta.sh / start-personal.sh, which costs one new `op-read`. `test/start-agent.sh` (with a stub
op-read via `ORCH_OP_READ`) asserts it is called exactly once.

### op-read: Go SDK + service account

`op-read` (`cmd/op-read`, logic in `internal/onepassword`) replaces the `op`
CLI. It uses the 1Password Go SDK (`github.com/1password/onepassword-sdk-go`,
pure Go, no CGO), authenticated as a 1Password **service account**, so there
is no `op signin`, unlocked CLI session or biometric prompt. It writes the
secret to stdout only, for the start-*.sh scripts to pipe into `ssh-add -`; errors name the
reference, never the token or the key.

- **Token.** `OP_SERVICE_ACCOUNT_TOKEN` if set (CI, sandboxes, tests);
  otherwise, on macOS,
  `security find-generic-password -a jim.clark -s workingman:service_account -w`
  (service, account and keychain overridable with `OP_SA_KEYCHAIN_SERVICE`,
  `OP_SA_KEYCHAIN_ACCOUNT`, `OP_SA_KEYCHAIN`). standalone-codemode's gateway
  reads the same item, and `standalone-codemode-setup` stores it. To seed it
  by hand (also documented in comments in start-okta.sh and start-personal.sh),
  copy the token to the clipboard and run (`-U` replaces an existing item):

  ```sh
  printf 'add-generic-password -U -a jim.clark -s workingman:service_account -w %s\n' "$(pbpaste)" | security -i
  ```

  (Not `security add-generic-password ... -w` with no value: its prompt
  keeps only 128 characters, and a service account token is far longer.)
  To keep it in a separate keychain file instead of the login keychain, put
  its name after `%s` in the format and set `OP_SA_KEYCHAIN=<name>.keychain-db`.
- **Reference.** `ORCH_SSH_KEY_REF`, default
  `op://workingman/SSH github/private key?ssh-format=openssh`. A service account
  only sees vaults it has been granted and **never a Personal vault**, so the
  SSH key item has to be moved or copied into a shared vault (here
  `workingman`) that the service account can read.
- **Format.** The SDK's `Secrets().Resolve` honours `?ssh-format=openssh` on an
  SSH key's private key field. As a belt-and-braces fallback, if a reference
  asks for that format but the value comes back as a PKCS#1/PKCS#8/SEC 1 PEM
  key, op-read converts it to OpenSSH with `golang.org/x/crypto/ssh` before
  writing it, so ssh-agent always gets an openssh-format key.

## When signing or pushing fails

Signing and the host push use the same private agent, by different routes:
sandboxes through sandboxd's forwarded `/run/ssh-agent.sock`, the daemon
directly through its own `SSH_AUTH_SOCK`. Likely causes, most likely first:

1. **sandboxd restarted without the private agent.** If Docker Desktop/sbx restarts
   sandboxd (update, crash, sleep/wake) it comes back bound to the launchd system
   agent, so every sandbox, new or reused, sees an empty agent and signing
   degrades: the signing preflight (`withSigningPreflightResult`) drops
   signing and records `SigningBroken` in `session.json`, and commits are made
   unsigned. The daemon's own pushes are unaffected. `check-signing.sh`
   detects and repairs this, but nothing runs it automatically, and
   `start.sh` hides failures of `sbx daemon stop/start` (`>/dev/null || true`),
   so a failed restart at startup is silent.
2. **The private agent died or holds the wrong key.** The agent lives and dies
   with `start.sh`, and holds a *single* key from `ORCH_SSH_KEY_REF`, chosen
   as the signing key. If it is not a key GitHub authorises for the repo/org
   (SSO authorisation, deploy key, a different account), signing works but
   the daemon's push is denied: the project blocks (or the cleanup fails)
   with `Permission denied (publickey)` in git's output.
3. **The host cannot reach github.com over ssh**, or the host key is not in
   the host user's `known_hosts`: the same push failure, with git's output
   naming it. hostgit's `ssh` uses the host user's ssh config and
   `known_hosts`.

To tell which:

- `./check-signing.sh --check`: private agent OK? sandbox agent empty? Also
  checks that github.com accepts the key (cause 1/2).
- `sbx exec <name> -- ssh-add -l`: key listed in a sandbox? Compare its
  fingerprint with the key GitHub authorises for the repo (cause 2).
- On the host, with the daemon's `SSH_AUTH_SOCK`: `ssh -T git@github.com`
  shows `Permission denied (publickey)` (2) or `Host key verification failed`
  / a timeout (3).
- The audit log's `push`, `push_task_failed` and `archive_push_failed` events
  carry the URL, the local and remote tips and git's error.
