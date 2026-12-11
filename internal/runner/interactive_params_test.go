package runner

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func paramsRunner(t *testing.T, fs *fakeSbx, gwURL string, mod func(*Runner)) (*Runner, *fakeLauncher) {
	t.Helper()
	launcher := &fakeLauncher{}
	r := &Runner{
		Launcher:          launcher,
		SbxPath:           "/bin/sbx",
		Kit:               "/kits/acp-kit",
		Image:             "acp:1",
		SessionsRoot:      filepath.Join(t.TempDir(), "sessions"),
		MCPGatewayURL:     gwURL,
		SessionMCPServers: []string{"default-srv"},
		sbxRun:            fs.run,
	}
	if mod != nil {
		mod(r)
	}
	return r, launcher
}

func boolPtr(b bool) *bool { return &b }

// Custom StaticMCPs and DynamicMCPs reach the gateway request; the zero spec
// keeps the `:session` defaults (SessionMCPServers, dynamic).
func TestLaunchInteractiveGatewayParams(t *testing.T) {
	cases := []struct {
		name        string
		mod         func(*InteractiveSpec)
		static      func(*Runner)
		wantServers []string
		wantDynamic bool
	}{
		{"defaults", func(*InteractiveSpec) {}, nil, []string{"default-srv"}, true},
		{"custom", func(s *InteractiveSpec) { s.StaticMCPs = []string{"github", "slack"}; s.DynamicMCPs = boolPtr(false) }, nil, []string{"github", "slack"}, false},
		{"empty static overrides default", func(s *InteractiveSpec) { s.StaticMCPs = []string{} }, nil, []string{}, true},
		{"dynamic explicit on", func(s *InteractiveSpec) { s.DynamicMCPs = boolPtr(true) }, nil, []string{"default-srv"}, true},
		{"static gateway wins", func(s *InteractiveSpec) { s.DynamicMCPs = boolPtr(true) }, func(r *Runner) { r.MCPGatewayStatic = true }, []string{"default-srv"}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			gwSrv, bodies := newGatewayServer(t)
			r, _ := paramsRunner(t, &fakeSbx{}, gwSrv.URL, c.static)
			spec := InteractiveSpec{SandboxName: "ix-a", Workspaces: []string{"/ws"}, Cwd: "/ws", Name: "ix-a"}
			c.mod(&spec)
			if _, err := r.LaunchInteractive(context.Background(), spec); err != nil {
				t.Fatal(err)
			}
			if len(*bodies) != 1 {
				t.Fatalf("bodies = %v", *bodies)
			}
			b := (*bodies)[0]
			var servers []string
			for _, s := range b["servers"].([]any) {
				servers = append(servers, s.(string))
			}
			if servers == nil {
				servers = []string{}
			}
			dynamic, _ := b["dynamic"].(bool) // omitted when false
			if !reflect.DeepEqual(servers, c.wantServers) || dynamic != c.wantDynamic {
				t.Errorf("gateway request = %v, want servers %v dynamic %v", b, c.wantServers, c.wantDynamic)
			}
		})
	}
}

