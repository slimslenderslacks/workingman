package runner

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/slimslenderslacks/work/internal/agent"
	"github.com/slimslenderslacks/work/internal/audit"
	"github.com/slimslenderslacks/work/internal/llmproxy"
	"github.com/slimslenderslacks/work/internal/sbx"
	"github.com/slimslenderslacks/work/internal/workspace"
)

var testProxyKey = []byte("0123456789abcdef0123456789abcdef")

func testProxy() LLMProxyConfig {
	return LLMProxyConfig{Listen: "127.0.0.1:7079", Key: testProxyKey}
}

// recordAudit is an audit log whose lines the test can read: each line
// without its timestamp, keys and values separated by spaces.
type recordAudit struct{ buf bytes.Buffer }

func (a *recordAudit) logger() *audit.Logger { return audit.New(&a.buf) }

func (a *recordAudit) lines() []string {
	var out []string
	for _, l := range strings.Split(strings.TrimSpace(a.buf.String()), "\n") {
		if _, rest, ok := strings.Cut(l, " "); ok {
			out = append(out, strings.ReplaceAll(rest, "=", " "))
		}
	}
	return out
}

// probeStub returns a llmProxyProbe seam answering p and recording calls.
func probeStub(p sbx.LLMProxyProbe, calls *[]string) func(context.Context, sbx.RunFunc, string, string, string) sbx.LLMProxyProbe {
	return func(_ context.Context, _ sbx.RunFunc, _, sandbox, url string) sbx.LLMProxyProbe {
		*calls = append(*calls, sandbox+" "+url)
		return p
	}
}

// The ACP path: --llm-proxy-url carries the sandbox's own URL, which is the
// only difference in the argv; with the proxy off the argv is unchanged.
func TestACPLaunchForwardsLLMProxyURL(t *testing.T) {
	for _, kind := range []agent.Kind{agent.TaskAgent, agent.CommitAgent, agent.PlanningAgent} {
		t.Run(kind.String(), func(t *testing.T) {
			orchDir := t.TempDir()
			projectPath := filepath.Join(orchDir, "project.yaml")
			if err := os.WriteFile(projectPath, nil, 0o644); err != nil {
				t.Fatal(err)
			}
			plan := Plan{Kind: kind, Branch: "feat-x", ProjectPath: projectPath, TaskName: "first"}
			if kind != agent.PlanningAgent {
				plan.TaskPath = filepath.Join(orchDir, "tasks", "first.yaml")
			}
			wsRoot, sessionsRoot := t.TempDir(), t.TempDir()
			launch := func(p LLMProxyConfig) []string {
				t.Helper()
				acp := &fakeLauncher{}
				r := &Runner{Workspaces: workspace.NewStub(wsRoot), Launcher: &fakeLauncher{}, AcpLauncher: acp,
					Kit: "kit-ref", SessionsRoot: sessionsRoot, LLMProxy: p}
				if _, err := r.Start(context.Background(), plan); err != nil {
					t.Fatal(err)
				}
				return acp.last.Command
			}
			off := launch(LLMProxyConfig{})
			if hasFlag(off, "--llm-proxy-url") || hasFlag(off, "--llm-proxy-fallback") {
				t.Errorf("proxy flags with the proxy off: %v", off)
			}
			on := launch(testProxy())
			sandbox := argValue(on, "--sandbox")
			want, _ := llmproxy.SandboxBaseURL("127.0.0.1:7079", testProxyKey, sandbox)
			if got := argValue(on, "--llm-proxy-url"); got != want || !strings.HasPrefix(got, "http://host.docker.internal:7079/s/"+sandbox+"/") {
				t.Errorf("--llm-proxy-url = %q, want %q", got, want)
			}
			if got := withoutFlag(on, "--llm-proxy-url"); !reflect.DeepEqual(got, off) {
				t.Errorf("argv differs beyond --llm-proxy-url:\n on  %v\n off %v", on, off)
			}
			p := testProxy()
			p.Fallback = sbx.LLMProxyFallbackFail
			if got := argValue(launch(p), "--llm-proxy-fallback"); got != "fail" {
				t.Errorf("--llm-proxy-fallback = %q", got)
			}
		})
	}
}

