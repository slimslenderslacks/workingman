package launchconfig

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const (
	okRef   = "op://workingman/SSH github/private key?ssh-format=openssh"
	atkoRef = "op://workingman-personal/SSH github okta/private key?ssh-format=openssh"
)

func TestSaveLoadRoundTrip(t *testing.T) {
	path := Path(t.TempDir())
	if c, exists, err := Load(path); err != nil || exists || !c.Equal(Config{}) {
		t.Fatalf("missing file: %+v, %v, %v", c, exists, err)
	}
	want := Config{SSHKeyRef: okRef, SSHAtkoKeyRef: atkoRef, ExtraCACerts: "/Users/me/.workingman/extra-ca.pem", GitHubRepos: []string{"acme/widgets", "acme/gadgets"}}
	if err := Save(path, want); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("mode %v, want 0600", fi.Mode().Perm())
	}
	got, exists, err := Load(path)
	if err != nil || !exists || !got.Equal(want) {
		t.Errorf("Load = %+v, %v, %v; want %+v", got, exists, err, want)
	}

	// Empty config: an empty file, which loads as empty.
	if err := Save(path, Config{}); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(path); len(data) != 0 {
		t.Errorf("empty config wrote %q", data)
	}
	if got, exists, err := Load(path); err != nil || !exists || !got.Equal(Config{}) {
		t.Errorf("empty Load = %+v, %v, %v", got, exists, err)
	}
}

func TestLoadRejectsBadFiles(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{
		"unknown key":  "ssh_key: " + okRef + "\n",
		"bad ref":      "ssh_key_ref: /tmp/id_ed25519\n",
		"none default": "ssh_key_ref: none\n",
		"relative ca":  "extra_ca_certs: extra-ca.pem\n",
		"newline":      "ssh_atko_key_ref: \"op://v/i/f\\n; rm -rf /\"\n",
		"not yaml":     "[",
	} {
		path := filepath.Join(dir, strings.ReplaceAll(name, " ", "-"))
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := Load(path); err == nil {
			t.Errorf("%s: Load accepted %q", name, body)
		}
	}
}

func TestValidateRef(t *testing.T) {
	for _, ref := range []string{okRef, "op://v/i/f", "op://v/i/section/f", "op://v/i/f?attribute=otp"} {
		if err := ValidateRef(ref, false); err != nil {
			t.Errorf("%q: %v", ref, err)
		}
	}
	for _, ref := range []string{"", "none", "op://", "op://v/i", "op://v//f", "op://v/i/s/f/x", "https://v/i/f", "op://v/i/f\n"} {
		if err := ValidateRef(ref, false); err == nil {
			t.Errorf("%q accepted", ref)
		}
	}
	if err := ValidateRef("none", true); err != nil {
		t.Errorf("none with allowNone: %v", err)
	}
}

func TestWriteEnvEvaluatesInSh(t *testing.T) {
	c := Config{
		SSHKeyRef:     "op://it's/SSH github/private key?ssh-format=openssh",
		SSHAtkoKeyRef: None,
		ExtraCACerts:  "/tmp/a $HOME `x`/extra-ca.pem",
	}
	var b bytes.Buffer
	if err := c.WriteEnv(&b); err != nil {
		t.Fatal(err)
	}
	if strings.Count(b.String(), "\n") != 3 {
		t.Errorf("want three lines:\n%s", b.String())
	}
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	script := b.String() + `printf '%s\n' "$ORCH_SSH_KEY_REF" "$ORCH_SSH_ATKO_KEY_REF" "$WORKINGMAN_EXTRA_CA_CERTS"`
	out, err := exec.Command(sh, "-c", `eval "$1"`, "sh", script).Output()
	if err != nil {
		t.Fatal(err)
	}
	want := c.SSHKeyRef + "\n" + c.SSHAtkoKeyRef + "\n" + c.ExtraCACerts + "\n"
	if string(out) != want {
		t.Errorf("sh saw %q, want %q", out, want)
	}

	b.Reset()
	if err := (Config{SSHKeyRef: okRef}).WriteEnv(&b); err != nil {
		t.Fatal(err)
	}
	if got := b.String(); got != "export ORCH_SSH_KEY_REF='"+okRef+"'\n" {
		t.Errorf("unset fields printed: %q", got)
	}
}

func TestValidateRepos(t *testing.T) {
	for _, ok := range [][]string{nil, {"acme/widgets"}, {"a-b/c_d.e", "Acme/Other"}} {
		if err := ValidateRepos(ok); err != nil {
			t.Errorf("ValidateRepos(%v) = %v", ok, err)
		}
	}
	for _, bad := range [][]string{
		{"widgets"}, {"/widgets"}, {"acme/"}, {"acme/a/b"}, {"acme/wid gets"}, {"acme/../x"}, {"../x"},
		{"acme/w;rm"}, {"acme/widgets", "ACME/Widgets"}, {"https://github.com/acme/widgets"},
	} {
		if err := ValidateRepos(bad); err == nil {
			t.Errorf("ValidateRepos(%v) accepted", bad)
		}
	}
}

func TestGitHubReposLoadAndEnv(t *testing.T) {
	path := Path(t.TempDir())
	if err := os.WriteFile(path, []byte("github_repos:\n  - acme/widgets\n  - acme/gadgets\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, _, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := c.WriteEnv(&out); err != nil {
		t.Fatal(err)
	}
	if want := "export WORKINGMAN_GITHUB_REPOS='acme/widgets,acme/gadgets'\n"; out.String() != want {
		t.Errorf("env = %q, want %q", out.String(), want)
	}
	if got := SplitRepos(" acme/widgets, ,acme/gadgets,"); len(got) != 2 || got[1] != "acme/gadgets" {
		t.Errorf("SplitRepos = %v", got)
	}
	if err := os.WriteFile(path, []byte("github_repos: [nope]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Load(path); err == nil || !strings.Contains(err.Error(), "github_repos") {
		t.Errorf("Load of a bad repo = %v", err)
	}
}
