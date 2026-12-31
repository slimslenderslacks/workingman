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

func TestToolchainFlagErrors(t *testing.T) {
	repo, kit := toolchainFixture(t)
	tests := []struct {
		name    string
		args    []string
		code    int
		wantErr []string
		noErr   []string
		wantOut string
	}{
		{
			name:    "typo suggests closest flag",
			args:    []string{"key", "--acp-key", kit, repo},
			code:    2,
			wantErr: []string{"unknown flag --acp-key", "did you mean --acp-kit?", "usage: orch toolchain key"},
			noErr:   []string{"flag provided but not defined", "Usage of orch toolchain"},
		},
		{
			name:    "typo with value and single dash keeps spelling",
			args:    []string{"show", "-acp-key=" + kit},
			code:    2,
			wantErr: []string{"unknown flag -acp-key", "did you mean --acp-kit?"},
		},
		{
			name:    "unrelated flag has no suggestion",
			args:    []string{"key", "--frobnicate-everything", repo},
			code:    2,
			wantErr: []string{"unknown flag --frobnicate-everything", "usage: orch toolchain key"},
			noErr:   []string{"did you mean"},
		},
		{
			name: "trailing slash on acp-kit path is accepted",
			args: []string{"key", "--acp-kit", kit + "/", "--store", t.TempDir(), repo},
			code: 0,
		},
		{
			name:    "help prints usage to stdout",
			args:    []string{"key", "-h"},
			code:    0,
			wantOut: "usage: orch toolchain key",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var out, errb bytes.Buffer
			if code := runToolchain(tc.args, &out, &errb); code != tc.code {
				t.Fatalf("code %d, want %d; out %q err %q", code, tc.code, out.String(), errb.String())
			}
			for _, w := range tc.wantErr {
				if !strings.Contains(errb.String(), w) {
					t.Errorf("stderr missing %q: %q", w, errb.String())
				}
			}
			for _, w := range tc.noErr {
				if strings.Contains(errb.String(), w) {
					t.Errorf("stderr should not contain %q: %q", w, errb.String())
				}
			}
			if !strings.Contains(out.String(), tc.wantOut) {
				t.Errorf("stdout missing %q: %q", tc.wantOut, out.String())
			}
		})
	}
}
