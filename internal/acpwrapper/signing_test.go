package acpwrapper

import (
	"github.com/slimslenderslacks/work/internal/gitsign"
	"github.com/slimslenderslacks/work/internal/hostgit"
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
