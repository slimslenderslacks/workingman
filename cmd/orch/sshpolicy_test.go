package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
)

// fakeAgent makes a directory laid out like the start scripts' private agent:
// a listening agent.sock and default.pub beside it. It returns the socket,
// the .pub path and the key's fingerprint.
func fakeAgent(t *testing.T) (sock, pub, fp string) {
	t.Helper()
	// Unix socket paths are short (104 bytes on macOS): not under t.TempDir().
	dir, err := os.MkdirTemp("", "orch-ssh")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock = filepath.Join(dir, "agent.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	edPub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ssh.NewPublicKey(edPub)
	if err != nil {
		t.Fatal(err)
	}
	pub = filepath.Join(dir, "default.pub")
	line := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key))) + " default@orch\n"
	if err := os.WriteFile(pub, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	return sock, pub, ssh.FingerprintSHA256(key)
}

// fakeOCM writes an executable stand-in for the ocm binary.
func fakeOCM(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "ocm")
	if err := os.WriteFile(p, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	p, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestSSHPolicyOrgMatching(t *testing.T) {
	sock, pub, _ := fakeAgent(t)
	cases := []struct {
		orgs string
		url  string
		want string
	}{
		{"atko*", "git@github.com:atko/r.git", "ocm"},
		{"atko*", "git@github.com:ATKO-foo/r.git", "ocm"},
		{"atko*", "git@github.com:atkonet/r.git", "ocm"},
		{"atko*", "github.com/AtKo-eng/r", "ocm"},
		{"atko*", "ssh://git@github.com/atko-x/r.git", "ocm"},
		{"atko*", "git@github.com:atk/r.git", "daemon-agent"},
		{"atko*", "git@github.com:slimslenderslacks/workingman.git", "daemon-agent"},
		{"atko*", "git@gitlab.com:atko/r.git", "daemon-agent"}, // github.com only
		{"atko*", "", "daemon-agent"},                          // no URL: in-repo command
		{"atko", "git@github.com:atkonet/r.git", "daemon-agent"},
		{"atko", "git@github.com:ATKO/r.git", "ocm"},
		{"okta-*, atko*", "git@github.com:okta-eng/r.git", "ocm"},
		{"okta-*, atko*", "git@github.com:atko-x/r.git", "ocm"},
		{"okta-*,,atko*", "git@github.com:slimslenderslacks/r.git", "daemon-agent"},
		{"", "git@github.com:atko/r.git", "daemon-agent"},
	}
	for _, c := range cases {
		p, err := buildSSHPolicy(sshPolicyConfig{OCMOrgs: c.orgs, OCMBin: fakeOCM(t), OCMVariant: "ssh", AgentSock: sock, DefaultPub: pub})
		if err != nil {
			t.Fatalf("orgs %q: %v", c.orgs, err)
		}
		if got := p.Policy()(c.url).Name; got != c.want {
			t.Errorf("orgs %q, url %q: transport %q, want %q", c.orgs, c.url, got, c.want)
		}
	}
}

func TestSSHPolicyBadFlags(t *testing.T) {
	for _, c := range []sshPolicyConfig{
		{OCMOrgs: "atko[", OCMBin: "ocm", OCMVariant: "ssh"},
		{OCMOrgs: "atko*", OCMBin: "ocm", OCMVariant: "putty"},
	} {
		if _, err := buildSSHPolicy(c); err == nil {
			t.Errorf("buildSSHPolicy(%+v): no error", c)
		}
	}
}

func TestSSHPolicyDaemonAgent(t *testing.T) {
	sock, pub, fp := fakeAgent(t)
	ocm := fakeOCM(t)
	want := []string{"ssh",
		"-o", "IdentityAgent=" + sock,
		"-o", "IdentitiesOnly=yes",
		"-o", "IdentityFile=" + pub,
		"-o", "BatchMode=yes",
	}
	for name, cfg := range map[string]sshPolicyConfig{
		"ORCH_SSH_DEFAULT_PUB": {AgentSock: sock, DefaultPub: pub},
		"beside the socket":    {AgentSock: sock},
	} {
		cfg.OCMOrgs, cfg.OCMBin, cfg.OCMVariant = "atko*", ocm, "simple"
		p, err := buildSSHPolicy(cfg)
		if err != nil {
			t.Fatal(err)
		}
		s := p.Policy()("git@github.com:slimslenderslacks/r.git")
		if s.Err != nil || s.Name != "daemon-agent" || s.Variant != "ssh" || !reflect.DeepEqual(s.Argv, want) {
			t.Errorf("%s: daemon-agent = %+v, want argv %q", name, s, want)
		}
		if p.Key != fp || s.Key != fp {
			t.Errorf("%s: key %q, transport key %q, want %q", name, p.Key, s.Key, fp)
		}
		o := p.Policy()("git@github.com:atko-x/r.git")
		if o.Err != nil || o.Name != "ocm" || o.Variant != "simple" || !reflect.DeepEqual(o.Argv, []string{ocm, "handler", "ssh"}) {
			t.Errorf("%s: ocm = %+v", name, o)
		}
		f := strings.Join(p.auditFields(), " ")
		for _, w := range []string{"key " + fp, "IdentityAgent=" + sock, ocm + " handler ssh", "ocm_variant simple", "ocm_orgs atko*"} {
			if !strings.Contains(f, w) {
				t.Errorf("%s: audit fields %q lack %q", name, f, w)
			}
		}
	}
}

func TestSSHPolicyNoDaemonAgent(t *testing.T) {
	sock, pub, _ := fakeAgent(t)
	empty := filepath.Join(filepath.Dir(pub), "empty.pub")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cases := map[string]sshPolicyConfig{
		"unusable agent":           {AgentSock: "", DefaultPub: pub},
		"socket missing":           {AgentSock: sock + ".gone", DefaultPub: pub},
		"not a socket":             {AgentSock: empty, DefaultPub: pub},
		"default identity missing": {AgentSock: sock, DefaultPub: pub + ".gone"},
		"default identity empty":   {AgentSock: sock, DefaultPub: empty},
	}
	if err := os.Remove(pub); err != nil {
		t.Fatal(err)
	}
	cases["no default.pub beside the socket"] = sshPolicyConfig{AgentSock: sock}
	for name, cfg := range cases {
		cfg.OCMOrgs, cfg.OCMBin, cfg.OCMVariant = "atko*", fakeOCM(t), "ssh"
		p, err := buildSSHPolicy(cfg)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		s := p.Policy()("git@github.com:slimslenderslacks/r.git")
		if s.Name != "daemon-agent" || !errors.Is(s.Err, errNoDaemonAgent) {
			t.Errorf("%s: transport %+v, want daemon-agent failing with %q", name, s, errNoDaemonAgent)
		}
		if p.Key != "" {
			t.Errorf("%s: key %q with no daemon agent", name, p.Key)
		}
		// atko still uses ocm: the two transports never stand in for each other.
		if o := p.Policy()("git@github.com:atko/r.git"); o.Name != "ocm" || o.Err != nil {
			t.Errorf("%s: atko transport %+v", name, o)
		}
	}
}

func TestSSHPolicyOCMMissing(t *testing.T) {
	sock, pub, _ := fakeAgent(t)
	dir := t.TempDir()
	notExec := filepath.Join(dir, "ocm-noexec")
	if err := os.WriteFile(notExec, []byte("#!/bin/sh\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	for _, bin := range []string{filepath.Join(dir, "nope"), dir, notExec, "ocm-not-on-path", ""} {
		p, err := buildSSHPolicy(sshPolicyConfig{OCMOrgs: "atko*", OCMBin: bin, OCMVariant: "ssh", AgentSock: sock, DefaultPub: pub})
		if err != nil {
			t.Fatalf("%q: %v", bin, err)
		}
		if o := p.Policy()("git@github.com:atko/r.git"); o.Name != "ocm" || !errors.Is(o.Err, errOCMNotFound) {
			t.Errorf("%q: atko transport %+v, want ocm failing with %q", bin, o, errOCMNotFound)
		}
		// Only atko pushes fail: the rest keep the daemon agent.
		if s := p.Policy()("git@github.com:slimslenderslacks/r.git"); s.Name != "daemon-agent" || s.Err != nil {
			t.Errorf("%q: non-atko transport %+v", bin, s)
		}
	}
}

func TestResolveOCMFollowsPathAndSymlinks(t *testing.T) {
	bin := fakeOCM(t)
	dir := t.TempDir()
	link := filepath.Join(dir, "ocm")
	if err := os.Symlink(bin, link); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	for _, b := range []string{"ocm", link} {
		got, err := resolveOCM(b)
		if err != nil || got != bin {
			t.Errorf("resolveOCM(%q) = %q, %v; want %q", b, got, err, bin)
		}
	}
}
