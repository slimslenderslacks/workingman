package workspace

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/slimslenderslacks/work/internal/hostgit"
)

// WspManager is the production Manager: it shells out to the `wsp` CLI to
// provision multi-repo workspaces under (by default) ~/dev/workspaces/<branch>/.
// Each method invokes wsp with --json so the orchestrator can read structured
// output rather than scrape free-form text.
//
// Two wsp quirks the wrapper smooths over:
//
//   - `wsp new` exits 0 even when the workspace already exists; the JSON
//     payload carries an `error` field. Create treats "already exists" as
//     a soft signal and resolves the path via Path() instead.
//   - `wsp rm` exits 1 if the workspace is missing. Remove swallows that
//     case so it is idempotent.
//
// wsp runs git itself, so every wsp invocation gets an environment carrying
// the hostgit ssh transport for the repos it touches (see [WspManager.env]):
// ocm for atko* repos, the daemon agent's default key for the rest. One wsp
// command can only carry one transport, so a workspace whose repos need
// different ones is built in steps: `wsp new` with the first group, then one
// `wsp repo add` per remaining group, each with its own env.
type WspManager struct {
	// Binary is the wsp executable. Defaults to "wsp" on PATH.
	Binary string
	// GH is the GitHub CLI executable used to create `new_repos` before they
	// are cloned. Defaults to "gh" on PATH.
	GH string
	// Transport picks the ssh transport for a repo's pinned URL ("" when
	// only a shortname is known). Defaults to [hostgit.Transport], the
	// policy cmd/orch installs at startup.
	Transport func(url string) hostgit.SSH
}

// NewWsp returns a WspManager that uses wsp and gh from PATH.
func NewWsp() *WspManager { return &WspManager{} }

// GitBacked is always true: every repo in a wsp workspace is a git clone.
func (m *WspManager) GitBacked() bool { return true }

func (m *WspManager) binary() string {
	if m.Binary != "" {
		return m.Binary
	}
	return "wsp"
}

func (m *WspManager) gh() string {
	if m.GH != "" {
		return m.GH
	}
	return "gh"
}

func (m *WspManager) transport(url string) hostgit.SSH {
	if m.Transport != nil {
		return m.Transport(url)
	}
	return hostgit.Transport(url)
}

// command is `wsp args...` run with the environment for ssh.
func (m *WspManager) command(ctx context.Context, ssh hostgit.SSH, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, m.binary(), args...)
	cmd.Env = wspEnv(ssh)
	return cmd
}

// localCommand is `wsp args...` for a command that clones and fetches
// nothing (ls, registry ls, rm --force): it carries the no-URL transport, so
// git it might run still never falls back to whatever ~/.ssh/config picks.
func (m *WspManager) localCommand(ctx context.Context, args ...string) *exec.Cmd {
	return m.command(ctx, m.transport(""), args...)
}

// wspEnv is the inherited environment with the ssh program git would run
// replaced by ssh's: GIT_SSH_COMMAND and GIT_SSH_VARIANT pinned (they beat
// core.sshCommand in any git config, e.g. gitconfig-okta's `ocm handler
// ssh` or a global `ssh -i …`), and GIT_SSH dropped. An unavailable
// transport renders as an ssh program that fails with its error.
func wspEnv(ssh hostgit.SSH) []string {
	var env []string
	for _, kv := range os.Environ() {
		switch name, _, _ := strings.Cut(kv, "="); name {
		case "GIT_SSH_COMMAND", "GIT_SSH_VARIANT", "GIT_SSH":
			continue
		}
		env = append(env, kv)
	}
	return append(env, ssh.Env()...)
}

// repoURL is the pinned URL a repo is cloned from, "" when only a
// shortname is known (wsp resolves it from its registry).
func repoURL(r Repo) string {
	if r.Identity == "" {
		return ""
	}
	return hostgit.IdentityURL(r.Identity)
}

// transportGroup is repos that share one ssh transport, in their original
// order.
type transportGroup struct {
	ssh   hostgit.SSH
	repos []Repo
}

