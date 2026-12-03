package sbx

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/slimslenderslacks/work/internal/policy"
)

func TestLLMProxyPolicyRules(t *testing.T) {
	for _, u := range []string{"http://host.docker.internal:7079/s/acp-x/tok", "http://127.0.0.1:7079"} {
		rules, err := LLMProxyPolicyRules(u)
		if err != nil {
			t.Fatal(err)
		}
		want := []policy.Rule{
			{Action: policy.ActionAllow, Kind: policy.KindNetwork, Resource: "host.docker.internal:7079"},
			{Action: policy.ActionAllow, Kind: policy.KindNetwork, Resource: "localhost:7079"},
		}
		if len(rules) != 2 || rules[0] != want[0] || rules[1] != want[1] {
			t.Errorf("%s: rules = %v", u, rules)
		}
	}
	if _, err := LLMProxyPolicyRules("http://host.docker.internal/s/x/secret-token"); err == nil || strings.Contains(err.Error(), "secret-token") {
		t.Errorf("no port: err = %v, want an error without the token", err)
	}
}

func TestRedactLLMProxyURL(t *testing.T) {
	for in, want := range map[string]string{
		"http://host.docker.internal:7079/s/acp-x/8whnrmbyCzO2Xy9bjLR7ok": "http://host.docker.internal:7079/s/acp-x/…",
		"http://host.docker.internal:7079/s/acp-x":                        "http://host.docker.internal:7079/s/acp-x",
		"https://llm.es.atko.services":                                    "https://llm.es.atko.services",
	} {
		if got := RedactLLMProxyURL(in); got != want {
			t.Errorf("RedactLLMProxyURL(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParseLLMProxyFallback(t *testing.T) {
	for in, want := range map[string]string{"": "gateway", "gateway": "gateway", "FAIL": "fail"} {
		if got, err := ParseLLMProxyFallback(in); err != nil || got != want {
			t.Errorf("%q: %q %v", in, got, err)
		}
	}
	if _, err := ParseLLMProxyFallback("direct"); err == nil {
		t.Error("direct accepted")
	}
}

func TestProbeLLMProxy(t *testing.T) {
	const u = "http://host.docker.internal:7079/s/acp-x/tok"
	for _, tc := range []struct {
		name, out string
		err       error
		ok, skip  bool
		reason    string
	}{
		{name: "ok", out: `{"ok":true,"upstream":"ok"}` + "\n200\ncurl=0\n", ok: true},
		{name: "bad token", out: `{"type":"error","error":{"type":"permission_error","message":"workingman llm-proxy: missing or invalid sandbox token"}}` + "\n403\ncurl=0\n", reason: "token rejected"},
		{name: "sbx policy", out: "Blocked by network policy: domain host.docker.internal\n403\ncurl=0\n", reason: "network policy"},
		{name: "refused", out: "curl: (7) Failed to connect to host.docker.internal port 7079\n000\ncurl=7\n", reason: "curl exit 7"},
		{name: "timeout", out: "curl: (28) Operation timed out\n000\ncurl=28\n", reason: "timed out"},
		{name: "no curl", out: "curl=missing\n", ok: true, skip: true},
		{name: "exec failed", err: errors.New("exit 1"), ok: true, skip: true, reason: "could not run"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var argv []string
			run := func(_ context.Context, name string, args ...string) ([]byte, error) {
				argv = append([]string{name}, args...)
				return []byte(tc.out), tc.err
			}
			got := ProbeLLMProxy(context.Background(), run, "sbx", "acp-x", u)
			if got.OK != tc.ok || got.Skipped != tc.skip || !strings.Contains(got.Reason, tc.reason) {
				t.Errorf("probe = %+v, want ok=%v skipped=%v reason~%q", got, tc.ok, tc.skip, tc.reason)
			}
			want := []string{"sbx", "exec", "acp-x", "--", "sh", "-c", LLMProxyProbeScript, "sh", u}
			if strings.Join(argv, "\x00") != strings.Join(want, "\x00") {
				t.Errorf("argv = %q", argv)
			}
		})
	}
}
