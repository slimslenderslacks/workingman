package hostgit

import (
	"errors"
	"fmt"
	"path"
	"strings"
	"sync"
)

// SSH is a pinned ssh transport: the program git runs for ssh URLs. It is
// rendered as GIT_SSH_COMMAND / GIT_SSH_VARIANT and the matching
// core.sshCommand / ssh.variant overrides on every hardened command.
type SSH struct {
	// Name says which transport this is ("daemon-agent", "ocm", "plain"),
	// for audit.
	Name string
	// Argv is the program and its leading arguments, e.g.
	// ["ssh", "-o", "IdentityAgent=/…/agent.sock", …]. Git appends the host
	// and the remote command. Every element is shell-quoted when rendered.
	Argv []string
	// Variant is GIT_SSH_VARIANT / ssh.variant: "ssh" (OpenSSH options) or
	// "simple" (host and command only). Empty means "ssh".
	Variant string
	// Key is the fingerprint of the key the transport pins (the
	// daemon-agent's IdentityFile, e.g. "SHA256:…"), for audit; "" when it
	// pins none.
	Key string
	// Err, when set, marks the transport unavailable (e.g. "no daemon
	// ssh-agent", "ocm not found"). Network commands for a URL that selects
	// it fail with Err up front; there is never a fallback to another
	// transport. Commands with no URL render it as an ssh program that
	// fails with Err, so local commands still run.
	Err error
}

// The unavailable-transport errors a policy sets as SSH.Err (possibly
// wrapped), worded for the blocked_reason of a push that needs the transport.
var (
	// ErrNoDaemonAgent: a repo that pushes with the daemon's ssh-agent, and
	// the daemon has no usable agent.
	ErrNoDaemonAgent = errors.New("no daemon ssh-agent")
	// ErrOCMNotFound: an atko* repo, which pushes with ocm, and ocm is not
	// installed (or not executable).
	ErrOCMNotFound = errors.New("ocm not found: atko repos require it")
)

// Plain is the default transport: plain `ssh`, variant ssh.
var Plain = SSH{Name: "plain", Argv: []string{"ssh"}, Variant: "ssh"}

// Policy picks the transport for a pinned remote URL ("" when no URL is
// known: a command run in a repo, which should not touch the network).
type Policy func(url string) SSH

var (
	policyMu  sync.Mutex
	policy    Policy
	policySet bool
)

// SetPolicy installs the process-wide transport policy. It is meant to be
// called once, at startup, before any git runs; a second call returns an
// error and leaves the first policy in place. Until it is called (and in
// tests) every URL gets Plain — the behaviour before transports existed.
func SetPolicy(p Policy) error {
	if p == nil {
		return errors.New("hostgit: nil ssh policy")
	}
	policyMu.Lock()
	defer policyMu.Unlock()
	if policySet {
		return errors.New("hostgit: ssh policy already set")
	}
	policy, policySet = p, true
	return nil
}

// Transport is the transport the installed policy picks for url, validated:
// an invalid transport comes back with Err set.
func Transport(url string) SSH {
	policyMu.Lock()
	p := policy
	policyMu.Unlock()
	s := Plain
	if p != nil {
		s = p(url)
	}
	if s.Err == nil {
		s.Err = s.validate()
	}
	return s
}

func (s SSH) validate() error {
	if len(s.Argv) == 0 || s.Argv[0] == "" {
		return fmt.Errorf("hostgit: ssh transport %q has no program", s.Name)
	}
	for _, a := range s.Argv {
		if strings.ContainsRune(a, 0) {
			return fmt.Errorf("hostgit: ssh transport %q has a NUL in its arguments", s.Name)
		}
	}
	switch s.Variant {
	case "", "ssh", "simple":
	default:
		return fmt.Errorf("hostgit: ssh transport %q has unsupported variant %q", s.Name, s.Variant)
	}
	return nil
}

// Command is the transport rendered for GIT_SSH_COMMAND / core.sshCommand:
// Argv shell-quoted (git runs it through `sh -c`), so paths with spaces or
// shell syntax reach the program as single arguments.
func (s SSH) Command() string {
	q := make([]string, len(s.Argv))
	for i, a := range s.Argv {
		q[i] = shellQuote(a)
	}
	return strings.Join(q, " ")
}

// variant is Variant with the default applied.
func (s SSH) variant() string {
	if s.Variant == "" {
		return "ssh"
	}
	return s.Variant
}

