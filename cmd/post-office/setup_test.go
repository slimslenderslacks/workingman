package main

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/slimslenderslacks/work/internal/onepassword"
	"github.com/slimslenderslacks/work/internal/postoffice/mcpserver"
	"github.com/slimslenderslacks/work/internal/postoffice/tokensync"
)

type fakeVault map[string]string

func (v fakeVault) Set(_ context.Context, key, value string) (onepassword.Change, error) {
	cur, ok := v[key]
	v[key] = value
	switch {
	case !ok:
		return onepassword.Created, nil
	case cur != value:
		return onepassword.Updated, nil
	}
	return onepassword.Unchanged, nil
}

func TestSetupSyncsVault(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	vault := fakeVault{}
	var opened []string
	restarts := 0
	deps := setupDeps{
		openVault: func(_ context.Context, name string) (tokensync.Secrets, error) {
			opened = append(opened, name)
			return vault, nil
		},
		restart: func(context.Context) (string, error) {
			restarts++
			return "restarted post-office (com.workingman.post-office)", nil
		},
		getenv: func(string) string { return "" },
	}
	run := func(args ...string) string {
		t.Helper()
		var out bytes.Buffer
		if err := setup(append([]string{"--dir", dir}, args...), &out, deps); err != nil {
			t.Fatalf("setup %q: %v", args, err)
		}
		return out.String()
	}
	tok := func() string {
		t.Helper()
		s, err := mcpserver.ReadToken(mcpserver.TokenPath(dir))
		if err != nil {
			t.Fatal(err)
		}
		return s
	}

	if out := run(); !strings.Contains(out, "vault copied workingman/"+tokensync.Key) || restarts != 0 {
		t.Errorf("first run, %d restarts:\n%s", restarts, out)
	}
	if vault[tokensync.Key] != tok() || opened[0] != onepassword.DefaultVault {
		t.Errorf("vault %q (opened %q), disk %q", vault[tokensync.Key], opened, tok())
	}
	if out := run(); !strings.Contains(out, "vault in sync") || restarts != 0 {
		t.Errorf("re-run, %d restarts:\n%s", restarts, out)
	}
	if out := run("--rotate"); !strings.Contains(out, "vault updated, restarted post-office") || restarts != 1 {
		t.Errorf("rotate, %d restarts:\n%s", restarts, out)
	}
	if vault[tokensync.Key] != tok() {
		t.Error("vault not updated on rotate")
	}

	// --rotate --no-vault still restarts the service; --print only prints.
	before := tok()
	if out := run("--rotate", "--no-vault"); !strings.Contains(out, "skipped (--no-vault)") || restarts != 2 || len(opened) != 3 {
		t.Errorf("--rotate --no-vault, %d restarts, opened %q:\n%s", restarts, opened, out)
	}
	if tok() == before {
		t.Error("--rotate did not replace the token")
	}
	if out := run("--print"); strings.TrimSpace(out) != tok() || len(opened) != 3 {
		t.Errorf("--print opened the vault or printed more than the token: %q", out)
	}
}
