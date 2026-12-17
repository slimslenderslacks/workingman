# SSH agent flow: signing in sandboxes, pushing from the host

How the private ssh-agent reaches sandboxes, what it is used for, and why no
sandbox pushes. The split of responsibilities is:

- **sandboxes create and sign commits**, with the forwarded agent and the
  identity for the repo's org (default, or atko for the atko\* orgs);
- **the daemon clones and pushes**, on the host, through `internal/hostgit`
  and `wsp`, with an ssh transport pinned per repo org: the daemon's agent
  pinned to its default key, or `/usr/local/bin/ocm handler ssh` for atko\*
  repos, with no fallback between them (see
  [Which credential a host push / clone uses](#which-credential-a-host-push--clone-uses)).

## How SSH_AUTH_SOCK flows

1. `service.sh` (`workingman-service`, the `brew services` job; via
   `ssh-agent-helper.sh`) starts a
   private `ssh-agent` (`$TMPDIR/orch-ssh.*/agent.sock`) and loads two
   identities into it from 1Password: the **default** key
   (`op-read "$ORCH_SSH_KEY_REF" | ssh-add -`, required) and the **atko** key
   for the atko\* orgs (`ORCH_SSH_ATKO_KEY_REF`, optional: a failed load is a
   warning and atko\* repos then cannot be signed). Each identity's public half
   is written beside the socket as `default.pub` / `atko.pub` and exported as
   `ORCH_SSH_DEFAULT_PUB` / `ORCH_SSH_ATKO_PUB`
   ([setup-scripts.md](../reference/setup-scripts.md#agent-identities-and-public-key-files)).
   Both refs come from `~/.workingman/daemon.yaml` (`orch setup --print-env`)
   unless set in the environment. service.sh exports `SSH_AUTH_SOCK` to that
   socket and owns the agent in-process: its EXIT trap calls `_agent_cleanup`,
   which kills the agent and removes its socket dir, so the agent lives exactly
   as long as service.sh.
2. service.sh then runs `sbx daemon stop; sbx daemon start -d` (output
   discarded; a failed start aborts startup) so **sandboxd inherits that
   SSH_AUTH_SOCK**, runs `check-signing.sh --yes`, and starts `orch daemon`
   with it too.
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
   so repos cloned/registered by wsp have **ssh** remotes. The daemon clones
   them (wsp) and pushes them (next section) from the host, with the
   transport for the repo's org: the same private agent reached directly
   (not through sandboxd) and pinned to the default key, or `ocm` for
   atko\* repos.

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
- **pins the ssh command**: `GIT_SSH_COMMAND` / `GIT_SSH_VARIANT` and the
  matching `core.sshCommand` / `ssh.variant` overrides are set on every
  command to the transport the daemon picked for the repo (next section), so
  a `core.sshCommand` in the repo's config is never run;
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

## Which credential a host push / clone uses

Every git operation the daemon runs on the host that reaches the network goes
through one pinned ssh transport, picked per repo from the org in
project.yaml. These are pushes and their `ls-remote` checks
(`hostgit.Push`, `RemoteRef`, `Verify`, `CheckAhead`), the workspace
base-branch fetch (`hostgit.Fetch` from `applyBaseBranches`), and `wsp`'s
clones and registry adds. That org is the same one the pinned URL is built
from, so the URL and the credential cannot disagree. The policy is installed
once at startup (`installHostGitSSHPolicy` in `cmd/orch/main.go`, built in
`cmd/orch/sshpolicy.go`, `hostgit.SetPolicy`):

| Repo | `transport` | What git runs for ssh |
|------|-------------|------------------------|
| github.com org matching `--ssh-ocm-orgs` (default `atko*`; comma-separated `path.Match` globs, case-insensitive) | `ocm` | `/usr/local/bin/ocm handler ssh` (`--ssh-ocm-bin`), `GIT_SSH_VARIANT` from `--ssh-ocm-variant` (default `ssh`) |
| everything else: other orgs, other hosts, commands with no URL | `daemon-agent` | `ssh -o IdentityAgent=<abs agent socket> -o IdentitiesOnly=yes -o IdentityFile=<default.pub> -o BatchMode=yes` |

- **The transport beats the host's own config.** It is rendered as
  `GIT_SSH_COMMAND` (every argument shell-quoted) and `GIT_SSH_VARIANT`, which
  beat any `core.sshCommand`, including gitconfig-okta's `ocm handler ssh` and
  a global `ssh -i …`. The `-o` options beat a `Host * IdentityAgent <1Password>`
  in `~/.ssh/config`, so 1Password's agent is never asked and no fingerprint
  prompt appears. `includeIf "hasconfig:remote.*.url:…"` plays no part:
  hostgit reads no global config, its clean room has no remotes, and repo
  remotes are agent-writable anyway.
- **daemon-agent pins the default identity.** The `IdentityFile` is
  `ORCH_SSH_DEFAULT_PUB`, or `default.pub` beside the socket when that is
  unset, never "the first key in the agent". The agent also holds the atko
  key, but that key is only for signing in sandboxes. Its fingerprint is the
  `key` field of the audit events.
- **ocm** is resolved at startup to an absolute, symlink-free path of a
  regular executable file. The daemon passes no options of its own to it. It
  inherits the daemon's environment (`SSH_AUTH_SOCK` is the daemon agent),
  with stdin from `/dev/null`, and is bounded by the push's 5-minute timeout.
- **No fallback.** When the transport a URL selects is unavailable, the
  command fails before git runs, with one of these reasons. It never tries
  the other transport, or plain `ssh` through `~/.ssh/config`:
  - `no daemon ssh-agent`: `SSH_AUTH_SOCK` is unset or the macOS launchd
    agent, the socket is missing, or the default `.pub` is missing or
    unreadable. Every non-atko push and clone fails.
  - `ocm not found: atko repos require it`: `--ssh-ocm-bin` is missing or not
    executable, which is also logged at startup as `host_git_ssh_ocm_missing`.
    Only atko\* pushes and clones fail.

  A push blocks the project (or fails the cleanup) with
  `<reason> (ssh transport "<name>" for <url>; no fallback)` in
  `blocked_reason`. A workspace create or repo add fails with
  `wsp: <repo>: ssh transport "<name>": <reason>`. Local commands that need
  no URL still run.
- **wsp** gets the same rule through a per-invocation environment
  (`internal/workspace/wsp.go`): the inherited `GIT_SSH_COMMAND`,
  `GIT_SSH_VARIANT` and `GIT_SSH` are replaced by the transport's. One `wsp`
  command can carry only one transport, so a mixed-org workspace is built
  with `wsp new` for the first transport group and one `wsp repo add` per
  other group. `wsp registry add <url>` runs with that URL's transport. orch
  no longer sets a process-wide `GIT_SSH_COMMAND`. At startup it only appends
  `gpg.ssh.program=ssh-keygen` (`pinHostGitSigningProgram`, logged as
  `host_git_env`).
- **Audit.** At startup, `host_git_ssh` logs `ocm_orgs`, `daemon_agent`
  (the rendered command, or `unavailable: <reason>`), `key`, `ocm` and
  `ocm_variant`. Each `push`, `publish_check_failed`, `push_task_failed` and
  `archive_push_failed` event carries `transport` (`daemon-agent` / `ocm`)
  and, for daemon-agent, `key` (`SHA256:…`).
- **Trust.** project.yaml already pins the push URL, and the transport is
  derived from the same org, so choosing it adds no new authority. An agent
  editing `.git/config` (remotes, `core.sshCommand`, `url.*.insteadOf`)
  cannot change it.

Signing is separate and unchanged by the transport. Sandboxes sign with the
forwarded agent, using the identity the same `--ssh-ocm-orgs` globs pick for
the repo's org ([ssh-signing.md](../how-to/ssh-signing.md#inside-the-sandbox)).
The daemon signs nothing when it pushes: it publishes the commits sandboxes
made.

## 1Password usage

1Password is read only at startup, once per identity: service.sh's
`op-read "$ORCH_SSH_KEY_REF"` and
`op-read "$ORCH_SSH_ATKO_KEY_REF"` (step 1). The keys then live
only in the private agent's memory until the daemon stops (service.sh's EXIT trap kills the agent when it exits: on `brew services stop`, Ctrl-C, or after `orch daemon` exits). Every later consumer reuses that agent and
never reaches 1Password:

| Site | When | Touches 1Password? |
|------|------|--------------------|
| `service.sh` `op-read \| ssh-add -` | once per identity per start | **yes — the only calls** |
| `service.sh` `sbx daemon stop/start -d`, `check-signing.sh --yes` | startup | no: binds sandboxd to the in-memory agent |
| `check-signing.sh` (manual / cron) restart of sandboxd | on demand | no: re-reads the agent *socket* from `SSH_AUTH_SOCK` or the running `orch daemon`'s env, never the key |
| `gitsign.Preflight` (`sbx exec ... ssh-add -L`) | every ACP / `:session` launch | no: queries the forwarded agent |
| sandbox `git commit` / `git rebase` | per commit | no: `gpg.ssh.program=ssh-keygen` + forwarded agent |
| daemon push / ls-remote / fetch through `hostgit` | per review-agent launch, push task or cleanup, per workspace base-branch fetch | no: non-atko repos use the `daemon-agent` transport (`-o IdentityAgent=<daemon socket>`, pinned to the default key, `BatchMode`), which overrides a 1Password `IdentityAgent` in `~/.ssh/config`. atko\* repos use `ocm handler ssh`, which does not prompt either. No fallback to plain `ssh` ([above](#which-credential-a-host-push--clone-uses)) |
| host-side `wsp` (workspace create / repo add, registry add) | per workspace create / repo add | no: each invocation carries its repos' transport (daemon-agent or `ocm`) in `GIT_SSH_COMMAND`, overriding `~/.ssh/config` and any `core.sshCommand`. orch also appends `gpg.ssh.program=ssh-keygen` at startup, so `op-ssh-sign` never runs |
| `gitsign.Resolve` / `Identity` (`git config --get`) | per launch | no: reads config only |

If the private agent itself is empty or dead, the only fix is restarting
service.sh (`brew services restart workingman`), which costs one new `op-read` per identity. `test/service-agent.sh` (with a stub
op-read via `ORCH_OP_READ`) asserts it is called exactly once per identity;
`test/service-run.sh` covers the supervised run.

### op-read: Go SDK + service account

`op-read` (`cmd/op-read`, logic in `internal/onepassword`) replaces the `op`
CLI. It uses the 1Password Go SDK (`github.com/1password/onepassword-sdk-go`,
pure Go, no CGO), authenticated as a 1Password **service account**, so there
is no `op signin`, unlocked CLI session or biometric prompt. It writes the
secret to stdout only, for service.sh (ssh-agent-helper.sh) to pipe into `ssh-add -`; errors name the
reference, never the token or the key.

- **Token.** `OP_SERVICE_ACCOUNT_TOKEN` if set (CI, sandboxes, tests);
  otherwise, on macOS,
  `security find-generic-password -a jim.clark -s workingman:service_account -w`
  (service, account and keychain overridable with `OP_SA_KEYCHAIN_SERVICE`,
  `OP_SA_KEYCHAIN_ACCOUNT`, `OP_SA_KEYCHAIN`). standalone-codemode's gateway
  reads the same item, and `standalone-codemode-setup` stores it. To seed it
  by hand, copy the token to the clipboard and run (`-U` replaces an existing item):

  ```sh
  printf 'add-generic-password -U -a jim.clark -s workingman:service_account -w %s\n' "$(pbpaste)" | security -i
  ```

  (Not `security add-generic-password ... -w` with no value: its prompt
  keeps only 128 characters, and a service account token is far longer.)
  To keep it in a separate keychain file instead of the login keychain, put
  its name after `%s` in the format and set `OP_SA_KEYCHAIN=<name>.keychain-db`.
- **Reference.** `ORCH_SSH_KEY_REF`, from daemon.yaml's `ssh_key_ref` (no
  default; e.g. `op://workingman/SSH github/private key?ssh-format=openssh`). A service account
  only sees vaults it has been granted and **never a Personal vault**, so the
  SSH key item has to be moved or copied into a shared vault (here
  `workingman`) that the service account can read.
  The atko identity's `ORCH_SSH_ATKO_KEY_REF` follows the same rules (example
  refs in [setup-scripts.md](../reference/setup-scripts.md#private-ssh-agent-ssh-agent-helpersh)).
- **Format.** The SDK's `Secrets().Resolve` honours `?ssh-format=openssh` on an
  SSH key's private key field. As a belt-and-braces fallback, if a reference
  asks for that format but the value comes back as a PKCS#1/PKCS#8/SEC 1 PEM
  key, op-read converts it to OpenSSH with `golang.org/x/crypto/ssh` before
  writing it, so ssh-agent always gets an openssh-format key.

## When signing or pushing fails

Signing and the host push use different credentials by different routes.
Sandboxes sign through sandboxd's forwarded `/run/ssh-agent.sock`, with the
identity for the repo's org. The daemon pushes and clones non-atko repos
directly through its own `SSH_AUTH_SOCK`, pinned to the default key, and
atko\* repos through `ocm`. Start from the audit log: every `push`,
`publish_check_failed`, `push_task_failed` and `archive_push_failed` event
carries the URL, `transport` (`daemon-agent` or `ocm`), `key` (the default
key's `SHA256:…` fingerprint, daemon-agent only), the local and remote tips
and git's error. The startup `host_git_ssh` event shows what each transport
resolved to.

Likely causes, most likely first:

1. **sandboxd restarted without the private agent.** If Docker Desktop/sbx restarts
   sandboxd (update, crash, sleep/wake) it comes back bound to the launchd system
   agent, so every sandbox, new or reused, sees an empty agent and signing
   degrades: the signing preflight (`withSigningPreflightResult`) drops
   signing and records `SigningBroken` in `session.json`, and commits are made
   unsigned. The daemon's own pushes are unaffected. `check-signing.sh`
   detects and repairs this, but nothing runs it automatically after
   startup (service.sh runs it once, and aborts if `sbx daemon start -d`
   fails).
2. **`no daemon ssh-agent`** in `blocked_reason` (`transport=daemon-agent`):
   orch started without a usable `SSH_AUTH_SOCK` (an `ssh_auth_sock_unusable`
   event at startup), or with no readable `default.pub` (set
   `ORCH_SSH_DEFAULT_PUB`, or start through `workingman-service`, which
   writes it). The startup `host_git_ssh` event's
   `daemon_agent` field says `unavailable: …` with the detail. Restart the
   daemon through `brew services restart workingman` (or `./service.sh`).
3. **The default key is not authorised for the repo**
   (`transport=daemon-agent`, `Permission denied (publickey)` in git's
   output). The daemon offers only the default key (`IdentitiesOnly`), never
   the atko key or a 1Password one. Compare `key` with the key GitHub
   authorises for the repo or org (SSO authorisation, deploy key, a different
   account). If the repo really belongs to an atko org, check its project.yaml
   `org` and `--ssh-ocm-orgs`.
4. **ocm failures** (`transport=ocm`):
   - `ocm not found: atko repos require it`: `/usr/local/bin/ocm` (or
     `--ssh-ocm-bin`) is missing or not executable, which is also logged at
     startup as `host_git_ssh_ocm_missing`. Install it and restart the daemon:
     the binary is resolved only at startup.
   - ocm runs but authentication fails or hangs: its Okta session may have
     expired and want a browser or TTY login, which the daemon cannot give
     it. The push fails with ocm's output, or at the 5-minute push timeout.
     Log in to ocm interactively on the host, then re-run the push (unblock
     the project or retry the cleanup).
   - errors about unexpected ssh options: the variant is wrong. Try
     `--ssh-ocm-variant simple` (git then passes only host and command), see
     check C.2 below.
5. **The host cannot reach github.com over ssh**, or the host key is not in
   the host user's `known_hosts`: `BatchMode=yes` makes ssh fail at once
   (`Host key verification failed`) instead of prompting. The daemon-agent
   transport still reads the host user's `~/.ssh/config` and `known_hosts`;
   only its `-o` options take precedence.

To tell which:

- `./check-signing.sh --check`: private agent OK, both identities present,
  sandbox agent empty? (cause 1). Its github.com probe runs in a sandbox with
  every forwarded key, so it does not test the daemon's pinned transport. Use
  the recipe below for that.
- `sbx exec <name> -- ssh-add -l`: keys listed in a sandbox?
- The audit log's `host_git_ssh` (startup) and the failing event's
  `transport` / `key` / `err` (causes 2–5).

### Manual verification (on the host)

Run these as the user the daemon runs as. First find the daemon's agent and
its default identity:

```sh
SOCK=$(ls -d "$TMPDIR"/orch-ssh.*/agent.sock | head -1)  # or SSH_AUTH_SOCK from service.sh's output
PUB=$(dirname "$SOCK")/default.pub                       # ORCH_SSH_DEFAULT_PUB
SSH_AUTH_SOCK=$SOCK ssh-add -l                           # default and (if loaded) atko keys
ssh-keygen -lf "$PUB"                                    # = `key` in the audit log
```

**A. Why plain ssh would reach 1Password.** With a `Host * IdentityAgent`
in `~/.ssh/config`, only a command-line `-o` beats it:

```sh
ssh -G github.com | grep -i identityagent                          # 1Password socket
SSH_AUTH_SOCK=$SOCK ssh -G github.com | grep -i identityagent      # still 1Password: Host * beats the env
ssh -o IdentityAgent=$SOCK -G github.com | grep -i identityagent   # $SOCK: -o wins
```

**B. The daemon-agent transport** (expect no prompt, and only the default
key offered):

```sh
ssh -o IdentityAgent=$SOCK -o IdentitiesOnly=yes -o IdentityFile=$PUB \
    -o BatchMode=yes -T git@github.com                   # "Hi <account>! …"
cd <a non-atko checkout>
env -u GIT_SSH_COMMAND GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1 GIT_SSH_VARIANT=ssh \
  GIT_SSH_COMMAND="ssh -v -o IdentityAgent=$SOCK -o IdentitiesOnly=yes -o IdentityFile=$PUB -o BatchMode=yes" \
  git push --dry-run git@github.com:<org>/<repo>.git HEAD:refs/heads/orch-push-probe 2>&1 \
  | grep -Ei 'offering|authenticated|denied|would'
```

GitHub checks write permission when receive-pack connects, so `--dry-run`
proves push access without creating the ref.

**C. The ocm transport** (atko\* repos):

1. `ls -l /usr/local/bin/ocm`: present and executable (else
   `ocm not found`).
2. Variant: `/usr/local/bin/ocm handler ssh -G github.com >/dev/null; echo $?`.
   0 means `ssh` (the default) works. Otherwise set `--ssh-ocm-variant simple`.
3. Non-interactively, shaped like the daemon's push:

   ```sh
   cd <an atko checkout>
   env -u GIT_SSH_COMMAND GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1 \
     GIT_SSH_VARIANT=ssh GIT_SSH_COMMAND="/usr/local/bin/ocm handler ssh" SSH_AUTH_SOCK=$SOCK \
     git push --dry-run git@github.com:<atko-org>/<repo>.git HEAD:refs/heads/orch-push-probe </dev/null
   ```

   This should succeed with no prompt. If it asks for a login, the daemon's
   ocm pushes and clones will fail the same way (cause 4).

**D. End to end.** Publish one personal and one atko project (a review-loop
publish, a `pr-push` task or a `:cleanup`). Check that their `push` events
show `transport=daemon-agent key=SHA256:…` and `transport=ocm`, and that no
1Password prompt appeared.
