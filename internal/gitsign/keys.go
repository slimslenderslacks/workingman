package gitsign

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/crypto/ssh"

	"github.com/slimslenderslacks/work/internal/hostgit"
)

// Repo is one repository a sandbox commits in: its GitHub org and name, from
// project.yaml (or the wsp identity), and its git dir, which the sandbox
// mounts at the same path as the host. For a wsp workspace this is
// <shared>/<dir>/.git, the common dir of the shared clone and of every task
// worktree cut from it. Nothing here comes from the repo's own config, which
// the agent can edit.
type Repo struct {
	Org    string
	Name   string
	GitDir string
}

// URL is the pinned remote URL the daemon pushes Repo to.
func (r Repo) URL() string {
	return "git@github.com:" + r.Org + "/" + r.Name + ".git"
}

// ParseRepo parses the `<org>/<name>=<gitdir>` form acp-wrapper's
// --signing-repo flag carries (String's inverse).
func ParseRepo(s string) (Repo, error) {
	id, dir, ok := strings.Cut(s, "=")
	org, name, ok2 := strings.Cut(id, "/")
	if !ok || !ok2 || org == "" || name == "" || strings.Contains(name, "/") || !filepath.IsAbs(dir) {
		return Repo{}, fmt.Errorf("gitsign: bad signing repo %q (want <org>/<name>=<absolute git dir>)", s)
	}
	return Repo{Org: org, Name: name, GitDir: filepath.Clean(dir)}, nil
}

// String is the `<org>/<name>=<gitdir>` form ParseRepo reads.
func (r Repo) String() string { return r.Org + "/" + r.Name + "=" + r.GitDir }

// Keys picks the key each repo signs with. The org decides, with the same
// case-insensitive globs as the daemon's push transport (--ssh-ocm-orgs):
// a matching ("atko") org signs with the atko identity, every other repo with
// the default one.
//
// The keys come from the identity contract the start scripts set up
// (docs/reference/setup-scripts.md, "Agent identities and public-key files")
// when it is in place. Otherwise HostKey resolves user.signingkey from the
// host's git config for the repo's pinned URL, so an includeIf
// hasconfig:remote.*.url rule picks the key it would pick on the host.
type Keys struct {
	// On is false when the host does not SSH-sign by default (gpg.format=ssh
	// and commit.gpgsign=true): then no repo signs.
	On bool
	// Orgs are the org globs whose repos sign with Atko.
	Orgs hostgit.OrgGlobs
	// Contract is true when the identity contract is in place; then Default
	// and Atko are the only keys used ("" Atko: atko repos do not sign).
	Contract bool
	Default  string
	Atko     string
	// HostKey, used without the contract, returns the host's
	// user.signingkey for a pinned remote URL ("" URL: user-level config
	// only). Nil means no key.
	HostKey func(url string) string
}

// LoadKeys reads the host's signing setup for the org globs orgs: the
// gpg.format / commit.gpgsign gate from user-level config (Resolve), and the
// identity contract from the environment the start scripts export.
func LoadKeys(orgs hostgit.OrgGlobs) Keys {
	c := Resolve()
	k := Keys{
		On:      strings.EqualFold(c.Format, "ssh") && strings.EqualFold(c.GpgSign, "true"),
		Orgs:    orgs,
		HostKey: HostSigningKey,
	}
	k.Default, k.Atko, k.Contract = ContractKeys(os.Getenv)
	return k
}

// ContractKeys reads the agent's identities from the identity contract:
// ORCH_SSH_DEFAULT_PUB / ORCH_SSH_ATKO_PUB, or, when neither is set,
// default.pub / atko.pub in SSH_AUTH_SOCK's directory. ok is true when the
// default identity is there. Keys come back as KeyLiteral values.
func ContractKeys(getenv func(string) string) (def, atko string, ok bool) {
	defPath, atkoPath := getenv("ORCH_SSH_DEFAULT_PUB"), getenv("ORCH_SSH_ATKO_PUB")
	if defPath == "" && atkoPath == "" {
		if sock := getenv("SSH_AUTH_SOCK"); sock != "" {
			dir := filepath.Dir(sock)
			defPath, atkoPath = filepath.Join(dir, "default.pub"), filepath.Join(dir, "atko.pub")
		}
	}
	read := func(p string) string {
		if p == "" {
			return ""
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return ""
		}
		k, _ := parseKey(string(b))
		return k
	}
	def = read(defPath)
	if def == "" {
		return "", "", false
	}
	return def, read(atkoPath), true
}

// KeyFor is the key a repo of org, pushed to url, signs with; "" means
// unsigned. org "" (no repo) takes the default identity.
func (k Keys) KeyFor(org, url string) string {
	if !k.On {
		return ""
	}
	atko := org != "" && k.Orgs.MatchOrg(org)
	if k.Contract {
		if atko {
			return k.Atko
		}
		return k.Default
	}
	if k.HostKey == nil {
		return ""
	}
	return k.HostKey(url)
}

