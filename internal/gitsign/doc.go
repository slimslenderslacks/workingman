// Package gitsign makes a sandboxed agent commit as the host user, SSH-sign
// those commits, and check that the SSH agent forwarded into the sandbox can
// sign.
//
// Role: shared (daemon/runner and acp-wrapper)
//
// Two callers need the same setup: the ACP commit path (internal/acpwrapper)
// and the interactive `:session` path (internal/runner, driven by the daemon).
// Both need the host git identity ([Identity]), the key each repo signs with
// ([Keys]), and a check run once the sandbox exists ([Preflight]: the
// forwarded agent holds each chosen key).
//
// The key is chosen per repo, by its project.yaml org, with the same
// case-insensitive org globs as the daemon's push transport (--ssh-ocm-orgs,
// [hostgit.OrgGlobs]): atko* repos sign with the agent's atko identity, the
// rest with its default one. The keys come from the identity contract the
// start scripts write ([ContractKeys]: default.pub / atko.pub), or without it
// from the host's git config resolved for the repo's pinned URL in a
// throwaway repo ([HostSigningKey]), so includeIf rules on the remote URL
// match. Nothing is read from a repo's own config, which the agent can edit.
// Whether to sign at all is the host's gpg.format=ssh / commit.gpgsign=true
// ([Resolve], user-level config only).
//
// The setup is passed as `sbx exec -e` flags rather than written into a
// .git/config: [IdentityEnvArgs] sets GIT_AUTHOR_* and GIT_COMMITTER_*, and
// [SigningEnvArgs] sets GIT_CONFIG_COUNT/KEY_n/VALUE_n with gpg.ssh.program
// forced to ssh-keygen. GIT_CONFIG_* applies to every repo, so a session
// whose repos need different keys ([Signing.Mixed]) turns commit.gpgsign off
// in the env and adds an includeIf.gitdir:<repo git dir> per repo, pointing at
// a file [Install] writes inside the sandbox that sets that repo's key.
// SSH_AUTH_SOCK is deliberately left alone, so signing uses the agent sbx
// exposes at /run/ssh-agent.sock. Sandboxes never push:
// the daemon pushes from the host (internal/daemon, internal/hostgit).
//
// # Key types
//
//   - [Config] — the host's user-level signing settings. [Config.Enabled] is
//     true only for complete SSH signing, and [Config.Key] is the key or "".
//   - [Keys] — picks each [Repo]'s key; [Keys.For] gives a session's [Signing].
//   - [Signing] — how a sandbox signs: one key, or a key per repo git dir.
//   - [RunFunc] — the exec seam the preflight calls; [ExecRun] is the
//     production implementation and tests pass a fake.
//
// # Collaborators
//
// Imports internal/hostgit for the org matcher. Used by internal/acpwrapper
// and cmd/acp-wrapper (identity, signing and Preflight for ACP sessions),
// internal/runner (identity, signing and Preflight for interactive sessions;
// SigningRepos) and internal/daemon (resolves identity and each interactive
// session's keys). See
// docs/explanation/ssh-agent.md for how the agent socket reaches the sandbox.
package gitsign
