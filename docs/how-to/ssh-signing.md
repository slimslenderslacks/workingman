# Set up commit signing and push (private ssh-agent)

`workingman-start-okta` and `workingman-start-personal` (start-okta.sh /
start-personal.sh) start a **private `ssh-agent`** for the daemon, load the
signing key into it straight from 1Password, so the key is never written to
disk, export the agent's `SSH_AUTH_SOCK` and run `workingman-start`
(start.sh). sbx forwards the agent into every sandbox, where it signs
commits.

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
listed in [reference/setup-scripts.md § start.sh](../reference/setup-scripts.md#startsh).

## 1. Put the key where the service account can read it

The key is read by `op-read`, which the Homebrew formula installs with orch. op-read resolves the `op://` reference `ORCH_SSH_KEY_REF` with
the **1Password Go SDK**, authenticated as a **1Password service account**.
There is no `op` CLI, no `op signin` and no biometric prompt. It pipes the
openssh-format key straight into `ssh-add -`.

The default reference is the item **"SSH github"** in vault
**"workingman"** for `workingman-start-okta`
(`op://workingman/SSH github/private key?ssh-format=openssh`) and in
vault **"workingman-personal"** for `workingman-start-personal` (see
[reference/setup-scripts.md](../reference/setup-scripts.md#start-oktash-and-start-personalsh)).

A service account can never see a *Personal* (Private) vault. Move or copy
the SSH key item into a shared vault and grant the service account read access
to it. If you use a vault or item name other than the default, set
`ORCH_SSH_KEY_REF`.

## 2. Store the service account token

op-read takes the token from `OP_SERVICE_ACCOUNT_TOKEN` when it is set.
Otherwise it reads it from the macOS keychain item with service
`workingman:service_account` and account `jim.clark`, the same item
standalone-codemode's gateway uses.

If you set up standalone-codemode with
`standalone-codemode-setup --vault workingman`, this item already holds a
token that can read the key, and there is nothing to do. Otherwise seed it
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
If the start script finds no token, it fails at startup with a message saying how to
provide one.

## 3. Check it

```sh
workingman-start-personal --check-agent   # start the private agent, load the key, print status, tear down
workingman-check-signing                  # diagnose sandboxd forwarding an empty agent
workingman-check-signing --yes            # ...and restart sandboxd with the private agent's socket
```

## How it behaves

- The agent lives as long as `workingman-start`. When it exits, the agent is
  killed and its socket directory is removed.
- If orch is started without the agent (`SSH_AUTH_SOCK` unset, or under the
  macOS launchd agent), the daemon logs an `ssh_auth_sock_unusable` audit
  event, and commit signing and the daemon's ssh push will fail. orch never falls back to
  1Password's agent.
- **1Password is read once per daemon lifetime.** the start script's `op-read` is the
  only 1Password call in workingman. After that the key exists only in the
  private agent's memory. Per-session preflights, commits, pushes and
  `workingman-check-signing`'s sandboxd restart all reuse that agent and never reach
  1Password. To fix an empty *private* agent, restart `workingman-start-personal` (or `-okta`), which does one
  new `op-read`.
- orch makes its own host-side git and ssh (wsp clones) use the
  private agent. It sets
  `GIT_SSH_COMMAND="ssh -o IdentityAgent=SSH_AUTH_SOCK"`, which overrides a
  1Password `IdentityAgent` in `~/.ssh/config`. It also appends
  `gpg.ssh.program=ssh-keygen` through `GIT_CONFIG_*`, so 1Password's
  `op-ssh-sign` never runs. Both are logged as `host_git_env` audit events.
  Without this, every wsp clone could trigger a 1Password
  fingerprint prompt. The daemon's hardened git (`internal/hostgit`, which
  runs its pushes, fetches and ls-remotes) drops every inherited `GIT_*`
  variable and pins `GIT_SSH_COMMAND=ssh`, so it relies on `SSH_AUTH_SOCK`
  alone: an `IdentityAgent` for github.com in `~/.ssh/config` would win there.

## Inside the sandbox

acp-wrapper never writes a gitconfig into the sandbox. It reads your host git
config when a session launches and passes what it needs as `-e` flags on
`sbx exec`, so every git command the agent runs inherits it.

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

**Signing.** Signing is turned on only when your host has all three of
`user.signingkey`, `gpg.format=ssh` and `commit.gpgsign=true`. These are read
from the system, `~/.gitconfig` and `~/.config/git/config` scopes, never from
a repo's local config. GPG (openpgp) signing is not carried into the sandbox.
When it is on, acp-wrapper passes

```
GIT_CONFIG_COUNT=4
user.signingkey=<your key>  gpg.format=ssh  gpg.ssh.program=ssh-keygen  commit.gpgsign=true
```

as `GIT_CONFIG_KEY_n`/`GIT_CONFIG_VALUE_n` pairs. Git treats these like
`git -c` settings: they show up in `git config` inside the sandbox and beat
any config file, but nothing is written to disk. `gpg.ssh.program` is forced
to `ssh-keygen` because the host's signer (1Password's `op-ssh-sign`) does
not exist in the Linux sandbox. `ssh-keygen` signs through the agent sbx
forwards at `/run/ssh-agent.sock`, which is the private agent above.

Anything that clears the environment (`env -i`, some `sudo` setups, or a
separate `sbx exec` without these flags) loses both the identity and the
signing settings.

**Preflights.** After the sandbox is up, acp-wrapper checks that the agent
is usable:

- Signing: `ssh-add -l` inside the sandbox must list a key. If it doesn't,
  signing is turned off for that session and commits land unsigned instead
  of every `git commit` failing. The session's `session.json` records
  `SigningBroken`.

There is no push preflight: no agent pushes. A rejected host push blocks the
push task (or, on archive, raises a cleanup problem) with git's output.
`workingman-check-signing` still probes `ssh -T git@github.com` from a probe
sandbox, which tells you whether github accepts the key the daemon pushes with.

Each session writes one line to `acp-wrapper.log` next to orch's audit log
(for example `~/orch/acp-wrapper.log`) saying whether signing is on:

```sh
grep 'commit signing' ~/orch/acp-wrapper.log | tail
# acp-wrapper: session <id>: commit signing ENABLED (ssh)
# acp-wrapper: session <id>: commit signing DISABLED — commits will be UNSIGNED (user.signingkey=unset gpg.format="" commit.gpgsign="", ...)
```
