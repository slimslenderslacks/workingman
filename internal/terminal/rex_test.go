package terminal

import (
	"context"
	"errors"
	"os/exec"
	"reflect"
	"strings"
	"testing"
)

func TestRexOpenTab(t *testing.T) {
	rec := &recorder{out: []string{`{"window_id":"window:01a10dd6-ce31-760a-a9e5-c273c73fdd7e","block_ids":["block:01a1"]}` + "\n"}}
	r := &Rex{Run: rec.run, Getenv: envOf(map[string]string{"REX_SESSION": "session:01a1-self", "REX_BLOCK": "block:01a1-blk"})}
	id, err := r.OpenTab(context.Background(), sampleTab)
	if err != nil || id != "window:01a10dd6-ce31-760a-a9e5-c273c73fdd7e" {
		t.Fatalf("id=%q err=%v", id, err)
	}
	// The new window is then focused by the id rex printed.
	want := [][]string{
		append([]string{"rex", "window", "new", "-s", "session:01a1-self", "--cwd", "/ws/widget", "--json", "widget", "--"}, sampleTab.Command...),
		{"rex", "window", "focus", "-s", "session:01a1-self", "window:01a10dd6-ce31-760a-a9e5-c273c73fdd7e"},
	}
	if !reflect.DeepEqual(rec.calls, want) {
		t.Errorf("calls = %q\nwant    %q", rec.calls, want)
	}
}

func TestRexOpenTabFocusesByLabelWithoutID(t *testing.T) {
	rec := &recorder{out: []string{"not json"}}
	r := &Rex{Run: rec.run, Getenv: envOf(nil)}
	if _, err := r.OpenTab(context.Background(), sampleTab); err != nil {
		t.Fatal(err)
	}
	if len(rec.calls) != 2 || !reflect.DeepEqual(rec.calls[1], []string{"rex", "window", "focus", "widget"}) {
		t.Errorf("calls = %q, want a focus by label", rec.calls)
	}
}

func TestRexOpenTabFocusFailureKeepsTab(t *testing.T) {
	// The window opened; failing to focus it reports ErrNotFocused with the id.
	exit3 := exec.Command("sh", "-c", "exit 3").Run()
	calls := 0
	r := &Rex{Getenv: envOf(nil), Run: func(context.Context, string, ...string) ([]byte, error) {
		calls++
		if calls == 1 {
			return []byte(`{"window_id":"window:new"}`), nil
		}
		return []byte(`Error: window target "window:new" not found`), exit3
	}}
	id, err := r.OpenTab(context.Background(), sampleTab)
	if id != "window:new" || !errors.Is(err, ErrNotFocused) {
		t.Errorf("id, err = %q, %v; want the id and ErrNotFocused", id, err)
	}
}

func TestRexOpenTabOutsideRex(t *testing.T) {
	// Started outside Rex (`terminal: rex`): no -s, the CLI picks the session;
	// no title or dir means neither flag.
	rec := &recorder{out: []string{"not json"}}
	r := &Rex{Run: rec.run, Getenv: envOf(nil)}
	id, err := r.OpenTab(context.Background(), Tab{Command: []string{"bash"}})
	if err != nil || id != "" {
		t.Fatalf("id=%q err=%v; want no id, no error", id, err)
	}
	// Without an id or a label there is nothing to focus.
	if want := [][]string{{"rex", "window", "new", "--json", "--", "bash"}}; !reflect.DeepEqual(rec.calls, want) {
		t.Errorf("calls = %q\nwant    %q", rec.calls, want)
	}
}

func TestRexBinaryFromRexBinDir(t *testing.T) {
	rec := &recorder{}
	r := &Rex{Run: rec.run, Getenv: envOf(map[string]string{"REX_BIN_DIR": "/opt/rex/bin"})}
	_, _ = r.OpenTab(context.Background(), sampleTab)
	if rec.calls[0][0] != "/opt/rex/bin/rex" {
		t.Errorf("binary = %q, want /opt/rex/bin/rex", rec.calls[0][0])
	}
	r.Binary = "/custom/rex"
	_ = r.FocusTab(context.Background(), TabRef{ID: "w"})
	if last := rec.calls[len(rec.calls)-1]; last[0] != "/custom/rex" {
		t.Errorf("explicit Binary ignored: %q", last[0])
	}
}

func TestRexOpenTabError(t *testing.T) {
	r := &Rex{Getenv: envOf(nil), Run: func(context.Context, string, ...string) ([]byte, error) {
		return []byte("Error: server could not be reached"), errors.New("exit status 4")
	}}
	_, err := r.OpenTab(context.Background(), sampleTab)
	if err == nil || !strings.Contains(err.Error(), "could not be reached") || !strings.Contains(err.Error(), "widget") {
		t.Errorf("err = %v", err)
	}
}