// --model is appended after the conversation id, only for a real model.
func TestLaunchInteractiveModelArgs(t *testing.T) {
	for _, c := range []struct {
		model  string
		resume bool
		want   []string
	}{
		{"", false, []string{"--session-id", "abc"}},
		{"default", false, []string{"--session-id", "abc"}},
		{"sonnet", false, []string{"--session-id", "abc", "--model", "sonnet"}},
		{"sonnet", true, []string{"--resume", "abc", "--model", "sonnet"}},
	} {
		gwSrv, _ := newGatewayServer(t)
		fs := &fakeSbx{resume: c.resume}
		if c.resume {
			// Only a reused sandbox is probed for a transcript.
			fs.ls = `[{"name":"ix-a","workspaces":["/ws"]}]`
		}
		r, launcher := paramsRunner(t, fs, gwSrv.URL, nil)
		if _, err := r.LaunchInteractive(context.Background(), InteractiveSpec{
			SandboxName: "ix-a", Workspaces: []string{"/ws"}, Cwd: "/ws", Name: "ix-a",
			ClaudeSessionID: "abc", Model: c.model,
		}); err != nil {
			t.Fatal(err)
		}
		cmd := innerCommand(launcher.last.Command)
		i := 0
		for i < len(cmd) && cmd[i] != "--" {
			i++
		}
		if got := cmd[i+1:]; !reflect.DeepEqual(got, c.want) {
			t.Errorf("model %q resume %v: agent args = %v, want %v", c.model, c.resume, got, c.want)
		}
	}
	// Model alone, no conversation id.
	if got := sessionAgentArgs("", true, "haiku"); !reflect.DeepEqual(got, []string{"--model", "haiku"}) {
		t.Errorf("model-only args = %v", got)
	}
}

// Harness selects kit and image; an unknown one fails before any sbx call.
func TestLaunchInteractiveHarness(t *testing.T) {
	gwSrv, _ := newGatewayServer(t)
	fs := &fakeSbx{}
	r, _ := paramsRunner(t, fs, gwSrv.URL, nil)
	if _, err := r.LaunchInteractive(context.Background(), InteractiveSpec{
		SandboxName: "ix-a", Workspaces: []string{"/ws"}, Cwd: "/ws", Name: "ix-a", Harness: "claude-acp",
	}); err != nil {
		t.Fatal(err)
	}
	if c := strings.Join(fs.find("create"), " "); !strings.Contains(c, "--kit /kits/acp-kit -t acp:1") {
		t.Errorf("create = %s", c)
	}

	fs2 := &fakeSbx{}
	r2, launcher := paramsRunner(t, fs2, gwSrv.URL, nil)
	_, err := r2.LaunchInteractive(context.Background(), InteractiveSpec{
		SandboxName: "ix-a", Workspaces: []string{"/ws"}, Cwd: "/ws", Name: "ix-a", Harness: "bogus",
	})
	if err == nil || !strings.Contains(err.Error(), "unknown harness") {
		t.Fatalf("err = %v", err)
	}
	if len(fs2.cmds) != 0 || launcher.last.Name != "" {
		t.Errorf("nothing should run for an unknown harness: %v", fs2.cmds)
	}
}

// NoRecreate turns a mount mismatch into a SandboxConflictError and removes
// nothing; without it the sandbox is recreated as before.
func TestLaunchInteractiveNoRecreate(t *testing.T) {
	ls := `[{"name":"ix-a","workspaces":["/old"]}]`
	spec := InteractiveSpec{SandboxName: "ix-a", Workspaces: []string{"/ws"}, Cwd: "/ws", Name: "ix-a"}

	gwSrv, _ := newGatewayServer(t)
	fs := &fakeSbx{ls: ls}
	r, launcher := paramsRunner(t, fs, gwSrv.URL, nil)
	spec.NoRecreate = true
	_, err := r.LaunchInteractive(context.Background(), spec)
	var conflict *SandboxConflictError
	if !errors.As(err, &conflict) || conflict.Name != "ix-a" || !reflect.DeepEqual(conflict.Existing, []string{"/old"}) {
		t.Fatalf("err = %v, want SandboxConflictError", err)
	}
	if fs.find("rm") != nil || fs.find("create") != nil || launcher.last.Name != "" {
		t.Errorf("conflict must change nothing: %v", fs.cmds)
	}

	fs = &fakeSbx{ls: ls}
	r, _ = paramsRunner(t, fs, gwSrv.URL, nil)
	spec.NoRecreate = false
	if _, err := r.LaunchInteractive(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	if fs.find("rm") == nil || fs.find("create") == nil {
		t.Errorf("default behaviour is remove and recreate: %v", fs.cmds)
	}
}
