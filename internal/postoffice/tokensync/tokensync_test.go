package tokensync

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/slimslenderslacks/work/internal/onepassword"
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

func TestSync(t *testing.T) {
	ctx := context.Background()
	v := fakeVault{}
	restarts := 0
	restart := func(context.Context) (string, error) { restarts++; return "restarted post-office (x)", nil }

	for _, tc := range []struct {
		token, want string
		restarts    int
	}{
		{"tok1", "copied", 0},
		{"tok1", "in sync", 0},
		{"tok2", "updated, restarted post-office (x)", 1},
	} {
		res, err := Sync(ctx, v, tc.token, restart)
		if err != nil {
			t.Fatal(err)
		}
		if res.String() != tc.want || restarts != tc.restarts || v[Key] != tc.token {
			t.Errorf("Sync(%s) = %q, %d restarts, vault %q; want %q, %d", tc.token, res, restarts, v[Key], tc.want, tc.restarts)
		}
	}

	if _, err := Sync(ctx, v, "", restart); err == nil {
		t.Error("empty token synced")
	}
	failing := func(context.Context) (string, error) { return "", errors.New("boom") }
	res, err := Sync(ctx, v, "tok3", failing)
	if err == nil || res.Change != onepassword.Updated || strings.Contains(err.Error(), "tok3") {
		t.Errorf("restart failure: %v, %v", res, err)
	}
}

func TestLaunchdRestarter(t *testing.T) {
	ctx := context.Background()
	var calls []string
	loaded := map[string]bool{}
	lctl := func(_ context.Context, args ...string) ([]byte, error) {
		calls = append(calls, strings.Join(args, " "))
		if args[0] == "print" && !loaded[args[1]] {
			return []byte("Could not find service"), errors.New("exit status 113")
		}
		return nil, nil
	}

	note, err := LaunchdRestarter("darwin", 501, lctl)(ctx)
	if err != nil || !strings.Contains(note, "not loaded") {
		t.Errorf("nothing loaded: %q, %v", note, err)
	}
	for _, c := range calls {
		if strings.HasPrefix(c, "kickstart") {
			t.Errorf("kickstarted with nothing loaded: %q", calls)
		}
	}

	calls = nil
	loaded["gui/501/homebrew.mxcl.workingman"] = true
	note, err = LaunchdRestarter("darwin", 501, lctl)(ctx)
	if err != nil || note != "restarted post-office (homebrew.mxcl.workingman)" {
		t.Errorf("brew service: %q, %v", note, err)
	}
	if last := calls[len(calls)-1]; last != "kickstart -k gui/501/homebrew.mxcl.workingman" {
		t.Errorf("last call %q", last)
	}

	// Current Homebrew labels its services sh.brew.<formula>.
	calls = nil
	delete(loaded, "gui/501/homebrew.mxcl.workingman")
	loaded["gui/501/sh.brew.workingman"] = true
	note, err = LaunchdRestarter("darwin", 501, lctl)(ctx)
	if err != nil || note != "restarted post-office (sh.brew.workingman)" {
		t.Errorf("current brew service: %q, %v", note, err)
	}
	if last := calls[len(calls)-1]; last != "kickstart -k gui/501/sh.brew.workingman" {
		t.Errorf("last call %q", last)
	}

	calls = nil
	note, err = LaunchdRestarter("linux", 501, lctl)(ctx)
	if err != nil || len(calls) != 0 || !strings.Contains(note, "no launchd") {
		t.Errorf("linux: %q, %v, calls %q", note, err, calls)
	}
}
