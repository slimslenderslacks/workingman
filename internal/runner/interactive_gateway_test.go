package runner

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/slimslenderslacks/work/internal/sbx"
)

// A laptop's secrets: an unrelated custom secret plus the llm.es.atko.services
// one, as `sbx secret ls --json` reports them.
const (
	secretsGlobalGateway = `{"secrets":[],"custom_secrets":[` +
		`{"scope":"global","targets":["example.com"]},` +
		`{"scope":"global","targets":["api.example.org","llm.es.atko.services"]}]}`
	secretsScopedGateway = `{"custom_secrets":[{"scope":"ix-widget","targets":["llm.es.atko.services"]}]}`
)

func gatewayRunner(t *testing.T, fs *fakeSbx) (*Runner, *fakeLauncher) {
	gwSrv, _ := newGatewayServer(t)
	l := &fakeLauncher{}
	return &Runner{
		Launcher:      l,
		SbxPath:       "sbx",
		Kit:           "/kits/acp-kit",
		SessionsRoot:  filepath.Join(t.TempDir(), "sessions"),
		MCPGatewayURL: gwSrv.URL,
		sbxRun:        fs.run,
	}, l
}

func hasArgPair(argv []string, flag, val string) bool {
	for i := 0; i+1 < len(argv); i++ {
		if argv[i] == flag && argv[i+1] == val {
			return true
		}
	}
	return false
}

// A concierge-style interactive sandbox (named harness, free-form model) gets
// the claude env and ANTHROPIC_BASE_URL on both create and run when sbx holds
// the gateway secret, and none of the gateway env without it.
func TestConciergeInteractiveGatewayEnv(t *testing.T) {
	for _, tc := range []struct {
		name    string
		secrets string
		want    bool
	}{
		{"global secret", secretsGlobalGateway, true},
		{"scoped secret", secretsScopedGateway, true},
		{"no secret", `{"custom_secrets":[{"scope":"global","targets":["example.com"]}]}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := &fakeSbx{secrets: tc.secrets}
			r, l := gatewayRunner(t, fs)
			_, err := r.LaunchInteractive(context.Background(), InteractiveSpec{
				SandboxName: "ix-widget", Workspaces: []string{"/ws/widget"}, Cwd: "/ws/widget",
				ClaudeSessionID: "abc", Name: "ix-widget", Harness: "claude-acp", Model: "opus",
			})
			if err != nil {
				t.Fatal(err)
			}
			run := innerCommand(l.last.Command)
			for name, argv := range map[string][]string{"create": fs.find("create"), "run": run} {
				if argv == nil {
					t.Fatalf("no %s command: %v", name, fs.cmds)
				}
				for _, kv := range sbx.ClaudeEnv {
					if !hasArgPair(argv, "-e", kv) {
						t.Errorf("%s lacks -e %s: %v", name, kv, argv)
					}
				}
				if got := hasArgPair(argv, "-e", sbx.GatewayBaseURLEnv); got != tc.want {
					t.Errorf("%s has ANTHROPIC_BASE_URL = %v, want %v: %v", name, got, tc.want, argv)
				}
			}
			if !reflect.DeepEqual(run[len(run)-2:], []string{"--model", "opus"}) {
				t.Errorf("run = %v, want --model opus", run)
			}
		})
	}
}

// When `sbx secret ls` fails the sandbox still opens, audited, without the
// gateway env.
func TestInteractiveGatewaySecretLookupFailure(t *testing.T) {
	fs := &fakeSbx{failSecrets: true}
	r, l := gatewayRunner(t, fs)
	if _, err := r.LaunchInteractive(context.Background(), InteractiveSpec{
		SandboxName: "ix-widget", Workspaces: []string{"/ws/widget"}, Cwd: "/ws/widget", Name: "ix-widget",
	}); err != nil {
		t.Fatal(err)
	}
	for name, argv := range map[string][]string{"create": fs.find("create"), "run": innerCommand(l.last.Command)} {
		if hasArgPair(argv, "-e", sbx.GatewayBaseURLEnv) {
			t.Errorf("%s has ANTHROPIC_BASE_URL despite the lookup failure: %v", name, argv)
		}
	}
}

// Recreating a sandbox (replace) deletes its sandbox-scoped secret, so the new
// sandbox must not be pointed at the gateway; a global secret survives.
func TestInteractiveReplaceDropsScopedGatewaySecret(t *testing.T) {
	for _, tc := range []struct {
		name, secrets string
		want          bool
	}{
		{"scoped only", secretsScopedGateway, false},
		{"global", secretsGlobalGateway, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := &fakeSbx{secrets: tc.secrets, ls: `[{"name":"ix-widget","workspaces":["/old"]}]`}
			r, l := gatewayRunner(t, fs)
			if _, err := r.LaunchInteractive(context.Background(), InteractiveSpec{
				SandboxName: "ix-widget", Workspaces: []string{"/ws/widget"}, Cwd: "/ws/widget", Name: "ix-widget",
			}); err != nil {
				t.Fatal(err)
			}
			if fs.find("rm") == nil {
				t.Fatalf("sandbox not recreated: %v", fs.cmds)
			}
			for name, argv := range map[string][]string{"create": fs.find("create"), "run": innerCommand(l.last.Command)} {
				if got := hasArgPair(argv, "-e", sbx.GatewayBaseURLEnv); got != tc.want {
					t.Errorf("%s has ANTHROPIC_BASE_URL = %v, want %v: %v", name, got, tc.want, argv)
				}
			}
		})
	}
}
