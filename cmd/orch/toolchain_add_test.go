package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestToolchainAdd(t *testing.T) {
	repo := t.TempDir()
	file := filepath.Join(repo, ".workingman-toolchain.yaml")
	os.WriteFile(file, []byte("packages:\n  - go\n"), 0o644)
	var out, errb bytes.Buffer
	if code := runToolchain([]string{"add", "--repo", repo, "ripgrep", "go", "jq"}, &out, &errb); code != 0 {
		t.Fatalf("code %d err %q", code, errb.String())
	}
	got, _ := os.ReadFile(file)
	if want := "packages:\n  - go\n  - jq\n  - ripgrep\n"; string(got) != want {
		t.Errorf("file = %q, want %q", got, want)
	}
}

func TestToolchainAddCreatesFile(t *testing.T) {
	repo := t.TempDir()
	var out, errb bytes.Buffer
	if code := runToolchainAdd([]string{"--repo", repo, "nodejs_22"}, &out, &errb); code != 0 {
		t.Fatalf("code %d err %q", code, errb.String())
	}
	got, _ := os.ReadFile(filepath.Join(repo, ".workingman-toolchain.yaml"))
	if !strings.Contains(string(got), "- nodejs_22") {
		t.Errorf("file = %q", got)
	}
}

func TestToolchainAddErrors(t *testing.T) {
	repo := t.TempDir()
	var out, errb bytes.Buffer
	if runToolchainAdd([]string{"--repo", repo}, &out, &errb) != 2 {
		t.Error("no attrs should exit 2")
	}
	if runToolchainAdd([]string{"--repo", repo, "bad attr; rm"}, &out, &errb) != 1 {
		t.Error("invalid attr should exit 1")
	}
	if _, err := os.Stat(filepath.Join(repo, ".workingman-toolchain.yaml")); err == nil {
		t.Error("file created despite invalid attr")
	}
}