// groupByTransport splits repos by the transport of their pinned URL,
// groups ordered by first appearance. It fails if any repo's transport is
// unavailable (e.g. ocm missing for an atko repo): there is no fallback to
// another credential, and wsp would only warn about a failed prefetch and
// clone from a stale mirror.
func (m *WspManager) groupByTransport(repos []Repo) ([]transportGroup, error) {
	var groups []transportGroup
	index := map[string]int{}
	for _, r := range repos {
		ssh := m.transport(repoURL(r))
		if ssh.Err != nil {
			return nil, fmt.Errorf("wsp: %s: ssh transport %q: %w", r.Ref(), ssh.Name, ssh.Err)
		}
		key := ssh.Name + "\x00" + strings.Join(ssh.Env(), "\x00")
		i, ok := index[key]
		if !ok {
			i = len(groups)
			index[key] = i
			groups = append(groups, transportGroup{ssh: ssh})
		}
		groups[i].repos = append(groups[i].repos, r)
	}
	return groups, nil
}

func (m *WspManager) Create(ctx context.Context, branch string, repos []Repo) (string, error) {
	if branch == "" {
		return "", fmt.Errorf("workspace: branch is required")
	}
	// A repo flagged Create (a project's `new_repos`) doesn't exist on the
	// remote yet, so wsp couldn't clone it. Create it empty first. This is the
	// first thing that runs at workspace provisioning — i.e. the planning
	// dispatch — and is idempotent, so later task/commit provisions no-op.
	if err := m.ensureCreated(ctx, repos); err != nil {
		return "", err
	}
	// Bootstrap: a task or commit agent's workspace cannot be created
	// until its repos are present in wsp's global registry. Auto-register
	// any that aren't already there before calling `wsp new`.
	groups, err := m.groupByTransport(repos)
	if err != nil {
		return "", err
	}
	if err := m.ensureRegistered(ctx, repos); err != nil {
		return "", err
	}
	// `wsp new` clones the first transport group (or nothing, --empty); the
	// others are added below, each with its own transport.
	ssh := m.transport("")
	args := []string{"new", "--json"}
	if len(groups) == 0 {
		args = append(args, "--empty")
	}
	args = append(args, branch)
	if len(groups) > 0 {
		ssh = groups[0].ssh
		for _, r := range groups[0].repos {
			args = append(args, r.Ref())
		}
	}

	// `wsp new` exits non-zero on errors like "already exists" but still
	// emits the structured error to stdout. Parse the JSON first; only treat
	// a non-zero exit as fatal if we have no usable JSON to act on.
	out, runErr := m.command(ctx, ssh, args...).Output()
	path, errMsg, parseErr := parseNewResult(out)
	if parseErr != nil {
		if runErr != nil {
			return "", wspExecError("wsp new", runErr)
		}
		return "", parseErr
	}
	if errMsg != "" {
		if isAlreadyExists(errMsg) {
			// Skip base-branch application on re-resolve: the workspace
			// already exists with whatever commits the agent has made on
			// the feature branch, so we must not reset its HEAD.
			return m.Path(branch)
		}
		return "", fmt.Errorf("wsp new %s: %s", branch, errMsg)
	}
	if len(groups) > 1 {
		for _, g := range groups[1:] {
			if err := m.repoAdd(ctx, branch, path, g); err != nil {
				return "", fmt.Errorf("wsp new %s: %w", branch, err)
			}
		}
	}
	if err := applyBaseBranches(ctx, path, branch, repos); err != nil {
		return "", fmt.Errorf("wsp new %s: base branch setup: %w", branch, err)
	}
	return path, nil
}

