package tokensync

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"runtime"
	"strconv"
	"strings"

	"github.com/slimslenderslacks/work/internal/onepassword"
)

// Key is the standalone-codemode secret the token is kept at.
const Key = onepassword.PostOfficeTokenKey

// Labels are the launchd agents that may run post-office: a leftover of the
// retired checkout launchd agent, then the Homebrew service under its current label
// (sh.brew.workingman) and the one older Homebrew releases use
// (homebrew.mxcl.workingman).
var Labels = []string{"com.workingman.post-office", "sh.brew.workingman", "homebrew.mxcl.workingman"}

// Secrets is the part of onepassword.Vault Sync uses.
type Secrets interface {
	Set(ctx context.Context, key, value string) (onepassword.Change, error)
}

// Restarter restarts the post-office service. It returns what it did, for
// the setup output ("restarted post-office (com.workingman.post-office)",
// "post-office is not loaded in launchd; not restarted").
type Restarter func(ctx context.Context) (string, error)

// Result is what Sync did.
type Result struct {
	// Change is what was written to the vault.
	Change onepassword.Change
	// Restart is the Restarter's report, "" when no restart was needed.
	Restart string
}

// String is the one-line outcome: "copied", "in sync" or
// "updated, <restart report>".
func (r Result) String() string {
	switch r.Change {
	case onepassword.Created:
		return "copied"
	case onepassword.Updated:
		return "updated, " + r.Restart
	}
	return "in sync"
}

// Sync makes the vault's Key equal token, restarting post-office with
// restart when that replaced a different value. A restart failure is
// returned with the Result, whose Change still says the vault was updated.
func Sync(ctx context.Context, vault Secrets, token string, restart Restarter) (Result, error) {
	if token == "" {
		return Result{}, errors.New("tokensync: the post-office token is empty")
	}
	ch, err := vault.Set(ctx, Key, token)
	if err != nil {
		return Result{}, err
	}
	res := Result{Change: ch}
	if ch != onepassword.Updated {
		return res, nil
	}
	note, err := restart(ctx)
	res.Restart = note
	if err != nil {
		return res, fmt.Errorf("vault updated, but restarting post-office failed: %w", err)
	}
	return res, nil
}

// OpenVault authenticates to 1Password as the service account
// standalone-codemode-setup creates (onepassword.New) and returns the vault
// named name.
func OpenVault(ctx context.Context, name string) (Secrets, error) {
	c, err := onepassword.New(ctx)
	if err != nil {
		return nil, err
	}
	return onepassword.Vault{Items: onepassword.NewItemStore(c), Name: name}, nil
}

// Launchctl runs launchctl with args and returns its combined output.
type Launchctl func(ctx context.Context, args ...string) ([]byte, error)

// RealLaunchctl runs /bin/launchctl.
func RealLaunchctl(ctx context.Context, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, "launchctl", args...).CombinedOutput()
}

// LaunchdRestarter returns the Restarter that kickstarts (-k: kill, then
// start) the first of Labels loaded in the gui/<uid> domain, with lctl. Off
// macOS (goos != "darwin") it restarts nothing.
func LaunchdRestarter(goos string, uid int, lctl Launchctl) Restarter {
	return func(ctx context.Context) (string, error) {
		if goos != "darwin" {
			return "no launchd on " + goos + "; restart post-office yourself", nil
		}
		domain := "gui/" + strconv.Itoa(uid)
		for _, label := range Labels {
			target := domain + "/" + label
			if _, err := lctl(ctx, "print", target); err != nil {
				continue // not loaded
			}
			if out, err := lctl(ctx, "kickstart", "-k", target); err != nil {
				return "", fmt.Errorf("launchctl kickstart -k %s: %v: %s", target, err, strings.TrimSpace(string(out)))
			}
			return "restarted post-office (" + label + ")", nil
		}
		return "post-office is not loaded in launchd (" + strings.Join(Labels, ", ") + "); not restarted", nil
	}
}

// DefaultRestarter is LaunchdRestarter for this process's OS and user.
func DefaultRestarter(uid int) Restarter {
	return LaunchdRestarter(runtime.GOOS, uid, RealLaunchctl)
}
