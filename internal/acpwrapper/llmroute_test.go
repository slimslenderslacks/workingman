package acpwrapper

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/slimslenderslacks/work/internal/sbx"
)

const testProxyURL = "http://host.docker.internal:7079/s/acp-s/8whnrmbyCzO2Xy9bjLR7ok"

// stubProbe replaces probeLLMProxy for one test.
func stubProbe(t *testing.T, p sbx.LLMProxyProbe) *int {
	t.Helper()
	calls := 0
	old := probeLLMProxy
	probeLLMProxy = func(_ context.Context, _ sbx.RunFunc, _, sandbox, url string) sbx.LLMProxyProbe {
		calls++
		if sandbox != "acp-s" || url != testProxyURL {
			t.Errorf("probe(%q, %q)", sandbox, url)
		}
		return p
	}
	t.Cleanup(func() { probeLLMProxy = old })
	return &calls
}

// secretOut is an sbx.OutputFunc answering `sbx secret ls --json`, with or
// without a global secret for the gateway, or failing.
func secretOut(global bool, fail bool, calls *int) sbx.OutputFunc {
	return func(_ context.Context, _ string, args ...string) ([]byte, []byte, error) {
		*calls++
		if fail {
			return nil, []byte("boom"), errors.New("exit 1")
		}
		if global {
			return []byte(`{"custom_secrets":[{"scope":"global","targets":["llm.es.atko.services"]}]}`), nil, nil
		}
		return []byte(`{"custom_secrets":[]}`), nil, nil
	}
}

func TestResolveLLMRoute(t *testing.T) {
	for _, tc := range []struct {
		name                string
		proxy, fallbackFail bool
		probe               sbx.LLMProxyProbe
		secret, secretFail  bool
		wantRoute           string
		wantErr             string
		wantBypass          bool
		wantSecretLs        bool
	}{
		{name: "no proxy, gateway", secret: true, wantRoute: "gateway", wantSecretLs: true},
		{name: "no proxy, direct", wantRoute: "direct", wantSecretLs: true},
		{name: "no proxy, secret ls fails", secretFail: true, wantErr: "cannot tell whether sbx holds", wantSecretLs: true},
		{name: "proxy answers", proxy: true, probe: sbx.LLMProxyProbe{OK: true}, wantRoute: "proxy"},
		{name: "proxy probe skipped", proxy: true, probe: sbx.LLMProxyProbe{OK: true, Skipped: true, Reason: "no curl"}, wantRoute: "proxy"},
		{name: "proxy down, gateway fallback", proxy: true, probe: sbx.LLMProxyProbe{Reason: "curl exit 7"}, secret: true, wantRoute: "gateway", wantBypass: true, wantSecretLs: true},
		{name: "proxy down, no secret", proxy: true, probe: sbx.LLMProxyProbe{Reason: "curl exit 7"}, wantErr: "no sbx secret targeting llm.es.atko.services", wantBypass: true, wantSecretLs: true},
		{name: "proxy down, fallback=fail", proxy: true, fallbackFail: true, probe: sbx.LLMProxyProbe{Reason: "curl exit 7"}, secret: true, wantErr: "--llm-proxy-fallback=fail", wantBypass: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probes := stubProbe(t, tc.probe)
			c := Config{SessionID: "s", SandboxName: "acp-s", SbxPath: "sbx", LLMProxyFallback: sbx.LLMProxyFallbackGateway,
				sbxSleep: func(context.Context, time.Duration) error { return nil }}
			if tc.proxy {
				c.LLMProxyURL = testProxyURL
			}
			if tc.fallbackFail {
				c.LLMProxyFallback = sbx.LLMProxyFallbackFail
			}
			secretLs := 0
			err := c.resolveLLMRoute(context.Background(), (&fakeSbx{}).run, secretOut(tc.secret, tc.secretFail, &secretLs))
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				if strings.Contains(err.Error(), "8whnrmbyCzO2Xy9bjLR7ok") {
					t.Errorf("error leaks the token: %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if tc.wantErr == "" && c.llmRoute != tc.wantRoute {
				t.Errorf("route = %q, want %q", c.llmRoute, tc.wantRoute)
			}
			if (c.llmProxyBypassed != "") != tc.wantBypass {
				t.Errorf("bypassed = %q, want %v", c.llmProxyBypassed, tc.wantBypass)
			}
			if (secretLs > 0) != tc.wantSecretLs {
				t.Errorf("sbx secret ls calls = %d, want any: %v", secretLs, tc.wantSecretLs)
			}
			if want := 0; !tc.proxy && *probes != want {
				t.Errorf("probe ran without a proxy")
			}
			if c.useProxy != (c.llmRoute == "proxy" && tc.wantErr == "") {
				t.Errorf("useProxy = %v with route %q", c.useProxy, c.llmRoute)
			}
		})
	}
}

