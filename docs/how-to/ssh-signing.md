# Set up commit signing and push (private ssh-agent)

`workingman-start-okta` and `workingman-start-personal` (start-okta.sh /
start-personal.sh) start a **private `ssh-agent`** for the daemon, load the
signing key into it straight from 1Password, so the key is never written to
disk, export the agent's `SSH_AUTH_SOCK` and run `workingman-start`
(start.sh). sbx forwards the agent into every sandbox.

The same agent is used for commit signing and for `git push` over ssh remotes
(wsp repos use `git@host:org/repo.git`), so the commit agent's push depends on
it too. sandboxd must be (re)started with that `SSH_AUTH_SOCK` in its
environment. If sandboxd is restarted without it, it creates sandboxes whose
agent is empty, and pushes fail.

1Password's own agent is not used, because it needs a human to approve each
signing operation and unattended runs would hang. How the socket gets into
sandboxes, and the diagnosis of past push failures, are in
[explanation/ssh-agent.md](../explanation/ssh-agent.md). The variables are
listed in [reference/setup-scripts.md § start.sh](../reference/setup-scripts.md#startsh).

## 1. Put the key where the service account can read it

The key is read by `op-read`, which the Homebrew formula installs with orch. op-read resolves the `op://` reference `ORCH_SSH_KEY_REF` with
the **1Password Go SDK**, authenticated as a **1Password service account**.
There is no `op` CLI, no `op signin` and no biometric prompt. It pipes the
openssh-format key straight into `ssh-add -`.

The default reference is the item **"SSH github"** in vault
**"workingman-okta"** for `workingman-start-okta`
(`op://workingman-okta/SSH github/private key?ssh-format=openssh`) and in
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
  event, and commit signing and ssh push will fail. orch never falls back to
  1Password's agent.
- **1Password is read once per daemon lifetime.** the start script's `op-read` is the
  only 1Password call in workingman. After that the key exists only in the
  private agent's memory. Per-session preflights, commits, pushes and
  `workingman-check-signing`'s sandboxd restart all reuse that agent and never reach
  1Password. To fix an empty *private* agent, restart `workingman-start-personal` (or `-okta`), which does one
  new `op-read`.
- orch makes its own host-side git and ssh (wsp clones and fetches,
  `git fetch`) use the private agent. It sets
  `GIT_SSH_COMMAND="ssh -o IdentityAgent=SSH_AUTH_SOCK"`, which overrides a
  1Password `IdentityAgent` in `~/.ssh/config`. It also appends
  `gpg.ssh.program=ssh-keygen` through `GIT_CONFIG_*`, so 1Password's
  `op-ssh-sign` never runs. Both are logged as `host_git_env` audit events.
  Without this, every host-side ssh fetch could trigger a 1Password
  fingerprint prompt.