// The legacy terminal tab: SandboxSpec carries the URL (its port is allowed),
// and the tab's `sbx exec -it` gets ANTHROPIC_BASE_URL and the claude env
// once the proxy answers; a proxy that does not answer leaves the tab as it
// was (no LLM env) and is audited.
func TestLegacyTabLLMProxy(t *testing.T) {
	for _, tc := range []struct {
		name   string
		proxy  bool
		probe  sbx.LLMProxyProbe
		wantOn bool
	}{
		{name: "off"},
		{name: "answers", proxy: true, probe: sbx.LLMProxyProbe{OK: true}, wantOn: true},
		{name: "down", proxy: true, probe: sbx.LLMProxyProbe{Reason: "curl exit 7"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var specs []SandboxSpec
			var probes []string
			launcher := &fakeLauncher{}
			aud := &recordAudit{}
			r := &Runner{
				Launcher: launcher,
				Audit:    aud.logger(),
				Command:  func(agent.Kind, string) []string { return []string{"claude", "hi"} },
				Sandbox: func(_ context.Context, s SandboxSpec) error {
					specs = append(specs, s)
					return nil
				},
				llmProxyProbe: probeStub(tc.probe, &probes),
			}
			if tc.proxy {
				r.LLMProxy = testProxy()
			}
			projectPath := filepath.Join(t.TempDir(), "project.yaml")
			if err := os.WriteFile(projectPath, nil, 0o644); err != nil {
				t.Fatal(err)
			}
			workingDir := t.TempDir()
			if _, err := r.Start(context.Background(), Plan{Kind: agent.ReviewAgent, WorkingDir: workingDir, ProjectPath: projectPath, Branch: "b"}); err != nil {
				t.Fatal(err)
			}
			if len(specs) != 1 {
				t.Fatalf("specs = %v", specs)
			}
			name := specs[0].Name
			wantURL := ""
			if tc.proxy {
				wantURL, _ = llmproxy.SandboxBaseURL("127.0.0.1:7079", testProxyKey, name)
			}
			if specs[0].LLMProxyURL != wantURL {
				t.Errorf("spec.LLMProxyURL = %q, want %q", specs[0].LLMProxyURL, wantURL)
			}
			cmd := launcher.last.Command
			wantCmd := []string{"sbx", "exec", "-it", "-w", workingDir}
			if tc.wantOn {
				wantCmd = append(wantCmd, "-e", "ANTHROPIC_BASE_URL="+wantURL)
				for _, kv := range sbx.ClaudeEnv {
					wantCmd = append(wantCmd, "-e", kv)
				}
			}
			wantCmd = append(wantCmd, name, "claude", "hi")
			if !reflect.DeepEqual(cmd, wantCmd) {
				t.Errorf("command = %v\nwant      %v", cmd, wantCmd)
			}
			if tc.proxy != (len(probes) == 1) {
				t.Errorf("probes = %v", probes)
			}
			bypassed := slices.ContainsFunc(aud.lines(), func(l string) bool { return strings.HasPrefix(l, "llm_proxy_bypassed") })
			if bypassed != (tc.proxy && !tc.wantOn) {
				t.Errorf("audit = %v", aud.lines())
			}
		})
	}
}

// DefaultSandboxCreator allows the proxy's port after the gateway's rules,
// on create and on reuse.
func TestDefaultSandboxCreatorAllowsLLMProxy(t *testing.T) {
	for _, tc := range []struct{ name, ls, want string }{
		{name: "create", ls: `{"sandboxes":[]}`, want: "sbx ls --json\nsbx create claude --name task-x /ws\n"},
		{name: "reuse", ls: `{"sandboxes":[{"name":"task-x","workspaces":["/ws"]}]}`, want: "sbx ls --json\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logPath := filepath.Join(t.TempDir(), "sbx.log")
			bin := t.TempDir()
			script := "#!/bin/sh\necho \"sbx $*\" >> '" + logPath + "'\n[ \"$1\" = ls ] && echo '" + tc.ls + "'\nexit 0\n"
			if err := os.WriteFile(filepath.Join(bin, "sbx"), []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("HOME", t.TempDir())
			url, _ := llmproxy.SandboxBaseURL("127.0.0.1:7079", testProxyKey, "task-x")
			if err := DefaultSandboxCreator(context.Background(), SandboxSpec{Name: "task-x", Workspaces: []string{"/ws"}, LLMProxyURL: url}); err != nil {
				t.Fatal(err)
			}
			data, _ := os.ReadFile(logPath)
			want := tc.want +
				"sbx policy allow network --sandbox task-x host.docker.internal:7079\n" +
				"sbx policy allow network --sandbox task-x localhost:7079\n"
			if string(data) != want {
				t.Errorf("sbx calls =\n%s\nwant\n%s", data, want)
			}
		})
	}
}

