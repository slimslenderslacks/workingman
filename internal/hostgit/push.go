package hostgit

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// RepoURL is the pinned push URL of a project repo (project.yaml org/name):
// the SSH URL wsp clones it from, git@github.com:<org>/<name>.git.
func RepoURL(org, name string) string {
	return "git@github.com:" + org + "/" + name + ".git"
}

// IdentityURL converts a wsp identity ("github.com/<org>/<name>") to its SSH
// URL, git@<host>:<org>/<name>.git, or "" when the identity has no
// host/org/name shape.
func IdentityURL(identity string) string {
	host, rest, ok := strings.Cut(identity, "/")
	if !ok || host == "" || rest == "" || !strings.Contains(rest, "/") {
		return ""
	}
	return "git@" + host + ":" + rest + ".git"
}

// Error is a failed git step of a push primitive. Output is git's combined
// stdout and stderr, what a caller puts in blocked_reason.
type Error struct {
	Op     string
	Output string
	Err    error
}

func (e *Error) Error() string {
	if e.Output == "" {
		return fmt.Sprintf("%s: %v", e.Op, e.Err)
	}
	return fmt.Sprintf("%s: %v\n%s", e.Op, e.Err, e.Output)
}

func (e *Error) Unwrap() error { return e.Err }

// PushStatus says what a successful Push did to the remote ref.
type PushStatus string

const (
	// Created: the branch did not exist on the remote (its first publish).
	Created PushStatus = "created"
	// FastForwarded: the remote branch moved forward to the local tip.
	FastForwarded PushStatus = "fast-forwarded"
	// UpToDate: the remote branch already was the local tip; nothing pushed.
	UpToDate PushStatus = "up-to-date"
)

// PushOptions describes one Push.
type PushOptions struct {
	// Dir is a checkout (or worktree) of the repo whose branch is pushed.
	Dir string
	// Branch is pushed as refs/heads/<Branch>:refs/heads/<Branch>.
	Branch string
	// URL is the pinned remote: RepoURL in production, any URL (a local bare
	// repo in tests). The repo's own remotes are never consulted.
	URL string
	// Remote is the remote name whose tracking ref refs/remotes/<Remote>/<Branch>
	// is moved to the pushed commit, and which SetUpstream records. Empty
	// means "origin".
	Remote string
	// SetUpstream records branch.<Branch>.remote/merge when the branch has no
	// upstream yet — the intended first publish. An existing upstream is never
	// changed.
	SetUpstream bool
}

// PushResult is what a successful Push did.
type PushResult struct {
	Status PushStatus
	// Local is the commit pushed, and what the remote ref now is.
	Local string
	// Before is the remote ref before the push, "" when it did not exist.
	Before string
	// UpstreamSet is true when SetUpstream recorded a new upstream.
	UpstreamSet bool
	// Output is git push's combined output.
	Output string
}

// Push publishes refs/heads/<Branch> of the repo at o.Dir to o.URL as a plain
// fast-forward: never forced, hooks off (--no-verify and no hooks dir), from a
// clean-room repo so none of the repo's config applies. It then reads the
// remote ref back and fails unless it equals the local tip. A rejected push
// (non-fast-forward, or anything else) returns an *Error with git's output.
func Push(ctx context.Context, o PushOptions) (PushResult, error) {
	var res PushResult
	if err := checkBranch(ctx, o.Branch); err != nil {
		return res, err
	}
	if err := checkURL(o.URL); err != nil {
		return res, err
	}
	remote := o.Remote
	if remote == "" {
		remote = "origin"
	}
	ref := "refs/heads/" + o.Branch
	local, err := revParse(ctx, o.Dir, ref)
	if err != nil {
		return res, err
	}
	res.Local = local
	objects, err := Output(ctx, o.Dir, "rev-parse", "--path-format=absolute", "--git-path", "objects")
	if err != nil {
		return res, err
	}
	room, err := newCleanRoom(ctx, strings.TrimSpace(string(objects)))
	if err != nil {
		return res, err
	}
	defer os.RemoveAll(room)

	before, err := remoteRef(ctx, room, o.URL, ref)
	if err != nil {
		return res, err
	}
	res.Before = before
	out, err := CombinedURL(ctx, room, o.URL, "push", "--porcelain", o.URL, local+":"+ref)
	res.Output = strings.TrimSpace(string(out))
	if err != nil {
		return res, &Error{Op: "git push " + o.URL + " " + ref, Output: res.Output, Err: err}
	}
	switch {
	case before == "":
		res.Status = Created
	case before == local:
		res.Status = UpToDate
	default:
		res.Status = FastForwarded
	}
	if err := verify(ctx, room, o.URL, ref, local); err != nil {
		return res, err
	}

	if _, err := Output(ctx, o.Dir, "update-ref", "refs/remotes/"+remote+"/"+o.Branch, local); err != nil {
		return res, err
	}
	if o.SetUpstream {
		set, err := setUpstream(ctx, o.Dir, o.Branch, remote)
		if err != nil {
			return res, err
		}
		res.UpstreamSet = set
	}
	return res, nil
}

