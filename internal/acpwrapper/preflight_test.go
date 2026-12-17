package acpwrapper

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/slimslenderslacks/work/internal/gitsign"
	"github.com/slimslenderslacks/work/internal/lifecycle"
	"github.com/slimslenderslacks/work/internal/sbx"
)

// checksSbx scripts the sbx calls of preflight: `sbx secret ls`, and the
// one batched exec of the in-sandbox checks, answered per check.
type checksSbx struct {
	secrets  string   // `sbx secret ls --json`; "" no secrets
	failExec bool     // the batched exec cannot run at all
	llm, git string   // the TLS probes' output
	noKey    bool     // ssh-add -L: the forwarded agent holds no key
	agent    string   // ssh-add -L output when it holds keys; "" both test keys
	install  []string // the signing include install exec, if any
	mu       sync.Mutex
	cmds     []string
}

func (f *checksSbx) record(args []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cmds = append(f.cmds, lifecycle.CommandName("sbx", args))
}

func (f *checksSbx) out(_ context.Context, _ string, args ...string) ([]byte, []byte, error) {
	f.record(args)
	if args[0] == "secret" {
		if f.secrets == "" {
			return []byte(`{"custom_secrets":[]}`), nil, nil
		}
		return []byte(f.secrets), nil, nil
	}
	return []byte(`{"sandboxes":[]}`), nil, nil
}

func (f *checksSbx) run(_ context.Context, _ string, args ...string) ([]byte, error) {
	f.record(args)
	if out, ok := sbx.FakeSteps(args, f.step); ok {
		if f.failExec {
			return []byte("sandbox not running"), errors.New("exit status 1")
		}
		return out, nil
	}
	// The one-by-one fallback.
	joined := strings.Join(args, " ")
	switch {
	case strings.Contains(joined, "curl"):
		return []byte(f.llm), nil
	case strings.Contains(joined, "ls-remote"):
		return []byte(f.git), nil
	case strings.HasSuffix(joined, "ssh-add -L"):
		if f.noKey {
			return []byte("The agent has no identities."), errors.New("exit status 1")
		}
		return []byte(f.agentKeys()), nil
	case strings.Contains(joined, "workingman/signing"):
		f.mu.Lock()
		f.install = append([]string(nil), args...)
		f.mu.Unlock()
	}
	return nil, nil
}

func (f *checksSbx) step(name, _, _ string) (string, int) {
	switch name {
	case checkLLMTLS:
		return f.llm, 0
	case checkGitTLS:
		return f.git, 0
	case checkSSHKey:
		if f.noKey {
			return "The agent has no identities.", 1
		}
		return f.agentKeys(), 0
	}
	return "", 0
}

func (f *checksSbx) agentKeys() string {
	if f.agent != "" {
		return f.agent
	}
	return testSigningKeyLine + "\n" + testAtkoKeyLine + "\n"
}

func newChecksSbx() *checksSbx {
	return &checksSbx{llm: "curl=0", git: "git=0"}
}

func (f *checksSbx) count(name string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.cmds {
		if c == name {
			n++
		}
	}
	return n
}

// The in-sandbox checks are one exec; a key leaves signing on.
func TestPreflightBatchesChecks(t *testing.T) {
	f := newChecksSbx()
	f.secrets = `{"custom_secrets":[{"scope":"global","targets":["` + gatewayHost + `"]}]}`
	c := Config{SandboxName: "acp-s", SbxPath: "sbx", SessionID: "s", Signing: gitsign.Single(testSigningKey)}
	tr, lines := testTrace("lc-1")
	got, err := preflight(lifecycle.With(context.Background(), tr), f.run, f.out, c)
	if err != nil {
		t.Fatal(err)
	}
	if !got.useGateway || !got.Signing.Enabled() || got.signingPreflightFailed {
		t.Errorf("config = %+v", got)
	}
	if n := f.count("sbx:exec"); n != 1 {
		t.Errorf("%d sbx exec calls, want 1: %v", n, f.cmds)
	}
	for _, want := range [][]string{
		{"event=cmd", "phase=sbx:secret:ls", "in=llm_secret_check"},
		{"event=phase", "phase=llm_secret_check", "outcome=ok"},
		{"event=cmd", "phase=sbx:exec", "in=sandbox_checks", "outcome=ok"},
		{"event=phase", "phase=sandbox_checks", "outcome=ok"},
		{"event=phase", "phase=gateway_ensure"},
		{"event=phase", "phase=gateway_sweep"},
	} {
		if !hasLine(*lines, want...) {
			t.Errorf("no line with %v in:\n%s", want, strings.Join(*lines, "\n"))
		}
	}
}