// For is the signing setup of a sandbox that commits in repos. With no repos
// (a session outside any project) everything signs with the default key.
func (k Keys) For(repos []Repo) Signing {
	if len(repos) == 0 {
		return newSigning(nil, k.KeyFor("", ""))
	}
	rk := make([]RepoKey, len(repos))
	for i, r := range repos {
		rk[i] = RepoKey{GitDir: r.GitDir, Key: k.KeyFor(r.Org, r.URL())}
	}
	return newSigning(rk, "")
}

// HostSigningKey resolves user.signingkey from the host's git config the way
// git would for a repo whose origin is url: in a throwaway repo the daemon
// builds, whose only config is remote.origin.url, so includeIf rules on the
// remote URL match and no agent-writable repo config is read. url "" reads
// the user-level scopes only (Resolve). A key file is read into a KeyLiteral.
func HostSigningKey(url string) string {
	if url == "" {
		return normalizeKey(Resolve().SigningKey)
	}
	dir, err := os.MkdirTemp("", "gitsign-")
	if err != nil {
		return ""
	}
	defer os.RemoveAll(dir)
	git := func(args ...string) (string, error) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		out, err := cmd.Output()
		return strings.TrimSpace(string(out)), err
	}
	if _, err := git("init", "-q"); err != nil {
		return ""
	}
	if _, err := git("config", "remote.origin.url", url); err != nil {
		return ""
	}
	v, err := git("config", "--get", "user.signingkey")
	if err != nil {
		return ""
	}
	return normalizeKey(v)
}

// KeyLiteral is the user.signingkey form of a public key: "key::<type>
// <base64>", which git hands to ssh-keygen as the key itself, so nothing in
// the sandbox has to hold a key file.
func KeyLiteral(k ssh.PublicKey) string {
	return "key::" + k.Type() + " " + base64.StdEncoding.EncodeToString(k.Marshal())
}

// parseKey parses an `ssh-add -L` / .pub line, or a "key::" literal, into a
// KeyLiteral.
func parseKey(s string) (string, bool) {
	s = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(s), "key::"))
	k, _, _, _, err := ssh.ParseAuthorizedKey([]byte(s))
	if err != nil {
		return "", false
	}
	return KeyLiteral(k), true
}

// normalizeKey turns a host user.signingkey value (a literal key or the path
// of a .pub file) into a KeyLiteral. A value it cannot read is returned as
// is, which is what was injected before keys were normalized.
func normalizeKey(v string) string {
	if v == "" {
		return ""
	}
	if k, ok := parseKey(v); ok {
		return k
	}
	p := v
	if rest, ok := strings.CutPrefix(p, "~/"); ok {
		if home, err := os.UserHomeDir(); err == nil {
			p = filepath.Join(home, rest)
		}
	}
	if b, err := os.ReadFile(p); err == nil {
		if k, ok := parseKey(string(b)); ok {
			return k
		}
	}
	return v
}

// RepoKey is the key one repo signs with ("" unsigned).
type RepoKey struct {
	GitDir string
	Key    string
}

// Signing is how a sandbox signs. When every repo signs with the same key
// (or there are no repos) it is that one Key, delivered as plain
// GIT_CONFIG_* env (SigningEnvArgs). When the repos need different keys
// (a mixed-org project) Repos lists every repo and its key: the env then
// turns signing off by default and conditionally includes, per repo git dir,
// a file in the sandbox that turns it on with that repo's key (EnvArgs,
// Install). The zero value signs nothing.
type Signing struct {
	Key   string
	Repos []RepoKey
}

// Single is the Signing of one key for everything.
func Single(key string) Signing { return Signing{Key: key} }

func newSigning(repos []RepoKey, key string) Signing {
	if len(repos) == 0 {
		return Signing{Key: key}
	}
	for _, r := range repos[1:] {
		if r.Key != repos[0].Key {
			return Signing{Repos: repos}
		}
	}
	return Signing{Key: repos[0].Key}
}

// Enabled reports whether anything signs.
func (s Signing) Enabled() bool {
	if s.Key != "" {
		return true
	}
	for _, r := range s.Repos {
		if r.Key != "" {
			return true
		}
	}
	return false
}

// Mixed reports whether repos sign with different keys (Install has files
// to write).
func (s Signing) Mixed() bool { return len(s.Repos) > 0 }

// Keys are the distinct keys in use, in order.
func (s Signing) Keys() []string {
	var out []string
	add := func(k string) {
		if k != "" && !slices.Contains(out, k) {
			out = append(out, k)
		}
	}
	add(s.Key)
	for _, r := range s.Repos {
		add(r.Key)
	}
	return out
}

// Without is s with the keys in drop no longer used: repos that signed with
// them commit unsigned. Preflight's missing keys go here.
func (s Signing) Without(drop []string) Signing {
	if len(drop) == 0 {
		return s
	}
	strip := func(k string) string {
		if slices.Contains(drop, k) {
			return ""
		}
		return k
	}
	if len(s.Repos) == 0 {
		return Signing{Key: strip(s.Key)}
	}
	repos := make([]RepoKey, len(s.Repos))
	for i, r := range s.Repos {
		repos[i] = RepoKey{GitDir: r.GitDir, Key: strip(r.Key)}
	}
	return newSigning(repos, "")
}