// applyBaseBranches resets each repo's feature branch HEAD to its declared
// base branch. Called only after a fresh `wsp new` succeeds — the freshly
// created branch has no commits yet, so `git checkout -B` is a safe reset.
//
// For each repo with BaseBranch set:
//
//	cd <workspace>/<repo-dir>
//	git fetch <pinned url> +refs/heads/<base_branch>:refs/remotes/origin/<base_branch>
//	git checkout -B <branch> refs/remotes/origin/<base_branch>
//
// The fetch goes to the URL pinned from the repo's identity, never to
// `origin` (the repo's config is agent-writable), through [hostgit.Fetch],
// so it uses the transport the policy picks for that URL. Repos with
// BaseBranch empty are left as wsp configured them (default branch or
// remote-tracking the feature branch if it already exists).
func applyBaseBranches(ctx context.Context, workspaceDir, branch string, repos []Repo) error {
	for _, r := range repos {
		if r.BaseBranch == "" {
			continue
		}
		url := repoURL(r)
		if url == "" {
			return fmt.Errorf("%s: base branch %s: no identity to pin a fetch URL from", r.DirName(), r.BaseBranch)
		}
		repoDir := filepath.Join(workspaceDir, r.DirName())
		tracking := "refs/remotes/origin/" + r.BaseBranch
		if _, err := hostgit.Fetch(ctx, hostgit.FetchOptions{
			Dir: repoDir, URL: url, Branch: r.BaseBranch, Ref: tracking,
		}); err != nil {
			return fmt.Errorf("%s: fetch %s %s: %w", r.DirName(), url, r.BaseBranch, err)
		}
		if out, err := hostgit.Combined(ctx, repoDir,
			"checkout", "-B", branch, tracking); err != nil {
			return fmt.Errorf("%s: git checkout -B %s %s: %w: %s",
				r.DirName(), branch, tracking, err, strings.TrimSpace(string(out)))
		}
	}
	return nil
}

// AddRepos clones repos into the already-existing workspace named branch via
// `wsp repo add`, which — unlike `wsp new` — operates on the CURRENT
// directory rather than taking a workspace argument, so this resolves the
// workspace path first and runs the command with that as its cwd.
//
// Mirrors Create's bootstrapping: repos flagged Create are created empty on
// the remote first (ensureCreated), and every repo is registered in wsp's
// global registry if it isn't already (ensureRegistered) — both are already
// idempotent, so calling this repeatedly with the same repos is safe. Repos
// are added one `wsp repo add` per transport group, each with its own env.
func (m *WspManager) AddRepos(ctx context.Context, branch string, repos []Repo) error {
	if len(repos) == 0 {
		return nil
	}
	if branch == "" {
		return fmt.Errorf("workspace: branch is required")
	}
	path, err := m.Path(branch)
	if err != nil {
		return fmt.Errorf("wsp repo add %s: %w", branch, err)
	}
	if err := m.ensureCreated(ctx, repos); err != nil {
		return err
	}
	groups, err := m.groupByTransport(repos)
	if err != nil {
		return err
	}
	if err := m.ensureRegistered(ctx, repos); err != nil {
		return err
	}
	for _, g := range groups {
		if err := m.repoAdd(ctx, branch, path, g); err != nil {
			return err
		}
	}
	return nil
}

// repoAdd runs `wsp repo add` for one transport group in the workspace at
// path (wsp repo add works on its cwd).
func (m *WspManager) repoAdd(ctx context.Context, branch, path string, g transportGroup) error {
	args := []string{"repo", "add", "--json"}
	for _, r := range g.repos {
		args = append(args, r.Ref())
	}
	cmd := m.command(ctx, g.ssh, args...)
	cmd.Dir = path
	out, runErr := cmd.CombinedOutput()
	if runErr != nil {
		return fmt.Errorf("wsp repo add %s in %s: %w: %s", branch, path, runErr, strings.TrimSpace(string(out)))
	}
	return nil
}

func (m *WspManager) Path(branch string) (string, error) {
	if branch == "" {
		return "", fmt.Errorf("workspace: branch is required")
	}
	out, err := m.localCommand(context.Background(), "ls", "--json").Output()
	if err != nil {
		return "", wspExecError("wsp ls", err)
	}
	entries, parseErr := parseLsResult(out)
	if parseErr != nil {
		return "", parseErr
	}
	for _, e := range entries {
		if e.Name == branch {
			return e.Path, nil
		}
	}
	return "", fmt.Errorf("wsp ls: workspace %q not found", branch)
}