// Each check's failure is reported as before, in the old order.
func TestPreflightFailures(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*checksSbx)
		err   string
		check func(t *testing.T, c Config)
	}{
		{"llm cert", func(f *checksSbx) {
			f.llm = "curl: (60) SSL certificate problem: self-signed certificate in certificate chain\ncurl=60"
			f.git = "fatal: SSL certificate problem\ngit=128"
		}, "LLM TLS preflight FAILED", nil},
		{"git cert", func(f *checksSbx) {
			f.git = "fatal: unable to access: SSL certificate problem: unable to get local issuer certificate\ngit=128"
		}, "git TLS preflight FAILED", nil},
		{"no key", func(f *checksSbx) { f.noKey = true }, "", func(t *testing.T, c Config) {
			if c.Signing.Enabled() || !c.signingPreflightFailed {
				t.Errorf("signing not degraded: %+v", c)
			}
		}},
		{"secret ls fails", func(f *checksSbx) { f.secrets = "not json" }, "cannot tell whether sbx holds", nil},
	} {
		for _, failExec := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/failExec=%v", tc.name, failExec), func(t *testing.T) {
				f := newChecksSbx()
				f.failExec = failExec
				tc.setup(f)
				c := Config{SandboxName: "acp-s", SbxPath: "sbx", SessionID: "s", Signing: gitsign.Single(testSigningKey),
					sbxSleep: func(context.Context, time.Duration) error { return nil }}
				got, err := preflight(context.Background(), f.run, f.out, c)
				if tc.err == "" && err != nil || tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) {
					t.Fatalf("err = %v, want %q", err, tc.err)
				}
				if tc.check != nil {
					tc.check(t, got)
				}
				// The fallback runs each check on its own.
				if failExec && tc.name != "secret ls fails" && f.count("sbx:exec") < 3 {
					t.Errorf("no one-by-one fallback: %v", f.cmds)
				}
			})
		}
	}
}

// A mixed-org session whose agent lacks the atko identity: the atko repo is
// dropped and the other repo's include is written into the sandbox, after
// the checks and before the agent starts.
func TestPreflightMixedOrgInstallsIncludes(t *testing.T) {
	for _, failExec := range []bool{false, true} {
		t.Run(fmt.Sprintf("failExec=%v", failExec), func(t *testing.T) {
			f := newChecksSbx()
			f.failExec = failExec
			f.agent = testSigningKeyLine + "\n"
			c := Config{SandboxName: "acp-s", SbxPath: "sbx", SessionID: "s", Signing: testMixedSigning(),
				sbxSleep: func(context.Context, time.Duration) error { return nil }}
			got, err := preflight(context.Background(), f.run, f.out, c)
			if err != nil {
				t.Fatal(err)
			}
			if !got.signingPreflightFailed || !reflect.DeepEqual(got.Signing.Keys(), []string{testSigningKey}) {
				t.Fatalf("signing = %+v failed=%v, want the default key only", got.Signing, got.signingPreflightFailed)
			}
			install := strings.Join(f.install, " ")
			if !strings.Contains(install, testSigningKey) || strings.Contains(install, testAtkoKey) {
				t.Errorf("install exec = %q, want the default key's include only", install)
			}
			env := strings.Join(got.execArgs(), " ")
			if !strings.Contains(env, "includeIf.gitdir:/ws/workingman/.git.path") || strings.Contains(env, "/ws/svc/.git") {
				t.Errorf("execArgs = %s", env)
			}
		})
	}
}

// Nothing to check for signing: the batch is the two TLS probes.
func TestSandboxChecksSteps(t *testing.T) {
	var names []string
	run := func(_ context.Context, _ string, args ...string) ([]byte, error) {
		out, _ := sbx.FakeSteps(args, func(n, _, _ string) (string, int) {
			names = append(names, n)
			return map[string]string{checkLLMTLS: "curl=0", checkGitTLS: "git=0"}[n], 0
		})
		return out, nil
	}
	llmErr, gitErr, checked, _ := sandboxChecks(context.Background(), run, Config{SandboxName: "acp-s", SbxPath: "sbx"})
	if llmErr != nil || gitErr != nil || checked {
		t.Errorf("llm=%v git=%v checked=%v", llmErr, gitErr, checked)
	}
	if strings.Join(names, ",") != "llm_tls,git_tls" {
		t.Errorf("steps = %v", names)
	}
}
