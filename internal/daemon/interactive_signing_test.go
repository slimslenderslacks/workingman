package daemon

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"golang.org/x/crypto/ssh"

	"github.com/slimslenderslacks/work/internal/gitsign"
	"github.com/slimslenderslacks/work/internal/project"
	"github.com/slimslenderslacks/work/internal/runner"
)

// signingContract sets up a host that SSH-signs by default and an agent
// identity contract (default.pub, atko.pub) for the rest of the test, and
// returns the two keys as user.signingkey literals.
func signingContract(t *testing.T) (def, atko string) {
	t.Helper()
	dir := t.TempDir()
	gc := filepath.Join(dir, "gitconfig")
	if err := os.WriteFile(gc, []byte("[gpg]\n\tformat = ssh\n[commit]\n\tgpgsign = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", gc)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_COUNT", "")
	pub := func(name string) string {
		pk, _, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		k, err := ssh.NewPublicKey(pk)
		if err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, ssh.MarshalAuthorizedKey(k), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	defPath, atkoPath := pub("default.pub"), pub("atko.pub")
	t.Setenv("ORCH_SSH_DEFAULT_PUB", defPath)
	t.Setenv("ORCH_SSH_ATKO_PUB", atkoPath)
	def, atko, ok := gitsign.ContractKeys(os.Getenv)
	if !ok || atko == "" {
		t.Fatal("contract not readable")
	}
	return def, atko
}

// A `:session`'s keys come from its project.yaml orgs, by the push
// transport's org globs: one key for a single-org project, one per repo for a
// mixed one.
func TestSessionSigningPicksKeyByProjectOrg(t *testing.T) {
	def, atko := signingContract(t)
	d := &Daemon{runner: &runner.Runner{SigningOrgs: "atko*"}}
	repos := func(rs ...project.Repo) []gitsign.Repo {
		return runner.SigningRepos("/ws/p", workspaceReposFor(&project.Project{Repos: rs}))
	}

	if got := d.sessionSigning(repos(project.Repo{Org: "AtkoSec", Name: "svc"})); !reflect.DeepEqual(got, gitsign.Single(atko)) {
		t.Errorf("atko project: %+v, want the atko key", got)
	}
	if got := d.sessionSigning(repos(project.Repo{Org: "docker", Name: "gateway"})); !reflect.DeepEqual(got, gitsign.Single(def)) {
		t.Errorf("personal project: %+v, want the default key", got)
	}
	mixed := d.sessionSigning(repos(project.Repo{Org: "atko-sec", Name: "svc"}, project.Repo{Org: "docker", Name: "gateway"}))
	want := gitsign.Signing{Repos: []gitsign.RepoKey{
		{GitDir: "/ws/p/svc/.git", Key: atko},
		{GitDir: "/ws/p/gateway/.git", Key: def},
	}}
	if !reflect.DeepEqual(mixed, want) {
		t.Errorf("mixed project: %+v, want %+v", mixed, want)
	}
	// A concierge sandbox (no project repos): the default identity.
	if got := d.sessionSigning(nil); !reflect.DeepEqual(got, gitsign.Single(def)) {
		t.Errorf("no repos: %+v, want the default key", got)
	}
}

// The tracked record keeps the repos the keys were chosen for, so a restart
// chooses the same way without reading anything from the repos.
func TestInteractiveSessionRecordsSigningRepos(t *testing.T) {
	e := newWtEnv(t)
	e.provision()
	path := e.saveProject()
	d, _, _ := e.sessionDaemon()
	if _, err := d.OpenInteractiveSession(context.Background(), path); err != nil {
		t.Fatal(err)
	}
	rec, err := d.interactiveRecord("session-" + filepath.Base(e.root))
	if err != nil {
		t.Fatal(err)
	}
	want := gitsign.Repo{Org: "docker", Name: "gateway", GitDir: filepath.Join(e.shared, "gateway", ".git")}
	if !reflect.DeepEqual(rec.SigningRepos, []string{want.String()}) {
		t.Errorf("record signing repos = %v, want [%s]", rec.SigningRepos, want)
	}
	if spec := restartSpec(rec); !reflect.DeepEqual(spec.SigningRepos, []gitsign.Repo{want}) {
		t.Errorf("restart signing repos = %+v", spec.SigningRepos)
	}
}