// The proxy route sets ANTHROPIC_BASE_URL to the per-sandbox URL, in the
// gateway URL's place; without a proxy, execArgs is unchanged (see
// TestExecArgsGatewayBaseURL).
func TestExecArgsProxyBaseURL(t *testing.T) {
	got := Config{SandboxName: "acp-s", LLMProxyURL: testProxyURL, useProxy: true, useGateway: true}.execArgs()
	want := append([]string{"exec", "-e", "ANTHROPIC_BASE_URL=" + testProxyURL}, claudeEnvArgs()[1:]...)
	want = append(want, "acp-s", "--", "claude-acp-client")
	if !reflect.DeepEqual(got, want) {
		t.Errorf("execArgs() = %v, want %v", got, want)
	}
	// Configured but bypassed: the gateway URL, as today.
	got = Config{SandboxName: "acp-s", LLMProxyURL: testProxyURL, useGateway: true}.execArgs()
	if !slices.Contains(got, "ANTHROPIC_BASE_URL=https://llm.es.atko.services") || slices.Contains(got, "ANTHROPIC_BASE_URL="+testProxyURL) {
		t.Errorf("bypassed execArgs() = %v", got)
	}
}

// The proxy's port is allowed after the MCP gateway's rules, on create and
// on reuse; without a proxy no rule is added.
func TestEnsureSandboxLLMProxyPolicy(t *testing.T) {
	rules := [][]string{
		{"sbx", "policy", "allow", "network", "--sandbox", "acp-s", "host.docker.internal:7079"},
		{"sbx", "policy", "allow", "network", "--sandbox", "acp-s", "localhost:7079"},
	}
	for _, tc := range []struct {
		name, ls string
		proxy    bool
		want     [][]string
	}{
		{name: "create", ls: `{"sandboxes":[]}`, proxy: true, want: append([][]string{{"sbx", "create", "claude", "--name", "acp-s", "--kit", "/kits/acp", "/repo"}}, rules...)},
		{name: "reuse", ls: `[{"name":"acp-s","workspaces":["/repo"]}]`, proxy: true, want: rules},
		{name: "create without proxy", ls: `{"sandboxes":[]}`, want: [][]string{{"sbx", "create", "claude", "--name", "acp-s", "--kit", "/kits/acp", "/repo"}}},
		{name: "reuse without proxy", ls: `[{"name":"acp-s","workspaces":["/repo"]}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeSbx{lsOutput: tc.ls}
			c := Config{SessionID: "s", SandboxName: "acp-s", KitPath: "/kits/acp", SbxPath: "sbx", Workspaces: []string{"/repo"}}
			if tc.proxy {
				c.LLMProxyURL = testProxyURL
			}
			if _, err := ensureSandbox(context.Background(), f.run, c); err != nil {
				t.Fatal(err)
			}
			got := f.calls[1:] // after `sbx ls`
			if len(got) != len(tc.want) || (len(got) > 0 && !reflect.DeepEqual(got, tc.want)) {
				t.Errorf("calls = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestNormalizeLLMProxy(t *testing.T) {
	base := func() Config {
		return Config{SessionID: "s", KitPath: "/k", Workspaces: []string{t.TempDir()}, SessionsRoot: t.TempDir()}
	}
	c := base()
	if err := c.normalize(); err != nil || c.LLMProxyFallback != "gateway" {
		t.Fatalf("default fallback = %q, %v", c.LLMProxyFallback, err)
	}
	c = base()
	c.LLMProxyFallback = "sometimes"
	if err := c.normalize(); err == nil {
		t.Error("bad fallback accepted")
	}
	c = base()
	c.LLMProxyURL = "http://host.docker.internal/s/acp-s/tok"
	if err := c.normalize(); err == nil || strings.Contains(err.Error(), "tok") {
		t.Errorf("url without port: %v", err)
	}
}

// The proxy route skips the TLS probe (plain HTTP, already probed); a
// bypassed proxy probes the gateway as before and says so in the hint.
func TestLLMTLSPreflightProxyRoute(t *testing.T) {
	f := &fakeSbx{}
	if err := llmTLSPreflight(context.Background(), f.run, Config{SessionID: "s", SandboxName: "acp-s", LLMProxyURL: testProxyURL, useProxy: true}); err != nil || len(f.calls) != 0 {
		t.Fatalf("proxy route: err %v, calls %v", err, f.calls)
	}
	run := func(_ context.Context, name string, args ...string) ([]byte, error) {
		if args[len(args)-1] != "https://llm.es.atko.services" {
			t.Errorf("probed %v", args)
		}
		return []byte("curl: (60) self-signed\ncurl=60\n"), nil
	}
	err := llmTLSPreflight(context.Background(), run, Config{SessionID: "s", SandboxName: "acp-s", LLMProxyURL: testProxyURL, useGateway: true, llmProxyBypassed: "curl exit 7"})
	if err == nil || !strings.Contains(err.Error(), "LLM proxy was bypassed: curl exit 7") {
		t.Fatalf("err = %v", err)
	}
	if u := (Config{LLMProxyURL: testProxyURL, useProxy: true}).llmURL(); strings.Contains(u, "8whnrmby") {
		t.Errorf("llmURL leaks the token: %s", u)
	}
}

func TestSessionRecordLLMRoute(t *testing.T) {
	c := Config{SessionID: "s", llmRoute: "gateway", llmProxyBypassed: "curl exit 7"}
	rec := c.sessionRecord("running", time.Time{}, time.Time{})
	if rec.LLMRoute != "gateway" || rec.LLMProxyBypassed != "curl exit 7" {
		t.Errorf("record = %+v", rec)
	}
}