func (m *WspManager) Remove(ctx context.Context, branch string, force bool) error {
	if branch == "" {
		return fmt.Errorf("workspace: branch is required")
	}
	args := []string{"rm", "--json"}
	if force {
		// wsp rm refuses a workspace with unmerged branches or user content
		// unless --force is given. The archive path passes force=true because
		// the cleanup task has already validated the workspace is ready to go.
		args = append(args, "--force")
	}
	args = append(args, branch)
	// Remove only ever runs with force from the archive path; without
	// --force wsp rm fetches every repo's mirror under this one env, which
	// is wrong for a mixed-org workspace's atko repos.
	cmd := m.localCommand(ctx, args...)
	out, runErr := cmd.Output()
	// wsp rm of a missing workspace exits 1 but still writes JSON. Parse first.
	ok, errMsg, parseErr := parseRmResult(out)
	if parseErr != nil {
		if runErr != nil {
			return wspExecError("wsp rm", runErr)
		}
		return parseErr
	}
	if ok {
		return nil
	}
	if isNotFound(errMsg) {
		return nil
	}
	return fmt.Errorf("wsp rm %s: %s", branch, errMsg)
}

// ensureCreated creates any repo flagged Create that isn't already on the
// remote, so `wsp new` has something to clone. Existence is checked with
// `gh repo view`; missing repos are created empty with `gh repo create`.
// Idempotent: an already-present repo (or a create that races into "already
// exists") is a no-op.
func (m *WspManager) ensureCreated(ctx context.Context, repos []Repo) error {
	for _, r := range repos {
		if !r.Create {
			continue
		}
		ownerName, err := ghOwnerName(r.Identity)
		if err != nil {
			return err
		}
		if m.ghRepoExists(ctx, ownerName) {
			continue
		}
		args := ghCreateArgs(ownerName, r.Visibility)
		if out, err := exec.CommandContext(ctx, m.gh(), args...).CombinedOutput(); err != nil {
			if isAlreadyExists(string(out)) {
				continue
			}
			return fmt.Errorf("gh repo create %s: %w: %s", ownerName, err, strings.TrimSpace(string(out)))
		}
	}
	return nil
}

// ghRepoExists reports whether owner/name already exists on GitHub. A zero
// exit from `gh repo view` means it does; any error (not found, no auth) is
// treated as "does not exist" so ensureCreated attempts creation and surfaces
// the real error there if creation also fails.
func (m *WspManager) ghRepoExists(ctx context.Context, ownerName string) bool {
	return exec.CommandContext(ctx, m.gh(), "repo", "view", ownerName).Run() == nil
}

// ghOwnerName converts a wsp identity ("github.com/<org>/<name>") to the
// "<org>/<name>" gh expects. New-repo creation via gh is GitHub-specific, so
// non-github identities are rejected with a clear error.
func ghOwnerName(identity string) (string, error) {
	const host = "github.com/"
	if !strings.HasPrefix(identity, host) {
		return "", fmt.Errorf("cannot create repo for non-github identity %q", identity)
	}
	rest := strings.TrimPrefix(identity, host)
	if strings.Count(rest, "/") != 1 || strings.HasPrefix(rest, "/") || strings.HasSuffix(rest, "/") {
		return "", fmt.Errorf("cannot derive owner/name from identity %q", identity)
	}
	return rest, nil
}

// ghCreateArgs builds the `gh repo create` argv for a new empty repo.
// Visibility defaults to private; only "public" opts out. --add-readme seeds a
// default branch so the subsequent `wsp new` clone + feature-branch checkout
// has a base to fork from (a zero-commit repo has no branch).
func ghCreateArgs(ownerName, visibility string) []string {
	vis := "--private"
	if visibility == "public" {
		vis = "--public"
	}
	return []string{"repo", "create", ownerName, vis, "--add-readme"}
}

