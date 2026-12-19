package terminal

import (
	"context"
	"errors"
	"os/exec"
	"reflect"
	"strings"
	"testing"
)

// sampleRexTab is sampleTab opened as a Rex window rather than the default panel.
var sampleRexTab = func() Tab { t := sampleTab; t.Placement = PlacementTab; return t }()

func TestRexOpenTab(t *testing.T) {
	rec := &recorder{out: []string{`{"window_id":"window:01a10dd6-ce31-760a-a9e5-c273c73fdd7e","block_ids":["block:01a1"]}` + "\n"}}
	r := &Rex{Run: rec.run, Getenv: envOf(map[string]string{"REX_SESSION": "session:01a1-self", "REX_BLOCK": "block:01a1-blk"})}
	id, err := r.OpenTab(context.Background(), sampleRexTab)
	if err != nil || id != "window:01a10dd6-ce31-760a-a9e5-c273c73fdd7e" {
		t.Fatalf("id=%q err=%v", id, err)
	}
	// The new window is then focused by the id rex printed.
	want := [][]string{
		append([]string{"rex", "window", "new", "-s", "session:01a1-self", "--cwd", "/ws/widget", "--json", "widget", "--"}, sampleRexTab.Command...),
		{"rex", "window", "focus", "-s", "session:01a1-self", "window:01a10dd6-ce31-760a-a9e5-c273c73fdd7e"},
	}
	if !reflect.DeepEqual(rec.calls, want) {
		t.Errorf("calls = %q\nwant    %q", rec.calls, want)
	}
}