// `:session`: the sandbox is created pointing at the proxy, the proxy's port
// is allowed, and the tab attaches with the proxy URL when it answers, or the
// gateway URL (audited as llm_proxy_bypassed) when it does not.
func TestLaunchInteractiveSessionLLMProxy(t *testing.T) {
	const globalSecret = `{"custom_secrets":[{"scope":"global","targets":["llm.es.atko.services"]}]}`
	for _, tc := range []struct {
		name     string
		probe    sbx.LLMProxyProbe
		secrets  string
		fallback string
		wantRun  string // ANTHROPIC_BASE_URL on `sbx run`: "proxy", "gateway" or ""
		wantErr  string
	}{
		{name: "answers", probe: sbx.LLMProxyProbe{OK: true}, secrets: globalSecret, wantRun: "proxy"},
		{name: "down, gateway", probe: sbx.LLMProxyProbe{Reason: "curl exit 7"}, secrets: globalSecret, wantRun: "gateway"},
		{name: "down, no secret", probe: sbx.LLMProxyProbe{Reason: "curl exit 7"}, wantErr: "unreachable"},
		{name: "down, fallback=fail", probe: sbx.LLMProxyProbe{Reason: "curl exit 7"}, secrets: globalSecret, fallback: "fail", wantErr: "unreachable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			launcher := &fakeLauncher{}
			fs := &fakeSbx{secrets: tc.secrets}
			aud := &recordAudit{}
			var probes []string
			p := testProxy()
			p.Fallback = tc.fallback
			r := &Runner{
				Launcher: launcher, Audit: aud.logger(), SbxPath: "/bin/sbx", Kit: "/kits/acp-kit",
				SessionsRoot: filepath.Join(t.TempDir(), "sessions"),
				LLMProxy:     p, sbxRun: fs.run, llmProxyProbe: probeStub(tc.probe, &probes),
			}
			_, err := r.LaunchInteractive(context.Background(), InteractiveSpec{
				SandboxName: "session-widget", Workspaces: []string{"/ws/widget"}, Cwd: "/ws/widget", Name: "session-widget",
			})
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			proxyURL, _ := llmproxy.SandboxBaseURL("127.0.0.1:7079", testProxyKey, "session-widget")
			if create := fs.find("create"); !slices.Contains(create, "ANTHROPIC_BASE_URL="+proxyURL) {
				t.Errorf("create = %v, want the proxy URL", create)
			}
			var pols []string
			for _, c := range fs.cmds {
				if len(c) > 1 && c[1] == "policy" {
					pols = append(pols, c[len(c)-1])
				}
			}
			if !reflect.DeepEqual(pols, []string{"host.docker.internal:7079", "localhost:7079"}) {
				t.Errorf("policies = %v", pols)
			}
			if len(probes) != 1 {
				t.Errorf("probes = %v", probes)
			}
			want := map[string]string{"proxy": "ANTHROPIC_BASE_URL=" + proxyURL, "gateway": sbx.GatewayBaseURLEnv}[tc.wantRun]
			run := launcher.last.Command
			if !slices.Contains(run, want) || strings.Count(strings.Join(run, " "), "ANTHROPIC_BASE_URL=") != 1 {
				t.Errorf("run = %v, want one %s", run, want)
			}
			bypassed := slices.ContainsFunc(aud.lines(), func(l string) bool { return strings.HasPrefix(l, "llm_proxy_bypassed") })
			if bypassed != (tc.wantRun == "gateway") {
				t.Errorf("audit = %v", aud.lines())
			}
		})
	}
}

// A sandbox name the proxy cannot carry is audited and launched without
// the proxy, never failed.
func TestLLMProxyURLBadNameBypasses(t *testing.T) {
	aud := &recordAudit{}
	r := &Runner{Audit: aud.logger(), LLMProxy: testProxy()}
	if u := r.llmProxyURL("bad/name"); u != "" {
		t.Errorf("url = %q", u)
	}
	if len(aud.lines()) != 1 || !strings.HasPrefix(aud.lines()[0], "llm_proxy_bypassed sandbox bad/name") {
		t.Errorf("audit = %v", aud.lines())
	}
	if u, err := (LLMProxyConfig{}).URLFor("x"); u != "" || err != nil {
		t.Errorf("disabled URLFor = %q, %v", u, err)
	}
}