// ensureRegistered makes sure every repo in repos is present in wsp's
// global registry. Missing repos are added via `wsp registry add` with an
// SSH URL derived from their identity, run with that URL's transport (it
// clones the mirror). Repos given by shortname only are trusted to be
// resolvable by wsp itself.
func (m *WspManager) ensureRegistered(ctx context.Context, repos []Repo) error {
	if len(repos) == 0 {
		return nil
	}
	var needIdent bool
	for _, r := range repos {
		if r.Identity != "" {
			needIdent = true
			break
		}
	}
	if !needIdent {
		return nil
	}
	known, err := m.registeredIdentities(ctx)
	if err != nil {
		return err
	}
	for _, r := range repos {
		if r.Identity == "" {
			continue
		}
		if _, ok := known[r.Identity]; ok {
			continue
		}
		url := sshURLFromIdentity(r.Identity)
		if url == "" {
			return fmt.Errorf("wsp: cannot derive URL from identity %q", r.Identity)
		}
		if err := m.registryAdd(ctx, url); err != nil {
			return err
		}
	}
	return nil
}

func (m *WspManager) registeredIdentities(ctx context.Context) (map[string]struct{}, error) {
	out, runErr := m.localCommand(ctx, "registry", "ls", "--json").Output()
	entries, parseErr := parseRegistryListResult(out)
	if parseErr != nil {
		if runErr != nil {
			return nil, wspExecError("wsp registry ls", runErr)
		}
		return nil, parseErr
	}
	known := make(map[string]struct{}, len(entries))
	for _, e := range entries {
		known[e.Identity] = struct{}{}
	}
	return known, nil
}

func (m *WspManager) registryAdd(ctx context.Context, url string) error {
	ssh := m.transport(url)
	if ssh.Err != nil {
		return fmt.Errorf("wsp registry add %s: ssh transport %q: %w", url, ssh.Name, ssh.Err)
	}
	out, runErr := m.command(ctx, ssh, "registry", "add", "--json", url).Output()
	ok, errMsg, parseErr := parseRegistryAddResult(out)
	if parseErr != nil {
		if runErr != nil {
			return wspExecError("wsp registry add", runErr)
		}
		return parseErr
	}
	if ok {
		return nil
	}
	if errMsg == "" && runErr != nil {
		return wspExecError("wsp registry add", runErr)
	}
	return fmt.Errorf("wsp registry add %s: %s", url, errMsg)
}

// sshURLFromIdentity converts a wsp identity ("github.com/<org>/<name>") to
// the SSH clone URL wsp's registry-add accepts. Works for any provider that
// uses the standard git@host:org/repo.git format (github, gitlab, bitbucket).
// Returns "" for identities that don't have a host/org/name shape.
func sshURLFromIdentity(identity string) string {
	first := strings.Index(identity, "/")
	if first <= 0 || first == len(identity)-1 {
		return ""
	}
	host := identity[:first]
	rest := identity[first+1:]
	if !strings.Contains(rest, "/") {
		return ""
	}
	return "git@" + host + ":" + rest + ".git"
}

// wspExecError unwraps exec.ExitError so the message includes wsp's stderr.
func wspExecError(prefix string, err error) error {
	if ee, ok := err.(*exec.ExitError); ok {
		return fmt.Errorf("%s: %w: %s", prefix, err, strings.TrimSpace(string(ee.Stderr)))
	}
	return fmt.Errorf("%s: %w", prefix, err)
}

func isAlreadyExists(msg string) bool { return strings.Contains(msg, "already exists") }

// "opening /…/.wsp.yaml" is wsp's specific not-found signature for `rm`.
func isNotFound(msg string) bool { return strings.Contains(msg, "opening") }

// ---- JSON shapes ----

type wspNewResult struct {
	OK    bool   `json:"ok"`
	Path  string `json:"path"`
	Error string `json:"error"`
}

type wspListResult struct {
	Workspaces []wspListEntry `json:"workspaces"`
}

type wspListEntry struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