func TestRexOpenTabFocusesByLabelWithoutID(t *testing.T) {
	rec := &recorder{out: []string{"not json"}}
	r := &Rex{Run: rec.run, Getenv: envOf(nil)}
	if _, err := r.OpenTab(context.Background(), sampleRexTab); err != nil {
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
	id, err := r.OpenTab(context.Background(), sampleRexTab)
	if id != "window:new" || !errors.Is(err, ErrNotFocused) {
		t.Errorf("id, err = %q, %v; want the id and ErrNotFocused", id, err)
	}
}

func TestRexOpenTabOutsideRex(t *testing.T) {
	// Started outside Rex (`terminal: rex`): no -s, the CLI picks the session;
	// no title or dir means neither flag.
	// A panel has no anchor block either, so it splits the focused one.
	rec := &recorder{out: []string{"not json"}}
	r := &Rex{Run: rec.run, Getenv: envOf(nil)}
	if _, err := r.OpenTab(context.Background(), Tab{Command: []string{"bash"}}); err != nil {
		t.Fatal(err)
	}
	if want := [][]string{{"rex", "split", "--split", "right", "--json", "--", "bash"}}; !reflect.DeepEqual(rec.calls, want) {
		t.Errorf("panel calls = %q\nwant    %q", rec.calls, want)
	}

	rec = &recorder{out: []string{"not json"}}
	r.Run = rec.run
	id, err := r.OpenTab(context.Background(), Tab{Command: []string{"bash"}, Placement: PlacementTab})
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
	_, err := r.OpenTab(context.Background(), sampleRexTab)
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
	// REX_SESSION must both leave -s out for OpenTab and FocusTab, for tabs
	// and panels alike. A panel passes the block only as its -b anchor.
	for name, env := range map[string]map[string]string{
		"block only":       {"REX_BLOCK": "block:01a1"},
		"block as session": {"REX_BLOCK": "block:01a1", "REX_SESSION": "block:01a1"},
	} {
		for _, placement := range []Placement{PlacementTab, PlacementPanel} {
			t.Run(name+"/"+string(placement), func(t *testing.T) {
				rec := &recorder{}
				r := &Rex{Run: rec.run, Getenv: envOf(env)}
				tab := sampleTab
				tab.Placement = placement
				if _, err := r.OpenTab(context.Background(), tab); err != nil {
					t.Fatal(err)
				}
				if err := r.FocusTab(context.Background(), TabRef{ID: "window:abc"}); err != nil {
					t.Fatal(err)
				}
				// open, its focus, and the explicit focus.
				if len(rec.calls) != 3 {
					t.Fatalf("calls = %q", rec.calls)
				}
				for _, c := range rec.calls {
					for i, a := range c {
						if a == "-s" || strings.HasPrefix(a, "block:") && !(i > 0 && (c[i-1] == "--" || c[i-1] == "-b")) {
							t.Errorf("block passed as session target: %q", c)
						}
					}
				}
			})
		}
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
			if _, err := r.OpenTab(context.Background(), Tab{Command: []string{"bash"}, Placement: PlacementTab}); err != nil {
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
	_, err := r.OpenTab(context.Background(), sampleRexTab)
	if err == nil || !strings.Contains(err.Error(), "ran: env -u REX_SESSION rex window new") {
		t.Errorf("err = %v; want it to report the rex command run", err)
	}
}

func TestRexOpenPanel(t *testing.T) {
	// The default placement in Rex: split orch's own block, to the right.
	for _, placement := range []Placement{PlacementDefault, PlacementPanel} {
		rec := &recorder{out: []string{`{"anchor_block_id":"block:01a1-blk","block_ids":["block:01a1-new"],"split_ids":["split:01a1"],"revision":2}` + "\n"}}
		r := &Rex{Run: rec.run, Getenv: envOf(map[string]string{"REX_SESSION": "session:01a1-self", "REX_BLOCK": "block:01a1-blk"})}
		tab := sampleTab
		tab.Placement = placement
		id, err := r.OpenTab(context.Background(), tab)
		if err != nil || id != "block:01a1-new" {
			t.Fatalf("%q: id=%q err=%v", placement, id, err)
		}
		// The new block is then focused by the id rex printed.
		want := [][]string{
			append([]string{"rex", "split", "-s", "session:01a1-self", "-b", "block:01a1-blk", "--split", "right",
				"--cwd", "/ws/widget", "--label", "widget", "--json", "--"}, sampleTab.Command...),
			{"rex", "block", "focus", "-s", "session:01a1-self", "block:01a1-new"},
		}
		if !reflect.DeepEqual(rec.calls, want) {
			t.Errorf("%q: calls = %q\nwant    %q", placement, rec.calls, want)
		}
	}
}

func TestRexOpenPanelAnchorsOnBlockSession(t *testing.T) {
	// A block ID in REX_SESSION is no session, but it is a usable anchor; it
	// is stripped from the child's environment as for tabs.
	rec := &recorder{out: []string{`{"block_ids":["block:new"]}`}}
	r := &Rex{Run: rec.run, Getenv: envOf(map[string]string{"REX_SESSION": "block:01a1"})}
	if _, err := r.OpenTab(context.Background(), Tab{Command: []string{"bash"}}); err != nil {
		t.Fatal(err)
	}
	want := [][]string{
		{"env", "-u", "REX_SESSION", "rex", "split", "-b", "block:01a1", "--split", "right", "--json", "--", "bash"},
		{"env", "-u", "REX_SESSION", "rex", "block", "focus", "block:new"},
	}
	if !reflect.DeepEqual(rec.calls, want) {
		t.Errorf("calls = %q\nwant    %q", rec.calls, want)
	}
}

func TestRexOpenPanelFocusesByLabelWithoutID(t *testing.T) {
	// No id: the label is tried as a window, then as the panel's block.
	exit3 := exec.Command("sh", "-c", "exit 3").Run()
	var calls [][]string
	r := &Rex{Getenv: envOf(nil), Run: func(_ context.Context, name string, args ...string) ([]byte, error) {
		calls = append(calls, append([]string{name}, args...))
		if len(calls) == 2 {
			return []byte(`Error: window target "widget" not found`), exit3
		}
		return []byte("not json"), nil
	}}
	id, err := r.OpenTab(context.Background(), sampleTab)
	if err != nil || id != "" {
		t.Fatalf("id=%q err=%v", id, err)
	}
	want := [][]string{{"rex", "window", "focus", "widget"}, {"rex", "block", "focus", "widget"}}
	if len(calls) != 3 || !reflect.DeepEqual(calls[1:], want) {
		t.Errorf("calls = %q, want focus by label as window then block", calls)
	}
}

func TestRexOpenPanelFocusFailureKeepsPanel(t *testing.T) {
	exit3 := exec.Command("sh", "-c", "exit 3").Run()
	calls := 0
	r := &Rex{Getenv: envOf(nil), Run: func(context.Context, string, ...string) ([]byte, error) {
		calls++
		if calls == 1 {
			return []byte(`{"block_ids":["block:new"]}`), nil
		}
		return []byte(`Error: block target "block:new" not found`), exit3
	}}
	id, err := r.OpenTab(context.Background(), sampleTab)
	if id != "block:new" || !errors.Is(err, ErrNotFocused) || !errors.Is(err, ErrTabNotFound) {
		t.Errorf("id, err = %q, %v; want the id and ErrNotFocused", id, err)
	}
}

func TestRexOpenPanelErrorNamesCommand(t *testing.T) {
	r := &Rex{Getenv: envOf(map[string]string{"REX_BLOCK": "block:x"}), Run: func(context.Context, string, ...string) ([]byte, error) {
		return []byte("Error: block target not found"), errors.New("exit status 3")
	}}
	_, err := r.OpenTab(context.Background(), sampleTab)
	if err == nil || !strings.Contains(err.Error(), `open panel "widget"`) || !strings.Contains(err.Error(), "ran: env -u REX_BLOCK rex split -b block:x") {
		t.Errorf("err = %v; want it to report the rex command run", err)
	}
}

func TestRexFocusPanel(t *testing.T) {
	rec := &recorder{}
	r := &Rex{Run: rec.run, Getenv: envOf(map[string]string{"REX_SESSION": "session:self"})}
	if err := r.FocusTab(context.Background(), TabRef{ID: "block:abc", Title: "widget"}); err != nil {
		t.Fatal(err)
	}
	if want := [][]string{{"rex", "block", "focus", "-s", "session:self", "block:abc"}}; !reflect.DeepEqual(rec.calls, want) {
		t.Errorf("calls = %q\nwant    %q", rec.calls, want)
	}

	// A closed panel is tab-not-found, like a closed window.
	exit3 := exec.Command("sh", "-c", "exit 3").Run()
	r.Run = func(context.Context, string, ...string) ([]byte, error) { return nil, exit3 }
	if err := r.FocusTab(context.Background(), TabRef{ID: "block:gone"}); !errors.Is(err, ErrTabNotFound) {
		t.Errorf("err = %v, want ErrTabNotFound", err)
	}
}
