# Set up commit signing and push (private ssh-agent)

`workingman-service` (service.sh, what `brew services start workingman`
runs) starts a **private `ssh-agent`** for the daemon, loads the signing keys
into it straight from 1Password, so a key is never written to disk, exports
the agent's `SSH_AUTH_SOCK` and runs `orch daemon` with it. sbx forwards the
agent into every sandbox, where it signs commits. Which keys it loads is set
once per laptop in `~/.workingman/daemon.yaml` (`orch setup --ssh-key-ref …
--ssh-atko-key-ref …`, see [setup.md § daemon.yaml](setup.md#daemonyaml)).

The same agent authenticates the daemon's `git push`. Sandboxes never push
(they have no network route to github.com): the daemon pushes project branches
from the host, for push tasks and on archive, over ssh to
`git@github.com:<org>/<name>.git`, using its own `SSH_AUTH_SOCK`. sandboxd must
be (re)started with that `SSH_AUTH_SOCK` in its environment. If sandboxd is
restarted without it, it creates sandboxes whose agent is empty, and commits
land unsigned.

1Password's own agent is not used, because it needs a human to approve each
signing operation and unattended runs would hang. How the socket gets into
sandboxes, and how the daemon's host-side push uses it, are in
[explanation/ssh-agent.md](../explanation/ssh-agent.md). The variables are
listed in [reference/setup-scripts.md § service.sh](../reference/setup-scripts.md#servicesh).

## 1. Put the key where the service account can read it

The key is read by `op-read`, which the Homebrew formula installs with orch. op-read resolves the `op://` reference in daemon.yaml's `ssh_key_ref` (`ORCH_SSH_KEY_REF`) with
the **1Password Go SDK**, authenticated as a **1Password service account**.
There is no `op` CLI, no `op signin` and no biometric prompt. It pipes the
openssh-format key straight into `ssh-add -`.

Record the references with `orch setup`. The usual items are **"SSH
github"** (the default key) and **"SSH github okta"** (the atko\* orgs' key)
in vault **"workingman"** on an Okta laptop, or **"workingman-personal"** on a
personal one:

```sh
orch setup --ssh-key-ref 'op://workingman/SSH github/private key?ssh-format=openssh' \
           --ssh-atko-key-ref 'op://workingman/SSH github okta/private key?ssh-format=openssh'
# personal laptop without an atko key:
orch setup --ssh-key-ref 'op://workingman-personal/SSH github/private key?ssh-format=openssh' \
           --ssh-atko-key-ref none
```

(see [reference/setup-scripts.md](../reference/setup-scripts.md#private-ssh-agent-ssh-agent-helpersh)).
There is no built-in default any more: with no `ssh_key_ref` the service
refuses to start and says to run `orch setup --ssh-key-ref`.

A service account can never see a *Personal* (Private) vault. Move or copy
the SSH key item into a shared vault and grant the service account read access
to it.

## 2. Store the service account token

op-read takes the token from `OP_SERVICE_ACCOUNT_TOKEN` when it is set.
Otherwise it reads it from the macOS keychain item with service
`workingman:service_account` and account `jim.clark`, the same item
codemode's gateway uses.

If you set up codemode with
`codemode-setup --vault workingman` (and started its gateway with
`brew services start codemode`; setup no longer starts it), this item
already holds a token that can read the key, and there is nothing to do. Otherwise seed it
once: copy the token to the clipboard and run

```sh
printf 'add-generic-password -U -a jim.clark -s workingman:service_account -w %s\n' "$(pbpaste)" | security -i
```

`printf` is a shell builtin, so the token reaches `security` on stdin, never
in argv or shell history. Don't use `security add-generic-password ... -w`
with no value: its prompt keeps only 128 characters, and a service account
token is far longer. To store it in another keychain file, put its name after
`%s` in the format and set `OP_SA_KEYCHAIN` to it.

To look the token up somewhere else, set `OP_SA_KEYCHAIN_SERVICE` and
`OP_SA_KEYCHAIN_ACCOUNT`, or set `OP_SA_KEYCHAIN` to a keychain name or path
(for example `jim.clark.keychain-db`) instead of the default search list.
If op-read finds no token, the service fails at startup with a message saying how to
provide one (in `$(brew --prefix)/var/log/workingman/workingman.log`). Under
launchd there is never an `OP_SERVICE_ACCOUNT_TOKEN`, so the keychain item
is what the brew service uses.

## 3. Check it

```sh
workingman-service --check-agent          # read daemon.yaml, start the private agent, load the keys, print status, tear down
workingman-check-signing                  # diagnose sandboxd forwarding an empty agent
workingman-check-signing --yes            # ...and restart sandboxd with the private agent's socket
```

## How it behaves

- The agent lives as long as `workingman-service`. When it exits (`brew
  services stop`, or the daemon exiting), the agent is killed and its socket
  directory is removed; launchd's restart starts a fresh one.
- If orch is started without the agent (`SSH_AUTH_SOCK` unset, or the macOS
  launchd agent, as with the retired `orch service install`), the daemon logs an `ssh_auth_sock_unusable` audit
  event, and commit signing and the daemon's ssh push will fail. orch never falls back to
  1Password's agent.
- **1Password is read once per service start.** service.sh's `op-read` is the
  only 1Password call in workingman. After that the key exists only in the
  private agent's memory. Per-session preflights, commits, pushes and
  `workingman-check-signing`'s sandboxd restart all reuse that agent and never reach
  1Password. To fix an empty *private* agent, `brew services restart workingman`, which does one
  new `op-read`.
- orch appends `gpg.ssh.program=ssh-keygen` through `GIT_CONFIG_*`, so
  1Password's `op-ssh-sign` never runs on the host. This is logged as a
  `host_git_env` audit event.
- The daemon's host-side clones, fetches and pushes (wsp and
  `internal/hostgit`) pin an ssh transport per repo org. Non-atko repos use
  `ssh -o IdentityAgent=<private agent> -o IdentitiesOnly=yes
  -o IdentityFile=<default.pub> -o BatchMode=yes`, which overrides a 1Password
  `IdentityAgent` in `~/.ssh/config`. atko\* repos use
  `/usr/local/bin/ocm handler ssh`. There is no fallback between them, and
  none to 1Password. See
  [explanation/ssh-agent.md](../explanation/ssh-agent.md#which-credential-a-host-push--clone-uses).

## Inside the sandbox

acp-wrapper never writes a repo's `.git/config`. It reads your host git
config when a session launches and passes what it needs as `-e` flags on
`sbx exec`, so every git command the agent runs inherits it. The one file it
writes is a mixed-org project's per-repo signing includes, which go in the
sandbox's home directory (see below).

**Identity.** `user.name` and `user.email` become `GIT_AUTHOR_NAME`,
`GIT_AUTHOR_EMAIL`, `GIT_COMMITTER_NAME` and `GIT_COMMITTER_EMAIL`. Git
prefers these variables over any config, so commits (and rebases,
cherry-picks and amends) carry your name even though the image's own
gitconfig still says `agent@orch.local`. `git config user.email` inside the
sandbox prints that baked value, because only the commit path reads the
variables. If either the name or the email is unset on the host, none of the
four is passed and the image's identity applies. The identity is read with a
plain `git config --get` in acp-wrapper's working directory, so a local
`user.email` in that repo would be picked up too.

**Signing.** Signing is turned on only when your host has `gpg.format=ssh`
and `commit.gpgsign=true`, read from the system, `~/.gitconfig` and
`~/.config/git/config` scopes, never from a repo's local config. GPG
(openpgp) signing is not carried into the sandbox.

**Which key.** The private agent holds two identities, and each repo signs
with the one for its GitHub org, taken from `project.yaml`:

- A repo whose org matches `--ssh-ocm-orgs` (default `atko*`,
  case-insensitive) signs with the **atko** identity. This is the same rule
  that sends that repo's pushes through ocm.
- Every other repo signs with the **default** identity, and so does a
  session that has no project repos (the workingman agent, a concierge
  sandbox).

The keys come from the agent's public-key files: `ORCH_SSH_DEFAULT_PUB` and
`ORCH_SSH_ATKO_PUB`, or `default.pub` and `atko.pub` next to `SSH_AUTH_SOCK`
(see [reference/setup-scripts.md § Agent identities and public-key
files](../reference/setup-scripts.md#agent-identities-and-public-key-files)).
If the agent has no atko identity, atko repos commit unsigned. The default
key is never used for them.

If those files don't exist (orch started without workingman-service), the key
comes from your host git config as it applies to the repo's pinned push URL,
`git@github.com:<org>/<name>.git`. The daemon resolves it in a throwaway repo
whose only setting is `remote.origin.url`, so a rule like

```
[includeIf "hasconfig:remote.*.url:git@github.com:atko*/**"]
    path = ~/.config/git/gitconfig-okta   # sets signingkey = ~/.ssh/github-okta.pub
```

matches the way it would in a checkout of that repo. A key file path is read
on the host and passed as the key itself (`key::ssh-ed25519 AAAA…`), so the
sandbox never needs the file.

The key is never read from the repo's own `.git/config` or from anything else
the agent can write. An agent that edits `.git/config` (another
`user.signingkey`, an atko `remote.origin.url`) does not change which key
the daemon picks, and the picked key still wins inside the sandbox (see
below). The sandbox's agent does hold both identities, so an agent running
`git -c user.signingkey=…` itself can sign with either one. The guarantee is
about which key is configured, not about what the agent could do on purpose.

When every repo in the session signs with the same key, acp-wrapper passes

```
GIT_CONFIG_COUNT=4
user.signingkey=key::<the key>  gpg.format=ssh  gpg.ssh.program=ssh-keygen  commit.gpgsign=true
```

as `GIT_CONFIG_KEY_n`/`GIT_CONFIG_VALUE_n` pairs. Git treats these like
`git -c` settings: they show up in `git config` inside the sandbox and beat
any config file, but nothing is written to disk. `gpg.ssh.program` is forced
to `ssh-keygen` because the host's signer (1Password's `op-ssh-sign`) does
not exist in the Linux sandbox. `ssh-keygen` signs through the agent sbx
forwards at `/run/ssh-agent.sock`, which is the private agent above.

**Mixed-org projects.** `GIT_CONFIG_*` applies to every repo, so a project
with repos in both kinds of org can't use one `user.signingkey`. In that case
the env sets `gpg.format=ssh`, `gpg.ssh.program=ssh-keygen` and
`commit.gpgsign=false`. For each repo that signs, it adds two entries:

```
includeIf.gitdir:<workspace>/<repo>/.git.path  = ~/.config/workingman/signing/<hash>.gitconfig
includeIf.gitdir:<workspace>/<repo>/.git/.path = ~/.config/workingman/signing/<hash>.gitconfig
```

The first entry matches the shared clone. The second matches every task
worktree cut from it, whose git dirs live under `.git/worktrees/`. Before the
agent starts, acp-wrapper (or the runner, for a `:session` tab) writes each
include file inside the sandbox with one `sbx exec`:

```
[user]
    signingkey = key::<that repo's key>
[commit]
    gpgsign = true
```

The files live in the sandbox's home only. Nothing on the host reads them,
and they are rewritten on every launch. Includes named on the command line
are read at command-line scope, so a repo's `.git/config` cannot override
them either. A git repo outside the project, or one whose include is
missing, commits unsigned, never with another repo's key.

Anything that clears the environment (`env -i`, some `sudo` setups, or a
separate `sbx exec` without these flags) loses both the identity and the
signing settings.

**Preflights.** After the sandbox is up, acp-wrapper checks that the agent
is usable:

- Signing: `ssh-add -L` inside the sandbox must list each key the session
  signs with. Each missing key is dropped, and the repos that needed it
  commit unsigned, so `git commit` doesn't fail in them. For example, an
  agent without the atko identity leaves a mixed project's atko repos
  unsigned and still signs the others. The session's `session.json` records
  `SigningBroken`. A `:session` tab prints which keys are missing and logs
  `interactive_signing_disabled`.

There is no push preflight: no agent pushes. A rejected host push blocks the
push task (or, on archive, raises a cleanup problem) with git's output.
`workingman-check-signing` still probes `ssh -T git@github.com` from a probe
sandbox, which tells you whether github accepts the key the daemon pushes with.

Each session writes one line to `acp-wrapper.log` next to orch's audit log
(for example `~/orch/acp-wrapper.log`). It says whether signing is on, where
the keys came from, and which key (by fingerprint) each repo signs with:

```sh
grep 'commit signing' ~/orch/acp-wrapper.log | tail
# acp-wrapper: session <id>: commit signing ENABLED (ssh, keys from agent identities): atko-sec/svc=SHA256:… slimslenderslacks/workingman=SHA256:…
# acp-wrapper: session <id>: commit signing DISABLED — commits will be UNSIGNED (gpg.format="" commit.gpgsign="", read from global git config)
# acp-wrapper: session <id>: commit signing DISABLED — commits will be UNSIGNED (no signing key from agent identities for: atko-sec/svc=unsigned)
```