// RemoteRef reads refs/heads/<branch> at url (`git ls-remote`, from a clean
// room) and returns its commit, "" when the branch does not exist there.
func RemoteRef(ctx context.Context, url, branch string) (string, error) {
	if err := checkBranch(ctx, branch); err != nil {
		return "", err
	}
	if err := checkURL(url); err != nil {
		return "", err
	}
	room, err := newCleanRoom(ctx, "")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(room)
	return remoteRef(ctx, room, url, "refs/heads/"+branch)
}

// Verify checks that refs/heads/<branch> at url is want, returning an *Error
// that says what the remote has otherwise.
func Verify(ctx context.Context, url, branch, want string) error {
	got, err := RemoteRef(ctx, url, branch)
	if err != nil {
		return err
	}
	return checkRemote(url, "refs/heads/"+branch, got, want)
}

func verify(ctx context.Context, room, url, ref, want string) error {
	got, err := remoteRef(ctx, room, url, ref)
	if err != nil {
		return err
	}
	return checkRemote(url, ref, got, want)
}

func checkRemote(url, ref, got, want string) error {
	if got == want {
		return nil
	}
	if got == "" {
		got = "missing"
	}
	return &Error{Op: "verify " + url + " " + ref, Err: fmt.Errorf("remote is %s, want %s", got, want)}
}

func remoteRef(ctx context.Context, room, url, ref string) (string, error) {
	out, err := CombinedURL(ctx, room, url, "ls-remote", "--refs", url, ref)
	if err != nil {
		return "", &Error{Op: "git ls-remote " + url + " " + ref, Output: strings.TrimSpace(string(out)), Err: err}
	}
	for _, line := range strings.Split(string(out), "\n") {
		sha, name, ok := strings.Cut(strings.TrimSpace(line), "\t")
		if ok && name == ref {
			return sha, nil
		}
	}
	return "", nil
}

// FetchOptions describes one Fetch.
type FetchOptions struct {
	// Dir is a checkout (or worktree) of the repo that receives the objects.
	Dir string
	// URL is the pinned remote, as for PushOptions.URL.
	URL string
	// Branch is fetched as refs/heads/<Branch> from URL.
	Branch string
	// Ref is the full ref in the repo set to the fetched commit, e.g.
	// refs/remotes/origin/<Branch>. It is updated as a forced refspec
	// (`+refs/heads/<Branch>:<Ref>`) would update it.
	Ref string
}

// Fetch fetches refs/heads/<Branch> from o.URL into the repo at o.Dir and
// points o.Ref at it, returning the commit. Like Push it runs the network
// step in a clean room — whose object directory is the repo's own, so the
// objects land in the repo — so none of the repo's config (origin,
// url.<base>.insteadOf, remote.<url>.*, …) applies, and the transport is the
// policy's for o.URL. Only the final update-ref runs in the repo.
func Fetch(ctx context.Context, o FetchOptions) (string, error) {
	if err := checkBranch(ctx, o.Branch); err != nil {
		return "", err
	}
	if err := checkURL(o.URL); err != nil {
		return "", err
	}
	if !strings.HasPrefix(o.Ref, "refs/") {
		return "", fmt.Errorf("hostgit: invalid ref %q", o.Ref)
	}
	if _, err := Output(ctx, "", "check-ref-format", o.Ref); err != nil {
		return "", fmt.Errorf("hostgit: invalid ref %q: %w", o.Ref, err)
	}
	objects, err := Output(ctx, o.Dir, "rev-parse", "--path-format=absolute", "--git-path", "objects")
	if err != nil {
		return "", err
	}
	room, err := newSharedRoom(ctx, strings.TrimSpace(string(objects)))
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(room)

	// Offer what the repo already has at Ref, so only new objects come over.
	if have, err := revParse(ctx, o.Dir, o.Ref); err == nil {
		if _, err := Output(ctx, room, "update-ref", "refs/heads/have", have); err != nil {
			return "", err
		}
	}
	src := "refs/heads/" + o.Branch
	out, err := CombinedURL(ctx, room, o.URL, "fetch", "--no-tags", "--no-auto-maintenance",
		"--no-write-commit-graph", "--no-write-fetch-head", o.URL, "+"+src+":refs/heads/fetched")
	if err != nil {
		return "", &Error{Op: "git fetch " + o.URL + " " + src, Output: strings.TrimSpace(string(out)), Err: err}
	}
	sha, err := revParse(ctx, room, "refs/heads/fetched")
	if err != nil {
		return "", err
	}
	if _, err := Output(ctx, o.Dir, "update-ref", o.Ref, sha); err != nil {
		return "", err
	}
	return sha, nil
}

// AheadState is how a local branch relates to its remote counterpart.
type AheadState string

const (
	// InSync: the remote branch is the local tip.
	InSync AheadState = "in-sync"
	// Ahead: the local tip is a fast-forward of the remote branch, or the
	// branch does not exist on the remote yet — a push would publish it.
	Ahead AheadState = "ahead"
	// Behind: the remote branch is a fast-forward of the local tip.
	Behind AheadState = "behind"
	// Diverged: neither contains the other (or the remote tip is not in the
	// local repo); a fast-forward push would be rejected.
	Diverged AheadState = "diverged"
)