func TestRexFocusTab(t *testing.T) {
	rec := &recorder{}
	r := &Rex{Run: rec.run, Getenv: envOf(map[string]string{"REX_SESSION": "session:self", "REX_BLOCK": "block:self"})}
	if err := r.FocusTab(context.Background(), TabRef{ID: "window:abc", Title: "widget"}); err != nil {
		t.Fatal(err)
	}
	if err := r.FocusTab(context.Background(), TabRef{Title: "widget"}); err != nil {
		t.Fatal(err)
	}
	want := [][]string{
		{"rex", "window", "focus", "-s", "session:self", "window:abc"},
		{"rex", "window", "focus", "-s", "session:self", "widget"},
	}
	if !reflect.DeepEqual(rec.calls, want) {
		t.Errorf("calls = %q\nwant    %q", rec.calls, want)
	}

	if err := r.FocusTab(context.Background(), TabRef{}); !errors.Is(err, ErrTabNotFound) {
		t.Errorf("empty ref: err = %v, want ErrTabNotFound", err)
	}
	if len(rec.calls) != 2 {
		t.Errorf("empty ref must not shell out: %q", rec.calls[2:])
	}
}

func TestRexFocusTabNotFound(t *testing.T) {
	// rex exits 3 when the target window no longer exists.
	exit3 := exec.Command("sh", "-c", "exit 3").Run()
	r := &Rex{Getenv: envOf(nil), Run: func(context.Context, string, ...string) ([]byte, error) {
		return []byte(`Error: window target "window:gone" not found`), exit3
	}}
	err := r.FocusTab(context.Background(), TabRef{ID: "window:gone", Title: "widget"})
	if !errors.Is(err, ErrTabNotFound) {
		t.Errorf("err = %v, want ErrTabNotFound", err)
	}

	other := exec.Command("sh", "-c", "exit 4").Run()
	r.Run = func(context.Context, string, ...string) ([]byte, error) { return nil, other }
	err = r.FocusTab(context.Background(), TabRef{ID: "window:x"})
	if err == nil || errors.Is(err, ErrTabNotFound) {
		t.Errorf("exit 4: err = %v, want a plain failure", err)
	}
}

func TestRexNeverPassesBlockAsSession(t *testing.T) {
	// REX_BLOCK alone (the usual case inside Rex) and a block-valued
	// REX_SESSION must both leave -s out for OpenTab and FocusTab.
	for name, env := range map[string]map[string]string{
		"block only":       {"REX_BLOCK": "block:01a1"},
		"block as session": {"REX_BLOCK": "block:01a1", "REX_SESSION": "block:01a1"},
	} {
		t.Run(name, func(t *testing.T) {
			rec := &recorder{}
			r := &Rex{Run: rec.run, Getenv: envOf(env)}
			if _, err := r.OpenTab(context.Background(), sampleTab); err != nil {
				t.Fatal(err)
			}
			if err := r.FocusTab(context.Background(), TabRef{ID: "window:abc"}); err != nil {
				t.Fatal(err)
			}
			// window new, its focus, and the explicit focus.
			if len(rec.calls) != 3 {
				t.Fatalf("calls = %q", rec.calls)
			}
			for _, c := range rec.calls {
				for i, a := range c {
					if a == "-s" || strings.HasPrefix(a, "block:") && !(i > 0 && c[i-1] == "--") {
						t.Errorf("block passed as session target: %q", c)
					}
				}
			}
		})
	}
}

func TestRexStripsBlockFromChildEnv(t *testing.T) {
	// The CLI reads REX_SESSION/REX_BLOCK itself when -s is absent, so a
	// block ID there must not reach it: the call runs under `env -u`.
	cases := map[string]struct {
		env  map[string]string
		want []string
	}{
		"block only":       {map[string]string{"REX_BLOCK": "block:01a1"}, []string{"env", "-u", "REX_BLOCK", "rex", "window", "new", "--json", "--", "bash"}},
		"block as session": {map[string]string{"REX_BLOCK": "block:01a1", "REX_SESSION": "block:01a1"}, []string{"env", "-u", "REX_SESSION", "-u", "REX_BLOCK", "rex", "window", "new", "--json", "--", "bash"}},
		"real session":     {map[string]string{"REX_BLOCK": "block:01a1", "REX_SESSION": "session:s"}, []string{"rex", "window", "new", "-s", "session:s", "--json", "--", "bash"}},
		"no rex env":       {nil, []string{"rex", "window", "new", "--json", "--", "bash"}},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			rec := &recorder{}
			r := &Rex{Run: rec.run, Getenv: envOf(c.env)}
			if _, err := r.OpenTab(context.Background(), Tab{Command: []string{"bash"}}); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(rec.calls[0], c.want) {
				t.Errorf("argv = %q\nwant   %q", rec.calls[0], c.want)
			}
		})
	}
}

func TestRexOpenTabErrorNamesCommand(t *testing.T) {
	r := &Rex{Getenv: envOf(map[string]string{"REX_SESSION": "block:x"}), Run: func(context.Context, string, ...string) ([]byte, error) {
		return []byte("Error: session target not found"), errors.New("exit status 3")
	}}
	_, err := r.OpenTab(context.Background(), sampleTab)
	if err == nil || !strings.Contains(err.Error(), "ran: env -u REX_SESSION rex window new") {
		t.Errorf("err = %v; want it to report the rex command run", err)
	}
}
