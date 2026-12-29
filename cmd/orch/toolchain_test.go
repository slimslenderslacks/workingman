package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func toolchainFixture(t *testing.T) (repo, kit string) {
	repo, kit = t.TempDir(), t.TempDir()
	os.WriteFile(filepath.Join(repo, ".workingman-toolchain.yaml"), []byte("packages:\n  - go\n"), 0o644)
	os.MkdirAll(filepath.Join(kit, "nix"), 0o755)
	os.WriteFile(filepath.Join(kit, "nix", "IMAGE_VERSION"), []byte("0.1.0\n"), 0o644)
	return
}

func TestToolchainKey(t *testing.T) {
	repo, kit := toolchainFixture(t)
	var out, errb bytes.Buffer
	code := runToolchain([]string{"key", "--acp-kit", kit, "--store", t.TempDir(), repo}, &out, &errb)
	if code != 0 || !strings.HasPrefix(out.String(), "docker.io/slimslenderslacks/toolchain-claude-code:") {
		t.Fatalf("code %d out %q err %q", code, out.String(), errb.String())
	}
}

func TestToolchainUsageErrors(t *testing.T) {
	var out, errb bytes.Buffer
	if runToolchain(nil, &out, &errb) != 2 || runToolchain([]string{"nope"}, &out, &errb) != 2 {
		t.Error("want exit 2")
	}
	if runToolchain([]string{"key", "--store", t.TempDir()}, &out, &errb) != 2 {
		t.Error("missing --acp-kit should exit 2")
	}
	_, kit := toolchainFixture(t)
	if runToolchain([]string{"key", "--acp-kit", kit, "--harness", "gemini", "--store", t.TempDir()}, &out, &errb) != 1 {
		t.Error("bad harness should exit 1")
	}
}