// AheadResult is what CheckAhead found.
type AheadResult struct {
	State AheadState
	// Local is the local branch tip.
	Local string
	// Remote is the remote branch tip, "" when it does not exist.
	Remote string
}

// CheckAhead reports whether refs/heads/<branch> of the repo at dir is ahead of
// the same branch at url: one ls-remote against the pinned URL plus local
// ancestry checks. Use it to decide whether a push is needed.
func CheckAhead(ctx context.Context, dir, url, branch string) (AheadResult, error) {
	var res AheadResult
	local, err := revParse(ctx, dir, "refs/heads/"+branch)
	if err != nil {
		return res, err
	}
	res.Local = local
	remote, err := RemoteRef(ctx, url, branch)
	if err != nil {
		return res, err
	}
	res.Remote = remote
	switch {
	case remote == local:
		res.State = InSync
	case remote == "":
		res.State = Ahead
	default:
		if _, err := Output(ctx, dir, "cat-file", "-e", remote+"^{commit}"); err != nil {
			res.State = Diverged
			return res, nil
		}
		if ok, err := isAncestor(ctx, dir, remote, local); err != nil {
			return res, err
		} else if ok {
			res.State = Ahead
			return res, nil
		}
		if ok, err := isAncestor(ctx, dir, local, remote); err != nil {
			return res, err
		} else if ok {
			res.State = Behind
		} else {
			res.State = Diverged
		}
	}
	return res, nil
}

func isAncestor(ctx context.Context, dir, a, b string) (bool, error) {
	_, err := Output(ctx, dir, "merge-base", "--is-ancestor", a, b)
	if err == nil {
		return true, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return false, nil
	}
	return false, err
}

func revParse(ctx context.Context, dir, ref string) (string, error) {
	out, err := Output(ctx, dir, "rev-parse", "--verify", "--end-of-options", ref+"^{commit}")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// setUpstream records <remote>/<branch> as the branch's upstream unless it
// already has one, and reports whether it did.
func setUpstream(ctx context.Context, dir, branch, remote string) (bool, error) {
	if out, err := Output(ctx, dir, "config", "--get", "branch."+branch+".remote"); err == nil && strings.TrimSpace(string(out)) != "" {
		return false, nil
	}
	if _, err := Output(ctx, dir, "config", "branch."+branch+".remote", remote); err != nil {
		return false, err
	}
	if _, err := Output(ctx, dir, "config", "branch."+branch+".merge", "refs/heads/"+branch); err != nil {
		return false, err
	}
	return true, nil
}

// newCleanRoom makes a throwaway bare repo with no hooks, no templates and no
// config beyond what `git init` writes. With objects set, its alternates
// borrow that object directory so it can push the repo's commits. The caller
// removes it.
func newCleanRoom(ctx context.Context, objects string) (string, error) {
	room, err := os.MkdirTemp("", "hostgit-")
	if err != nil {
		return "", err
	}
	if _, err := Output(ctx, "", "init", "--bare", "-q", "--template=", room); err != nil {
		os.RemoveAll(room)
		return "", err
	}
	if objects != "" {
		info := filepath.Join(room, "objects", "info")
		if err := os.MkdirAll(info, 0o755); err != nil {
			os.RemoveAll(room)
			return "", err
		}
		if err := os.WriteFile(filepath.Join(info, "alternates"), []byte(objects+"\n"), 0o644); err != nil {
			os.RemoveAll(room)
			return "", err
		}
	}
	return room, nil
}

// newSharedRoom is a clean room whose objects directory is objects itself
// (a symlink), so what it fetches lands in that repo. Git in it must never
// prune: nothing in the room references the repo's objects, so Fetch turns
// off auto-maintenance (gc.auto is never reached).
func newSharedRoom(ctx context.Context, objects string) (string, error) {
	room, err := newCleanRoom(ctx, "")
	if err != nil {
		return "", err
	}
	own := filepath.Join(room, "objects")
	if err := os.RemoveAll(own); err != nil {
		os.RemoveAll(room)
		return "", err
	}
	if err := os.Symlink(objects, own); err != nil {
		os.RemoveAll(room)
		return "", err
	}
	return room, nil
}

func checkBranch(ctx context.Context, branch string) error {
	if branch == "" || strings.HasPrefix(branch, "-") {
		return fmt.Errorf("hostgit: invalid branch %q", branch)
	}
	if _, err := Output(ctx, "", "check-ref-format", "refs/heads/"+branch); err != nil {
		return fmt.Errorf("hostgit: invalid branch %q: %w", branch, err)
	}
	return nil
}

func checkURL(url string) error {
	if url == "" || strings.HasPrefix(url, "-") || strings.ContainsAny(url, "\n\x00") {
		return fmt.Errorf("hostgit: invalid remote URL %q", url)
	}
	return nil
}
