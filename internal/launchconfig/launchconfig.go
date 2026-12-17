package launchconfig

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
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
	if c == (Config{}) {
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
	return nil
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
