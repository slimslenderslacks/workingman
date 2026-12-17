package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"golang.org/x/crypto/ssh"

	"github.com/slimslenderslacks/work/internal/hostgit"
)

// Errors of an unavailable host-git ssh transport. A push whose URL selects
// the transport fails with one of these; there is never a fallback to the
// other transport (or to whatever ~/.ssh/config would pick, i.e. 1Password).
var (
	errNoDaemonAgent = errors.New("no daemon ssh-agent")
	errOCMNotFound   = errors.New("ocm not found: atko repos require it")
)

// sshPolicyConfig is what the host-git ssh policy is built from: the
// --ssh-ocm-* flags and the daemon's private ssh-agent.
type sshPolicyConfig struct {
	// OCMOrgs is --ssh-ocm-orgs: comma-separated org globs whose repos use
	// ocm, matched case-insensitively.
	OCMOrgs string
	// OCMBin is --ssh-ocm-bin: the ocm binary, absolute or looked up on PATH.
	OCMBin string
	// OCMVariant is --ssh-ocm-variant: GIT_SSH_VARIANT for ocm.
	OCMVariant string
	// AgentSock is SSH_AUTH_SOCK, or "" when it is unusable (unset or the
	// macOS launchd agent).
	AgentSock string
	// DefaultPub is ORCH_SSH_DEFAULT_PUB, the public half of the agent's
	// default identity. Empty means "<socket dir>/default.pub", where the
	// start scripts write it (docs/reference/setup-scripts.md, "Agent
	// identities and public-key files").
	DefaultPub string
}

// sshPolicy is the built policy plus what the host_git_ssh audit event
// reports about it.
type sshPolicy struct {
	Orgs        hostgit.OrgGlobs
	DaemonAgent hostgit.SSH
	// Key is the SHA256 fingerprint of the daemon agent's default identity,
	// "" when there is no daemon-agent transport.
	Key string
	OCM hostgit.SSH
}

// buildSSHPolicy builds the host-git ssh transports. It only fails on bad
// flags; a missing agent, default identity or ocm binary instead leaves that
// transport unavailable (Err set), so pushes that need it fail and the rest
// keep working.
func buildSSHPolicy(c sshPolicyConfig) (*sshPolicy, error) {
	orgs, err := hostgit.ParseOrgGlobs(c.OCMOrgs)
	if err != nil {
		return nil, fmt.Errorf("--ssh-ocm-orgs: %w", err)
	}
	switch c.OCMVariant {
	case "ssh", "simple":
	default:
		return nil, fmt.Errorf("--ssh-ocm-variant: %q is not ssh or simple", c.OCMVariant)
	}
	p := &sshPolicy{Orgs: orgs}
	p.DaemonAgent, p.Key = daemonAgentSSH(c.AgentSock, c.DefaultPub)
	p.OCM = hostgit.SSH{Name: "ocm", Variant: c.OCMVariant}
	if bin, err := resolveOCM(c.OCMBin); err != nil {
		p.OCM.Argv = []string{c.OCMBin, "handler", "ssh"}
		p.OCM.Err = fmt.Errorf("%w (%v)", errOCMNotFound, err)
	} else {
		p.OCM.Argv = []string{bin, "handler", "ssh"}
	}
	return p, nil
}

// Policy is the hostgit.Policy: ocm for a github.com repo in an ocm org, the
// daemon agent for everything else (other orgs, other hosts, no URL).
func (p *sshPolicy) Policy() hostgit.Policy {
	return func(url string) hostgit.SSH {
		if p.Orgs.Match(url) {
			return p.OCM
		}
		return p.DaemonAgent
	}
}

// auditFields are the host_git_ssh audit event's key/value pairs.
func (p *sshPolicy) auditFields() []string {
	render := func(s hostgit.SSH) string {
		if s.Err != nil {
			return "unavailable: " + s.Err.Error()
		}
		return s.Command()
	}
	return []string{
		"ocm_orgs", strings.Join(p.Orgs, ","),
		"daemon_agent", render(p.DaemonAgent),
		"key", p.Key,
		"ocm", render(p.OCM),
		"ocm_variant", p.OCM.Variant,
	}
}

// daemonAgentSSH is the daemon-agent transport: OpenSSH pinned to the
// private agent's socket and its default identity, never prompting. The
// identity comes from the start scripts' default.pub, never from the agent's
// key order (the agent also holds the atko key). It returns the identity's
// fingerprint, or an unavailable transport when the socket or the identity
// is missing.
func daemonAgentSSH(sock, pub string) (hostgit.SSH, string) {
	s := hostgit.SSH{Name: "daemon-agent", Argv: []string{"ssh"}, Variant: "ssh"}
	if sock == "" {
		s.Err = errNoDaemonAgent
		return s, ""
	}
	sock, err := filepath.Abs(sock)
	if err != nil {
		s.Err = fmt.Errorf("%w: %v", errNoDaemonAgent, err)
		return s, ""
	}
	if fi, err := os.Stat(sock); err != nil {
		s.Err = fmt.Errorf("%w: %v", errNoDaemonAgent, err)
		return s, ""
	} else if fi.Mode().Type() != os.ModeSocket {
		s.Err = fmt.Errorf("%w: %s is not a socket", errNoDaemonAgent, sock)
		return s, ""
	}
	if pub == "" {
		pub = filepath.Join(filepath.Dir(sock), "default.pub")
	}
	pub, err = filepath.Abs(pub)
	if err != nil {
		s.Err = fmt.Errorf("%w: default identity: %v", errNoDaemonAgent, err)
		return s, ""
	}
	key, err := readPublicKey(pub)
	if err != nil {
		s.Err = fmt.Errorf("%w: default identity: %v", errNoDaemonAgent, err)
		return s, ""
	}
	s.Argv = []string{"ssh",
		"-o", "IdentityAgent=" + sock,
		"-o", "IdentitiesOnly=yes",
		"-o", "IdentityFile=" + pub,
		"-o", "BatchMode=yes",
	}
	s.Key = ssh.FingerprintSHA256(key)
	return s, s.Key
}

// readPublicKey parses the single `ssh-add -L` line of a .pub file.
func readPublicKey(path string) (ssh.PublicKey, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	key, _, _, _, err := ssh.ParseAuthorizedKey(b)
	if err != nil {
		return nil, fmt.Errorf("%s: %v", path, err)
	}
	return key, nil
}

// resolveOCM resolves the ocm binary to an absolute, symlink-free path of a
// regular executable file. A bare name is looked up on PATH.
func resolveOCM(bin string) (string, error) {
	if bin == "" {
		return "", errors.New("--ssh-ocm-bin is empty")
	}
	p := bin
	if !strings.ContainsRune(bin, filepath.Separator) {
		lp, err := exec.LookPath(bin)
		if err != nil {
			return "", err
		}
		p = lp
	}
	p, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	if p, err = filepath.EvalSymlinks(p); err != nil {
		return "", err
	}
	fi, err := os.Stat(p)
	if err != nil {
		return "", err
	}
	if !fi.Mode().IsRegular() {
		return "", fmt.Errorf("%s is not a regular file", p)
	}
	if fi.Mode().Perm()&0o111 == 0 {
		return "", fmt.Errorf("%s is not executable", p)
	}
	return p, nil
}
