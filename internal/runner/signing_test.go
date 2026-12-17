package runner

import (
	"reflect"
	"testing"

	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/gitsign"
	"github.com/slimslenderslacks/work/internal/hostgit"
	"github.com/slimslenderslacks/work/internal/workspace"
)

// Two real public keys (`ssh-add -L` lines) and their user.signingkey
// literals: the agent's default and atko identities.
const (
	testSigningKeyLine = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIPWDwoeacRzDRXwJgB/XcgYE8BMplNZPfQS/GWRYpli/ default"
	testSigningKey     = "key::ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIPWDwoeacRzDRXwJgB/XcgYE8BMplNZPfQS/GWRYpli/"
	testAtkoKeyLine    = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIASWsy54VHBsBoyxPwqfYKrIe13yif9+kxNuIMXAwnD3 atko"
	testAtkoKey        = "key::ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIASWsy54VHBsBoyxPwqfYKrIe13yif9+kxNuIMXAwnD3"
)

// testMixedSigning is a mixed-org session: an atko repo and a personal one.
func testMixedSigning() gitsign.Signing {
	orgs, _ := hostgit.ParseOrgGlobs(hostgit.DefaultOCMOrgs)
	k := gitsign.Keys{On: true, Orgs: orgs, Contract: true, Default: testSigningKey, Atko: testAtkoKey}
	return k.For([]gitsign.Repo{
		{Org: "atko-sec", Name: "svc", GitDir: "/ws/svc/.git"},
		{Org: "slimslenderslacks", Name: "workingman", GitDir: "/ws/workingman/.git"},
	})
}

var signingTestRepos = []workspace.Repo{
	{Identity: "github.com/atko-sec/svc"},
	{Identity: "github.com/slimslenderslacks/workingman", Shortname: "wm"},
	{Shortname: "local-only"}, // no org: left out
}

func TestSigningReposFromProject(t *testing.T) {
	want := []gitsign.Repo{
		{Org: "atko-sec", Name: "svc", GitDir: "/ws/proj/svc/.git"},
		{Org: "slimslenderslacks", Name: "workingman", GitDir: "/ws/proj/wm/.git"},
	}
	if got := SigningRepos("/ws/proj", signingTestRepos); !reflect.DeepEqual(got, want) {
		t.Errorf("SigningRepos = %+v, want %+v", got, want)
	}

	// A task agent in its worktree signs against the shared clones' git
	// dirs, which are its worktrees' common dirs.
	task := Plan{Kind: agent.TaskAgent, Repos: signingTestRepos, TaskWorktree: "/ws/proj/.worktrees/t1"}
	if got := signingRepos(task, "/ws/proj/.worktrees/t1", ""); !reflect.DeepEqual(got, want) {
		t.Errorf("task worktree: %+v", got)
	}
	commit := Plan{Kind: agent.CommitAgent, Repos: signingTestRepos}
	if got := signingRepos(commit, "/ws/proj", ""); !reflect.DeepEqual(got, want) {
		t.Errorf("commit agent: %+v", got)
	}
	// Sessions outside a project's workspace have no repos (default key).
	if got := signingRepos(Plan{Kind: agent.WorkingmanAgent, Repos: signingTestRepos}, "/orch", ""); got != nil {
		t.Errorf("workingman agent: %+v, want none", got)
	}
}

func TestSigningArgs(t *testing.T) {
	r := &Runner{SigningOrgs: "atko*,okta-*"}
	got := r.signingArgs(SigningRepos("/ws/proj", signingTestRepos[:1]))
	want := []string{"--signing-orgs", "atko*,okta-*", "--signing-repo", "atko-sec/svc=/ws/proj/svc/.git"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("signingArgs = %v, want %v", got, want)
	}
	if got := (&Runner{}).signingArgs(nil); got != nil {
		t.Errorf("no orgs, no repos: %v, want none", got)
	}
}