// Env is the transport as environment variables, GIT_SSH_COMMAND and
// GIT_SSH_VARIANT, for git run by other programs (e.g. wsp). An unavailable
// transport renders as an ssh program that fails with its error.
func (s SSH) Env() []string {
	r := s.rendered()
	return []string{"GIT_SSH_COMMAND=" + r.Command(), "GIT_SSH_VARIANT=" + r.variant()}
}

// config is the transport as core.sshCommand / ssh.variant overrides.
func (s SSH) config() [][2]string {
	r := s.rendered()
	return [][2]string{{"core.sshCommand", r.Command()}, {"ssh.variant", r.variant()}}
}

// rendered replaces an unavailable transport with one that refuses: sh
// prints the error and exits 1, whatever host and command git appends.
func (s SSH) rendered() SSH {
	if s.Err == nil {
		return s
	}
	return SSH{
		Name:    s.Name,
		Argv:    []string{"sh", "-c", `printf '%s\n' "$0" >&2; exit 1`, "hostgit: " + s.Err.Error()},
		Variant: "simple",
	}
}

// shellQuote quotes s for sh unless it only holds characters sh leaves alone.
func shellQuote(s string) string {
	if s != "" && strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_@%+=:,./-") == "" {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// GitHubOrg returns the org of a github.com repo given as an SSH URL
// (git@github.com:<org>/<repo>.git, ssh://git@github.com/<org>/<repo>.git) or
// a wsp identity (github.com/<org>/<repo>). Any other host, or a string with
// no org/repo shape, gives ok=false.
func GitHubOrg(urlOrIdentity string) (org string, ok bool) {
	s := urlOrIdentity
	var rest string
	switch {
	case strings.HasPrefix(s, "ssh://"):
		hostPart, r, found := strings.Cut(strings.TrimPrefix(s, "ssh://"), "/")
		if !found {
			return "", false
		}
		if _, h, found := strings.Cut(hostPart, "@"); found {
			hostPart = h
		}
		if !strings.EqualFold(hostPart, "github.com") {
			return "", false
		}
		rest = r
	case strings.HasPrefix(strings.ToLower(s), "github.com/"):
		rest = s[len("github.com/"):]
	default:
		hostPart, r, found := strings.Cut(s, ":")
		if !found || strings.Contains(hostPart, "/") {
			return "", false
		}
		if _, h, found := strings.Cut(hostPart, "@"); found {
			hostPart = h
		}
		if !strings.EqualFold(hostPart, "github.com") {
			return "", false
		}
		rest = r
	}
	org, repo, found := strings.Cut(rest, "/")
	if !found || org == "" || strings.TrimSuffix(repo, ".git") == "" || strings.Contains(repo, "/") {
		return "", false
	}
	return org, true
}

// DefaultOCMOrgs is the default --ssh-ocm-orgs: the org globs whose repos
// push through ocm and sign with the agent's atko identity (gitsign).
const DefaultOCMOrgs = "atko*"

// OrgGlobs is a set of path.Match patterns for GitHub org names, matched
// case-insensitively (GitHub org names are case-insensitive; git's includeIf
// globs are not).
type OrgGlobs []string

// ParseOrgGlobs parses a comma-separated list of org globs ("atko*" or
// "atko*,okta-*"), dropping empty entries and rejecting malformed patterns.
func ParseOrgGlobs(list string) (OrgGlobs, error) {
	var g OrgGlobs
	for _, p := range strings.Split(list, ",") {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if _, err := path.Match(p, ""); err != nil {
			return nil, fmt.Errorf("hostgit: bad org glob %q: %w", p, err)
		}
		g = append(g, strings.ToLower(p))
	}
	return g, nil
}

// MatchOrg reports whether org matches any glob.
func (g OrgGlobs) MatchOrg(org string) bool {
	if org == "" {
		return false
	}
	org = strings.ToLower(org)
	for _, p := range g {
		if ok, _ := path.Match(strings.ToLower(p), org); ok {
			return true
		}
	}
	return false
}

// Match reports whether urlOrIdentity is a github.com repo (see GitHubOrg)
// whose org matches any glob. Other hosts never match.
func (g OrgGlobs) Match(urlOrIdentity string) bool {
	org, ok := GitHubOrg(urlOrIdentity)
	return ok && g.MatchOrg(org)
}
