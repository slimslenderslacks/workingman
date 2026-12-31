package toolchain

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	s, err := Parse([]byte("nixpkgs: nixos-24.11\npackages: [ripgrep, go_1_23, ripgrep, python3Packages.numpy]\n"))
	if err != nil {
		t.Fatal(err)
	}
	want := Spec{Nixpkgs: "nixos-24.11", Packages: []string{"go_1_23", "python3Packages.numpy", "ripgrep"}}
	if !reflect.DeepEqual(s, want) {
		t.Fatalf("got %+v want %+v", s, want)
	}
}

func TestParseEmptyAndComments(t *testing.T) {
	for _, in := range []string{"", "# nothing\n", "---\n"} {
		s, err := Parse([]byte(in))
		if err != nil || !reflect.DeepEqual(s, Spec{}) {
			t.Errorf("%q: %+v, %v", in, s, err)
		}
	}
}

func TestParseErrors(t *testing.T) {
	for _, in := range []string{
		"packages: [\"go; rm -rf /\"]",
		"packages: [\"$(id)\"]",
		"packages: [\"a b\"]",
		"packages: [\"a|b\"]",
		"packages: [\"`x`\"]",
		"packages: [\"-flag\"]",
		"packages: [\"\"]",
		"packages: [\"a..b\"]",
		"nixpkgs: \"x; y\"",
		"nixpkgs: \"-bad\"",
		"bogus: 1",
		"packages: notalist",
	} {
		if _, err := Parse([]byte(in)); err == nil {
			t.Errorf("%q: expected error", in)
		}
	}
}

func TestLoadMissing(t *testing.T) {
	s, err := Load(t.TempDir())
	if err != nil || !reflect.DeepEqual(s, Spec{}) {
		t.Fatalf("%+v, %v", s, err)
	}
}

func TestLoadInvalidMentionsPath(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, FileName), []byte("packages: [\"a;b\"]"), 0o644)
	_, err := Load(dir)
	if err == nil || !strings.Contains(err.Error(), FileName) {
		t.Fatalf("got %v", err)
	}
}

func read(t *testing.T, dir string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, FileName))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestAppendCreates(t *testing.T) {
	dir := t.TempDir()
	if err := AppendPackages(dir, "ripgrep", "go_1_23", "ripgrep"); err != nil {
		t.Fatal(err)
	}
	if got, want := read(t, dir), "packages:\n  - go_1_23\n  - ripgrep\n"; got != want {
		t.Fatalf("got %q want %q", got, want)
	}
	s, err := Load(dir)
	if err != nil || !reflect.DeepEqual(s.Packages, []string{"go_1_23", "ripgrep"}) {
		t.Fatalf("%+v %v", s, err)
	}
}

func TestAppendPreservesComments(t *testing.T) {
	dir := t.TempDir()
	in := `# toolchain for this repo
nixpkgs: nixos-24.11  # pinned

packages:
  # languages
  - nodejs_22
  - go_1_23 # build
  # tools
  - ripgrep
`
	os.WriteFile(filepath.Join(dir, FileName), []byte(in), 0o644)
	if err := AppendPackages(dir, "jq", "go_1_23"); err != nil {
		t.Fatal(err)
	}
	got := read(t, dir)
	for _, c := range []string{"# toolchain for this repo", "# pinned", "# languages", "# build", "# tools", "nixpkgs: nixos-24.11"} {
		if !strings.Contains(got, c) {
			t.Errorf("lost %q in:\n%s", c, got)
		}
	}
	s, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"go_1_23", "jq", "nodejs_22", "ripgrep"}
	if !reflect.DeepEqual(s.Packages, want) || s.Nixpkgs != "nixos-24.11" {
		t.Fatalf("%+v", s)
	}
}

func TestAppendDeterministicAndIdempotent(t *testing.T) {
	dir := t.TempDir()
	AppendPackages(dir, "b", "a")
	first := read(t, dir)
	AppendPackages(dir, "a")
	AppendPackages(dir, "b", "a")
	if read(t, dir) != first {
		t.Fatalf("not idempotent:\n%s", read(t, dir))
	}
	dir2 := t.TempDir()
	AppendPackages(dir2, "a")
	AppendPackages(dir2, "b")
	if read(t, dir2) != first {
		t.Fatalf("order-dependent:\n%s", read(t, dir2))
	}
}

func TestAppendVariantFiles(t *testing.T) {
	for name, in := range map[string]string{
		"comment only": "# just a note\n",
		"empty key":    "packages:\n",
		"flow":         "packages: [b, a]\n",
		"pin only":     "nixpkgs: nixos-24.11\n",
	} {
		dir := t.TempDir()
		os.WriteFile(filepath.Join(dir, FileName), []byte(in), 0o644)
		if err := AppendPackages(dir, "c"); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		s, err := Load(dir)
		if err != nil || !contains(s.Packages, "c") {
			t.Errorf("%s: %+v %v\n%s", name, s, err, read(t, dir))
		}
	}
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

func TestAppendInvalidLeavesFile(t *testing.T) {
	dir := t.TempDir()
	AppendPackages(dir, "a")
	before := read(t, dir)
	if err := AppendPackages(dir, "ok", "bad;name"); err == nil {
		t.Fatal("expected error")
	}
	if read(t, dir) != before {
		t.Fatal("file changed")
	}
}

func TestAppendBadExistingFile(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, FileName), []byte("packages: 3\n"), 0o644)
	if err := AppendPackages(dir, "a"); err == nil {
		t.Fatal("expected error")
	}
}

func TestMerge(t *testing.T) {
	got, err := Merge(
		Spec{Packages: []string{"b", "a"}},
		Spec{Nixpkgs: "nixos-24.11", Packages: []string{"c", "a"}},
		Spec{Nixpkgs: "nixos-24.11"},
	)
	if err != nil {
		t.Fatal(err)
	}
	want := Spec{Nixpkgs: "nixos-24.11", Packages: []string{"a", "b", "c"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v", got)
	}
	if got, err := Merge(); err != nil || !reflect.DeepEqual(got, Spec{}) {
		t.Fatalf("empty merge: %+v %v", got, err)
	}
}

func TestMergeConflict(t *testing.T) {
	_, err := Merge(Spec{Nixpkgs: "nixos-24.11"}, Spec{Nixpkgs: "nixos-24.05"})
	if !errors.Is(err, ErrPinConflict) {
		t.Fatalf("got %v", err)
	}
}

func TestDigest(t *testing.T) {
	a := Spec{Nixpkgs: "x", Packages: []string{"b", "a", "a"}}
	b := Spec{Nixpkgs: "x", Packages: []string{"a", "b"}}
	if a.Digest() != b.Digest() || a.Canonical() != b.Canonical() {
		t.Fatal("equal sets differ")
	}
	if len(a.Digest()) != 64 {
		t.Fatalf("digest %q", a.Digest())
	}
	for _, other := range []Spec{
		{Nixpkgs: "y", Packages: []string{"a", "b"}},
		{Nixpkgs: "x", Packages: []string{"a"}},
		{Nixpkgs: "x", Packages: []string{"a", "b", "c"}},
		{Packages: []string{"a", "b"}},
	} {
		if other.Digest() == a.Digest() {
			t.Errorf("collision with %+v", other)
		}
	}
	// A pin must not be confusable with a package.
	if (Spec{Nixpkgs: "a"}).Digest() == (Spec{Packages: []string{"a"}}).Digest() {
		t.Error("pin/package collision")
	}
}
