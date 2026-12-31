package toolchain

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// FileName is the name of the toolchain file at the root of a repo.
const FileName = ".workingman-toolchain.yaml"

// Spec is the parsed toolchain file.
type Spec struct {
	// Nixpkgs optionally pins nixpkgs: a channel (nixos-24.11) or a commit.
	Nixpkgs string `yaml:"nixpkgs,omitempty"`
	// Packages are nixpkgs attribute names (go_1_23, nodejs_22, ripgrep).
	Packages []string `yaml:"packages,omitempty"`
}

var (
	// attrRe is a nixpkgs attribute path: dot-separated identifiers. It
	// admits nothing a shell treats specially.
	attrRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_'+-]*(\.[A-Za-z_][A-Za-z0-9_'+-]*)*$`)
	// pinRe is a channel name or commit hash; it may not start with '-'.
	pinRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
)

// ValidateAttr reports whether name is an acceptable nixpkgs attribute name.
func ValidateAttr(name string) error {
	if !attrRe.MatchString(name) {
		return fmt.Errorf("toolchain: invalid package attribute %q: want dot-separated names of letters, digits, '_', '-', '+' and \"'\"", name)
	}
	return nil
}

// ValidatePin reports whether pin is an acceptable nixpkgs pin. Empty is fine.
func ValidatePin(pin string) error {
	if pin != "" && !pinRe.MatchString(pin) {
		return fmt.Errorf("toolchain: invalid nixpkgs pin %q: want a channel name or commit hash", pin)
	}
	return nil
}

// Validate checks the pin and every package name.
func (s Spec) Validate() error {
	if err := ValidatePin(s.Nixpkgs); err != nil {
		return err
	}
	for _, p := range s.Packages {
		if err := ValidateAttr(p); err != nil {
			return err
		}
	}
	return nil
}

// Parse decodes and validates a toolchain file. Unknown fields are an error.
// Empty input is an empty Spec.
func Parse(data []byte) (Spec, error) {
	var s Spec
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&s); err != nil && !errors.Is(err, io.EOF) {
		return Spec{}, fmt.Errorf("toolchain: parse: %w", err)
	}
	if err := s.Validate(); err != nil {
		return Spec{}, err
	}
	s.Packages = normalize(s.Packages)
	return s, nil
}

// Load reads FileName from the repo directory. A missing file yields an empty
// Spec and no error.
func Load(repoDir string) (Spec, error) {
	data, err := os.ReadFile(filepath.Join(repoDir, FileName))
	if errors.Is(err, fs.ErrNotExist) {
		return Spec{}, nil
	}
	if err != nil {
		return Spec{}, fmt.Errorf("toolchain: %w", err)
	}
	s, err := Parse(data)
	if err != nil {
		return Spec{}, fmt.Errorf("%s: %w", filepath.Join(repoDir, FileName), err)
	}
	return s, nil
}

// AppendPackages adds pkgs to the toolchain file in repoDir, creating it if
// needed. The packages list ends up sorted and deduplicated; comments on the
// file and on individual entries are kept (a comment travels with its entry).
// The file is untouched if any name is invalid or nothing changes.
func AppendPackages(repoDir string, pkgs ...string) error {
	for _, p := range pkgs {
		if err := ValidateAttr(p); err != nil {
			return err
		}
	}
	path := filepath.Join(repoDir, FileName)
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("toolchain: %w", err)
	}
	if _, err := Parse(data); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	out, err := appendPackages(data, pkgs)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if bytes.Equal(out, data) {
		return nil
	}
	tmp, err := os.CreateTemp(repoDir, FileName+".tmp*")
	if err != nil {
		return fmt.Errorf("toolchain: %w", err)
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(out); err != nil {
		tmp.Close()
		return fmt.Errorf("toolchain: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("toolchain: %w", err)
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		return fmt.Errorf("toolchain: %w", err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("toolchain: %w", err)
	}
	return nil
}

func appendPackages(data []byte, pkgs []string) ([]byte, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	if doc.Kind == 0 { // empty or comment-free blank file
		doc = yaml.Node{Kind: yaml.DocumentNode, Content: []*yaml.Node{{Kind: yaml.MappingNode, Tag: "!!map"}}}
	}
	root := doc.Content[0]
	if root.Kind == yaml.ScalarNode && root.Tag == "!!null" {
		// Comments only: keep them, and add a mapping below.
		root.Kind, root.Tag, root.Value = yaml.MappingNode, "!!map", ""
	}
	if root.Kind != yaml.MappingNode {
		return nil, errors.New("toolchain: top level must be a mapping")
	}
	var seq *yaml.Node
	for i := 0; i+1 < len(root.Content); i += 2 {
		if root.Content[i].Value == "packages" {
			seq = root.Content[i+1]
		}
	}
	if seq == nil {
		seq = &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
		root.Content = append(root.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "packages"}, seq)
	}
	if seq.Kind == yaml.ScalarNode && seq.Tag == "!!null" { // `packages:` with no value
		seq.Kind, seq.Tag, seq.Value, seq.Style = yaml.SequenceNode, "!!seq", "", 0
	}
	if seq.Kind != yaml.SequenceNode {
		return nil, errors.New("toolchain: packages must be a list")
	}
	seq.Style &^= yaml.FlowStyle
	seen := map[string]bool{}
	var items []*yaml.Node
	for _, n := range seq.Content {
		if !seen[n.Value] {
			seen[n.Value] = true
			items = append(items, n)
		}
	}
	for _, p := range pkgs {
		if !seen[p] {
			seen[p] = true
			items = append(items, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: p})
		}
	}
	sort.SliceStable(items, func(i, j int) bool { return items[i].Value < items[j].Value })
	seq.Content = items

	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(&doc); err != nil {
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// ErrPinConflict is wrapped by Merge errors when two specs pin different nixpkgs.
var ErrPinConflict = errors.New("toolchain: conflicting nixpkgs pins")

// Merge unions the packages of specs (sorted, deduplicated). The nixpkgs pin
// is the one pin any spec sets; if specs set different non-empty pins Merge
// returns an error wrapping ErrPinConflict, because silently preferring one
// repo's pin would change what the others build against.
func Merge(specs ...Spec) (Spec, error) {
	var out Spec
	var all []string
	for _, s := range specs {
		if s.Nixpkgs != "" {
			if out.Nixpkgs != "" && out.Nixpkgs != s.Nixpkgs {
				return Spec{}, fmt.Errorf("%w: %q and %q", ErrPinConflict, out.Nixpkgs, s.Nixpkgs)
			}
			out.Nixpkgs = s.Nixpkgs
		}
		all = append(all, s.Packages...)
	}
	out.Packages = normalize(all)
	return out, nil
}

// Canonical is the stable text form of the spec: the pin, then the sorted,
// deduplicated packages, one per line. Equal sets give equal output.
func (s Spec) Canonical() string {
	var b strings.Builder
	b.WriteString("nixpkgs=" + s.Nixpkgs + "\n")
	for _, p := range normalize(s.Packages) {
		b.WriteString("package=" + p + "\n")
	}
	return b.String()
}

// Digest is the hex sha256 of Canonical.
func (s Spec) Digest() string {
	sum := sha256.Sum256([]byte(s.Canonical()))
	return hex.EncodeToString(sum[:])
}

// normalize returns a sorted, deduplicated copy; nil for empty input.
func normalize(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := append([]string(nil), in...)
	sort.Strings(out)
	w := 1
	for i := 1; i < len(out); i++ {
		if out[i] != out[i-1] {
			out[w] = out[i]
			w++
		}
	}
	return out[:w]
}