// EnvArgs are the `sbx exec -e` flags for s. GIT_CONFIG_* is command-line
// scope, so it beats every config file, including a .git/config the agent
// edits; that holds for the conditional includes too, which git reads at the
// scope of the include.
func (s Signing) EnvArgs() []string {
	if !s.Mixed() {
		return SigningEnvArgs(s.Key)
	}
	if !s.Enabled() {
		return nil
	}
	kv := [][2]string{
		{"gpg.format", "ssh"},
		{"gpg.ssh.program", "ssh-keygen"},
		// Off unless a repo's include turns it on: a repo with no key, or
		// one whose include file is missing, commits unsigned rather than
		// with another repo's key.
		{"commit.gpgsign", "false"},
	}
	for _, r := range s.Repos {
		if r.Key == "" {
			continue
		}
		pat, file := gitdirPattern(r.GitDir), "~/"+includeDir+"/"+includeName(r.GitDir)
		// <gitdir> matches the clone itself, <gitdir>/ (git appends **)
		// its linked worktrees, whose git dirs are <gitdir>/worktrees/<name>.
		kv = append(kv,
			[2]string{"includeIf.gitdir:" + pat + ".path", file},
			[2]string{"includeIf.gitdir:" + pat + "/.path", file})
	}
	args := []string{"-e", fmt.Sprintf("GIT_CONFIG_COUNT=%d", len(kv))}
	for i, p := range kv {
		args = append(args,
			"-e", fmt.Sprintf("GIT_CONFIG_KEY_%d=%s", i, p[0]),
			"-e", fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", i, p[1]))
	}
	return args
}

// includeDir is where, under the sandbox user's home, Install writes the
// per-repo include files. It is inside the sandbox only: nothing on the host
// reads it.
const includeDir = ".config/workingman/signing"

// includeName is the include file of a git dir, unique per path.
func includeName(gitDir string) string {
	h := sha256.Sum256([]byte(gitDir))
	return hex.EncodeToString(h[:8]) + ".gitconfig"
}

// includeFile is the include file's contents for key.
func includeFile(key string) string {
	return "[user]\n\tsigningkey = " + key + "\n[commit]\n\tgpgsign = true\n"
}

// gitdirPattern escapes the glob characters of an includeIf gitdir: pattern.
func gitdirPattern(dir string) string {
	var b strings.Builder
	for _, r := range dir {
		if strings.ContainsRune(`\*?[`, r) {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

// installScript writes its (name, contents) argument pairs into includeDir.
const installScript = `set -e
d="$HOME/` + includeDir + `"
mkdir -p "$d"
while [ $# -gt 1 ]; do printf '%s' "$2" > "$d/$1.tmp"; mv -f "$d/$1.tmp" "$d/$1"; shift 2; done`

// Install writes the per-repo include files of a mixed Signing into the
// sandbox (one `sbx exec`). It does nothing for a single key. Run it after
// Preflight's missing keys are dropped, before the agent starts.
func Install(ctx context.Context, run RunFunc, sbxPath, sandbox string, s Signing) error {
	if !s.Mixed() || !s.Enabled() {
		return nil
	}
	if sbxPath == "" {
		sbxPath = "sbx"
	}
	args := []string{"exec", sandbox, "--", "sh", "-c", installScript, "sh"}
	for _, r := range s.Repos {
		if r.Key != "" {
			args = append(args, includeName(r.GitDir), includeFile(r.Key))
		}
	}
	if out, err := run(ctx, sbxPath, args...); err != nil {
		return fmt.Errorf("gitsign: write signing includes into sandbox %q: %v: %s", sandbox, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// MissingKeys returns the keys that agentKeys (`ssh-add -L` output) does not
// hold. A key that is not a parseable public key (a host key-file path that
// could not be read) cannot be matched, and counts as held when the agent
// holds any key, which is all the check could tell before keys were matched.
func MissingKeys(agentKeys string, keys []string) []string {
	var held []string
	for _, line := range strings.Split(agentKeys, "\n") {
		if k, ok := parseKey(line); ok {
			held = append(held, k)
		}
	}
	var missing []string
	for _, k := range keys {
		if nk, ok := parseKey(k); ok {
			if !slices.Contains(held, nk) {
				missing = append(missing, k)
			}
		} else if len(held) == 0 {
			missing = append(missing, k)
		}
	}
	return missing
}

// Fingerprint is the SHA256 fingerprint of a key, for logs; the value itself
// when it is not a parseable key.
func Fingerprint(key string) string {
	k, _, _, _, err := ssh.ParseAuthorizedKey([]byte(strings.TrimPrefix(key, "key::")))
	if err != nil {
		return key
	}
	return ssh.FingerprintSHA256(k)
}
