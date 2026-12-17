// Package hostgit runs every git command the daemon executes on the host,
// hardened so that it never runs code an agent controls.
//
// Role: shared (daemon, worktree, workspace)
//
// Task sandboxes mount each repo's git common dir read-write, so an agent can
// edit .git/config, .git/hooks, .git/info/attributes and the object
// directory's alternates. Git itself reads all of that, and much of git's
// config names programs to run. Every command built by [Command] (and so
// [Output], [Combined] and the push primitives) therefore:
//
//   - scrubs the inherited environment of every GIT_* variable and
//     SSH_ASKPASS*, then sets GIT_CONFIG_NOSYSTEM=1 and
//     GIT_CONFIG_GLOBAL=/dev/null, so only the repo's own config (and our
//     overrides) is read — the system and user config are not
//     agent-writable, but ignoring them keeps the daemon's git independent of
//     the host's setup (git < 2.32 ignores GIT_CONFIG_GLOBAL and reads the
//     user's ~/.gitconfig, which is trusted);
//   - pins in the environment what git consults before config: the ssh
//     transport (below) as GIT_SSH_COMMAND (beats core.sshCommand) and
//     GIT_SSH_VARIANT, GIT_ASKPASS="" (beats core.askPass), GIT_TERMINAL_PROMPT=0,
//     GIT_PAGER=cat, GIT_EDITOR=: and GIT_SEQUENCE_EDITOR=:,
//     GIT_PROXY_COMMAND="" (a set variable makes git skip core.gitProxy,
//     whose first value would otherwise win), and
//     GIT_ALLOW_PROTOCOL=ssh:https:file, which overrides every
//     protocol.*.allow and so rules out ext:: URLs and remote helpers named by
//     a URL or remote.<name>.vcs;
//   - adds config overrides through GIT_CONFIG_COUNT/KEY/VALUE, which take
//     precedence over every config file and are inherited by the git
//     processes git spawns: core.hooksPath=/dev/null (no hooks),
//     core.fsmonitor=false, core.sshCommand and ssh.variant (the same
//     transport), core.pager=cat, core.editor and sequence.editor=:, empty core.askPass,
//     an empty credential.helper (which clears every helper configured
//     before it, URL-scoped ones included), core.alternateRefsCommand=true
//     (no command run against an alternate), core.attributesFile=/dev/null,
//     protocol.ext.allow=never, gpg.program / gpg.ssh.program /
//     gpg.x509.program pinned to gpg / ssh-keygen / gpgsm, and no submodule
//     recursion on fetch and push, and no auto gc or maintenance
//     (gc.auto=0, maintenance.auto=false);
//   - neutralises the config that names a program under a name of the repo's
//     choosing, found by listing the repo's effective config (`git config
//     --list`, includes resolved) before the command runs: every
//     filter.<driver> gets empty clean/smudge/process and required=false (a
//     pass-through), every merge.<driver>.driver becomes `false` (a conflict,
//     never a program) and every hook.<name>.command becomes `true`;
//   - adds per-subcommand flags where config cannot be overridden: --no-verify
//     and --receive-pack=git-receive-pack for push, --upload-pack=git-upload-pack
//     for fetch, pull, clone and ls-remote (remote.<name>.uploadpack and
//     receivepack keep their first value, so -c cannot replace them), and
//     --no-ext-diff --no-textconv for diff, log and show (diff.external and
//     diff.<driver>.command/textconv); and runs git with --no-pager.
//
// Not covered: submodules' own config (git status inspects submodules by
// running git inside them; our overrides propagate, but their named drivers
// are not scanned), aliases (git never lets an alias shadow a builtin, and
// only builtins are run here), and LFS: with the user's config ignored and
// filters neutralised, a worktree created here checks out LFS pointers.
//
// Pushes go further ([Push], [RemoteRef], [CheckAhead]): they never run in the
// repo. They run in a throwaway bare "clean room" repo whose
// objects/info/alternates borrows the repo's object directory, against a
// remote URL the caller pins ([RepoURL] from project.yaml's org/name) — so
// origin, remote.<url>.pushurl, url.<base>.insteadOf / pushInsteadOf and any
// other repo config is never read for the network operation. A push is a
// plain fast-forward of one ref, refs/heads/<branch>, never forced, and is
// verified afterwards by reading the remote ref back. [Fetch] brings one
// branch from the pinned URL into a repo the same way: from a clean room whose
// object directory is the repo's own, with only the final update-ref run in
// the repo. [CommandURL] (and [OutputURL], [CombinedURL]) run an arbitrary
// command against a pinned URL in a repo instead, and so refuse a repo whose
// config redirects URLs (url.<base>.insteadOf / pushInsteadOf,
// remote.<url>.*), which no override can undo.
//
// Which ssh program git runs is the daemon's choice, never the repo's: a
// process-wide [Policy], installed once at startup with [SetPolicy], maps the
// pinned URL to an [SSH] transport (program, arguments and variant — e.g. the
// daemon's ssh-agent pinned to one key, or `ocm handler ssh` for the orgs that
// need it; [OrgGlobs] matches github.com orgs case-insensitively for such a
// rule). The URL-aware entry points (Push, RemoteRef, Verify, CheckAhead,
// Fetch, CommandURL) select by their URL; [Command] and the others with no URL
// use the policy's choice for "". The argv is shell-quoted into
// GIT_SSH_COMMAND, as git runs it through sh -c. A transport the policy marks
// unavailable (SSH.Err) fails a URL-aware command up front and, with no URL,
// renders as an ssh program that fails with that error, so there is never a
// fallback to another credential. [SSH.Env] renders a transport for git run
// by other programs. With no policy installed every URL gets [Plain] `ssh`.
package hostgit
