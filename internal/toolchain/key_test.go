package toolchain

import (
	"strings"
	"testing"
)

func mustKey(t *testing.T, harness string, s Spec, v string) string {
	t.Helper()
	k, err := ImageKey(harness, s, v)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func TestImageKeyShape(t *testing.T) {
	k := mustKey(t, "claude-code", Spec{Packages: []string{"go"}}, "1.0")
	if !strings.HasPrefix(k, "docker.io/slimslenderslacks/toolchain-claude-code:") {
		t.Fatal(k)
	}
	if tag := k[strings.LastIndex(k, ":")+1:]; len(tag) != tagLen {
		t.Fatalf("tag %q", tag)
	}
}

func TestImageKeyStable(t *testing.T) {
	a := mustKey(t, "codex", Spec{Nixpkgs: "nixos-24.11", Packages: []string{"go", "ripgrep"}}, "1.0")
	b := mustKey(t, "codex", Spec{Nixpkgs: "nixos-24.11", Packages: []string{"ripgrep", "go", "go"}}, "1.0")
	if a != b {
		t.Fatalf("order/duplicates changed key: %s vs %s", a, b)
	}
}

func TestImageKeySensitivity(t *testing.T) {
	base := Spec{Nixpkgs: "nixos-24.11", Packages: []string{"go", "ripgrep"}}
	ref := mustKey(t, "codex", base, "1.0")
	for name, k := range map[string]string{
		"harness":  mustKey(t, "claude-code", base, "1.0"),
		"acp-kit":  mustKey(t, "codex", base, "1.1"),
		"pin":      mustKey(t, "codex", Spec{Nixpkgs: "nixos-25.05", Packages: base.Packages}, "1.0"),
		"no pin":   mustKey(t, "codex", Spec{Packages: base.Packages}, "1.0"),
		"packages": mustKey(t, "codex", Spec{Nixpkgs: base.Nixpkgs, Packages: []string{"go"}}, "1.0"),
	} {
		if k == ref {
			t.Errorf("changing %s did not change the key", name)
		}
	}
	// Tag alone (same harness) must differ for non-harness inputs.
	if ImageTag("codex", base, "1.0") == ImageTag("codex", base, "1.1") {
		t.Error("acp-kit version not in tag")
	}
}

func TestImageKeyInvalid(t *testing.T) {
	for _, h := range []string{"", "A", "a/b", "a:b", "-x"} {
		if _, err := ImageKey(h, Spec{}, "1"); err == nil {
			t.Errorf("harness %q accepted", h)
		}
	}
	if _, err := ImageKey("codex", Spec{Packages: []string{"a b"}}, "1"); err == nil {
		t.Error("invalid package accepted")
	}
}