// wspRmResult is `wsp rm --json` output. Current wsp reports one entry per
// workspace under "removals"; older releases printed a single top-level
// {ok, error}. Both are accepted.
type wspRmResult struct {
	OK       bool         `json:"ok"`
	Error    string       `json:"error"`
	Removals []wspRmEntry `json:"removals"`
}

type wspRmEntry struct {
	Workspace string `json:"workspace"`
	OK        bool   `json:"ok"`
	Error     string `json:"error"`
}

type wspRegistryListResult struct {
	Repos []wspRegistryEntry `json:"repos"`
}

type wspRegistryEntry struct {
	Identity  string `json:"identity"`
	Shortname string `json:"shortname"`
	URL       string `json:"url"`
}

type wspRegistryAddResult struct {
	OK    bool   `json:"ok"`
	Error string `json:"error"`
}

// parseNewResult returns (path, errMsg, parseErr).
//
// `wsp new --json` prints a human "Creating workspace…" line to stdout before
// the JSON body, so we scan for the first '{' and decode from there.
func parseNewResult(out []byte) (string, string, error) {
	body := jsonBody(out)
	if body == nil {
		return "", "", fmt.Errorf("wsp new: no JSON in output: %s", strings.TrimSpace(string(out)))
	}
	var r wspNewResult
	if err := json.Unmarshal(body, &r); err != nil {
		return "", "", fmt.Errorf("wsp new: parse JSON: %w: %s", err, body)
	}
	return r.Path, r.Error, nil
}

func parseLsResult(out []byte) ([]wspListEntry, error) {
	body := jsonBody(out)
	if body == nil {
		return nil, fmt.Errorf("wsp ls: no JSON in output: %s", strings.TrimSpace(string(out)))
	}
	var r wspListResult
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, fmt.Errorf("wsp ls: parse JSON: %w", err)
	}
	return r.Workspaces, nil
}

// parseRegistryListResult extracts the {identity, shortname, url} entries
// from `wsp registry ls --json` output.
func parseRegistryListResult(out []byte) ([]wspRegistryEntry, error) {
	body := jsonBody(out)
	if body == nil {
		return nil, fmt.Errorf("wsp registry ls: no JSON in output: %s", strings.TrimSpace(string(out)))
	}
	var r wspRegistryListResult
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, fmt.Errorf("wsp registry ls: parse JSON: %w", err)
	}
	return r.Repos, nil
}

// parseRegistryAddResult returns (ok, errMsg, parseErr) — same shape as the
// other `{ok, error}` wsp responses.
func parseRegistryAddResult(out []byte) (bool, string, error) {
	body := jsonBody(out)
	if body == nil {
		return false, "", fmt.Errorf("wsp registry add: no JSON in output")
	}
	var r wspRegistryAddResult
	if err := json.Unmarshal(body, &r); err != nil {
		return false, "", fmt.Errorf("wsp registry add: parse JSON: %w", err)
	}
	return r.OK, r.Error, nil
}

// parseRmResult returns (ok, errMsg, parseErr).
func parseRmResult(out []byte) (bool, string, error) {
	body := jsonBody(out)
	if body == nil {
		// Empty stdout is plausible when wsp ran but produced nothing on the
		// captured stream; let the caller fall back to exec error.
		return false, "", fmt.Errorf("wsp rm: no JSON in output")
	}
	var r wspRmResult
	if err := json.Unmarshal(body, &r); err != nil {
		return false, "", fmt.Errorf("wsp rm: parse JSON: %w", err)
	}
	if len(r.Removals) > 0 {
		// One workspace per call, so the first failing entry is the answer.
		for _, e := range r.Removals {
			if !e.OK {
				return false, e.Error, nil
			}
		}
		return true, "", nil
	}
	return r.OK, r.Error, nil
}

// jsonBody returns the slice of out starting at the first '{' character, or
// nil if there isn't one. wsp prefixes some commands with a human progress
// line before emitting the JSON body.
func jsonBody(out []byte) []byte {
	for i, b := range out {
		if b == '{' {
			return out[i:]
		}
	}
	return nil
}
