package launchconfig

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// FileName is daemon.yaml's name in the ~/.workingman directory.
const FileName = "daemon.yaml"

// The environment variables [Config.WriteEnv] exports.
const (
	EnvSSHKeyRef     = "ORCH_SSH_KEY_REF"
	EnvSSHAtkoKeyRef = "ORCH_SSH_ATKO_KEY_REF"
	EnvExtraCACerts  = "WORKINGMAN_EXTRA_CA_CERTS"
	// EnvGitHubRepos is the tracked repositories, comma-separated.
	EnvGitHubRepos = "WORKINGMAN_GITHUB_REPOS"
)

// None is the ssh_atko_key_ref value that skips the atko key.
const None = "none"

// Config is daemon.yaml. Empty fields are unset.
type Config struct {
	// SSHKeyRef is the op:// reference to the default signing key.
	SSHKeyRef string `yaml:"ssh_key_ref,omitempty"`
	// SSHAtkoKeyRef is the op:// reference to the atko* orgs' key, or [None].
	SSHAtkoKeyRef string `yaml:"ssh_atko_key_ref,omitempty"`
	// ExtraCACerts is the absolute path of the extra CA bundle.
	ExtraCACerts string `yaml:"extra_ca_certs,omitempty"`
	// GitHubRepos are the repositories (owner/name) workingman tracks: the
	// GitHub-issue agent turns each new issue in them into a project. Without
	// any, the agent is not started by default.
	GitHubRepos []string `yaml:"github_repos,omitempty"`
}

// Equal reports whether c and o hold the same settings.
func (c Config) Equal(o Config) bool {
	return c.SSHKeyRef == o.SSHKeyRef && c.SSHAtkoKeyRef == o.SSHAtkoKeyRef &&
		c.ExtraCACerts == o.ExtraCACerts && slices.Equal(c.GitHubRepos, o.GitHubRepos)
}

// Path is daemon.yaml in the ~/.workingman directory dir.
func Path(dir string) string { return filepath.Join(dir, FileName) }

// Load reads path. A missing file is an empty Config and exists false.
func Load(path string) (c Config, exists bool, err error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return Config{}, false, nil
	}
	if err != nil {
		return Config{}, false, err
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil && !errors.Is(err, io.EOF) {
		return Config{}, true, fmt.Errorf("%s: %w", path, err)
	}
	if err := c.Validate(); err != nil {
		return Config{}, true, fmt.Errorf("%s: %w", path, err)
	}
	return c, true, nil
}

// Save validates c and writes it to path, mode 0600, replacing the file
// atomically.
func Save(path string, c Config) error {
	if err := c.Validate(); err != nil {
		return err
	}
	data, err := yaml.Marshal(c)
	if err != nil {
		return err
	}
	if c.Equal(Config{}) {
		data = nil // not "{}"
	}
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(f.Name(), 0o600)
	}
	if err == nil {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		os.Remove(f.Name())
	}
	return err
}

// Validate checks every set field.
func (c Config) Validate() error {
	if c.SSHKeyRef != "" {
		if err := ValidateRef(c.SSHKeyRef, false); err != nil {
			return fmt.Errorf("ssh_key_ref: %w", err)
		}
	}
	if c.SSHAtkoKeyRef != "" {
		if err := ValidateRef(c.SSHAtkoKeyRef, true); err != nil {
			return fmt.Errorf("ssh_atko_key_ref: %w", err)
		}
	}
	if p := c.ExtraCACerts; p != "" {
		if err := plain(p); err != nil {
			return fmt.Errorf("extra_ca_certs: %w", err)
		}
		if !filepath.IsAbs(p) {
			return fmt.Errorf("extra_ca_certs: %q is not an absolute path", p)
		}
	}
	if err := ValidateRepos(c.GitHubRepos); err != nil {
		return fmt.Errorf("github_repos: %w", err)
	}
	return nil
}

// ValidateRepos checks that every entry is a GitHub owner/name and that none
// repeats (case-insensitively, as GitHub names are).
func ValidateRepos(repos []string) error {
	seen := map[string]bool{}
	for _, r := range repos {
		if err := ValidateRepo(r); err != nil {
			return err
		}
		k := strings.ToLower(r)
		if seen[k] {
			return fmt.Errorf("%q is listed twice", r)
		}
		seen[k] = true
	}
	return nil
}

// ValidateRepo checks that repo is owner/name with only the characters GitHub
// allows (letters, digits, '-', '_', '.'), so it is safe in a prompt, a path
// and a shell word.
func ValidateRepo(repo string) error {
	owner, name, ok := strings.Cut(repo, "/")
	if !ok || owner == "" || name == "" || strings.Contains(name, "/") {
		return fmt.Errorf("%q is not owner/name", repo)
	}
	for _, part := range []string{owner, name} {
		if part == "." || part == ".." {
			return fmt.Errorf("%q is not owner/name", repo)
		}
		for _, r := range part {
			ok := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.'
			if !ok {
				return fmt.Errorf("%q is not owner/name: unexpected %q", repo, r)
			}
		}
	}
	return nil
}

// SplitRepos parses a comma-separated repository list (the [EnvGitHubRepos]
// form), dropping blanks. It does not validate.
func SplitRepos(s string) []string {
	var out []string
	for _, f := range strings.Split(s, ",") {
		if f = strings.TrimSpace(f); f != "" {
			out = append(out, f)
		}
	}
	return out
}

// ValidateRef checks that ref has the shape of a 1Password secret reference,
// op://vault/item/[section/]field with an optional ?query; allowNone also
// accepts [None]. It does not ask 1Password whether the item exists.
func ValidateRef(ref string, allowNone bool) error {
	if allowNone && ref == None {
		return nil
	}
	if err := plain(ref); err != nil {
		return err
	}
	rest, ok := strings.CutPrefix(ref, "op://")
	if !ok {
		if allowNone {
			return fmt.Errorf("%q is neither an op:// reference nor %q", ref, None)
		}
		return fmt.Errorf("%q is not an op:// reference", ref)
	}
	rest, _, _ = strings.Cut(rest, "?")
	parts := strings.Split(rest, "/")
	if len(parts) < 3 || len(parts) > 4 {
		return fmt.Errorf("%q is not op://vault/item/[section/]field", ref)
	}
	for _, p := range parts {
		if strings.TrimSpace(p) == "" {
			return fmt.Errorf("%q has an empty path segment", ref)
		}
	}
	return nil
}

// plain rejects control characters, which have no place in a reference or
// a path and would make the shell output harder to read.
func plain(s string) error {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("%q contains a control character", s)
		}
	}
	return nil
}

// WriteEnv writes one `export NAME='value'` line per set field, quoted for
// POSIX sh, for `eval "$(orch setup --print-env)"`.
func (c Config) WriteEnv(w io.Writer) error {
	for _, kv := range [][2]string{
		{EnvSSHKeyRef, c.SSHKeyRef},
		{EnvSSHAtkoKeyRef, c.SSHAtkoKeyRef},
		{EnvExtraCACerts, c.ExtraCACerts},
		{EnvGitHubRepos, strings.Join(c.GitHubRepos, ",")},
	} {
		if kv[1] == "" {
			continue
		}
		if _, err := fmt.Fprintf(w, "export %s=%s\n", kv[0], ShellQuote(kv[1])); err != nil {
			return err
		}
	}
	return nil
}

// ShellQuote single-quotes s for POSIX sh.
func ShellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
