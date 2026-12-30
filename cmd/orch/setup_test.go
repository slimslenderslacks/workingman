package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/slimslenderslacks/work/internal/api"
	"github.com/slimslenderslacks/work/internal/launchconfig"
	"github.com/slimslenderslacks/work/internal/onepassword"
	"github.com/slimslenderslacks/work/internal/postoffice/mcpserver"
	"github.com/slimslenderslacks/work/internal/postoffice/tokensync"
)

// testCA returns a self-signed CA certificate with the given CN, valid until
// notAfter, as DER.
func testCA(t *testing.T, cn string, notAfter time.Time) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		Subject:               pkix.Name{CommonName: cn, Organization: []string{"Test"}},
		NotBefore:             notAfter.AddDate(-5, 0, 0),
		NotAfter:              notAfter,
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return der
}

func pemOf(ders ...[]byte) []byte {
	var b bytes.Buffer
	for _, d := range ders {
		_ = pem.Encode(&b, &pem.Block{Type: "CERTIFICATE", Bytes: d})
	}
	return b.Bytes()
}

// fakeVault is a 1Password vault: its secrets by vault name and key.
type fakeVault struct {
	secrets map[string]string // "vault/key" -> value
	writes  int
	opened  []string
	openErr error
	setErr  error
}

type fakeVaultHandle struct {
	v    *fakeVault
	name string
}

func (h fakeVaultHandle) Set(_ context.Context, key, value string) (onepassword.Change, error) {
	if h.v.setErr != nil {
		return onepassword.Unchanged, h.v.setErr
	}
	k := h.name + "/" + key
	cur, ok := h.v.secrets[k]
	if ok && cur == value {
		return onepassword.Unchanged, nil
	}
	h.v.secrets[k] = value
	h.v.writes++
	if !ok {
		return onepassword.Created, nil
	}
	return onepassword.Updated, nil
}

type setupEnv struct {
	t        *testing.T
	sessions string
	dir      string
	keychain []byte
	asked    []string
	vault    *fakeVault
	restarts int
	env      map[string]string
}

func newSetupEnv(t *testing.T) *setupEnv {
	sessions := filepath.Join(t.TempDir(), ".workingman", "sessions")
	t.Setenv("WORKINGMAN_POST_OFFICE_DIR", "")
	return &setupEnv{t: t, sessions: sessions, dir: filepath.Dir(sessions),
		vault: &fakeVault{secrets: map[string]string{}}, env: map[string]string{}}
}

func (e *setupEnv) run(args ...string) (int, string) {
	var out, errs bytes.Buffer
	kc := func(name string) ([]byte, error) {
		e.asked = append(e.asked, name)
		return e.keychain, nil
	}
	deps := setupDeps{
		keychain: kc,
		openVault: func(_ context.Context, name string) (tokensync.Secrets, error) {
			e.vault.opened = append(e.vault.opened, name)
			if e.vault.openErr != nil {
				return nil, e.vault.openErr
			}
			return fakeVaultHandle{e.vault, name}, nil
		},
		restart: func(context.Context) (string, error) {
			e.restarts++
			return "restarted post-office (com.workingman.post-office)", nil
		},
		getenv: func(k string) string { return e.env[k] },
	}
	code := setupMain(append(args, "--sessions-root", e.sessions), &out, &errs, deps, time.Now())
	return code, out.String() + errs.String()
}

func (e *setupEnv) poTokenPath() string {
	return mcpserver.TokenPath(filepath.Join(e.dir, "post-office"))
}

// vaultToken is the post-office token in the default vault.
func (e *setupEnv) vaultToken() string {
	return e.vault.secrets[onepassword.DefaultVault+"/"+tokensync.Key]
}

func (e *setupEnv) caPath() string { return filepath.Join(e.dir, "extra-ca.pem") }

func TestSetupExportsKeychainCAAndCreatesTokens(t *testing.T) {
	e := newSetupEnv(t)
	future := time.Now().AddDate(3, 0, 0)
	root := testCA(t, defaultCAName, future)
	// The keychain lists the root twice (two keychains), an expired one, and a
	// substring match that is a different cert.
	e.keychain = pemOf(
		testCA(t, defaultCAName, time.Now().AddDate(-1, 0, 0)),
		root, root,
		testCA(t, defaultCAName+" Old", future),
	)

	code, out := e.run()
	if code != 0 {
		t.Fatalf("setup exit %d:\n%s", code, out)
	}
	if len(e.asked) != 1 || e.asked[0] != defaultCAName {
		t.Errorf("keychain asked for %q, want the default name", e.asked)
	}
	got, err := os.ReadFile(e.caPath())
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, pemOf(root)) {
		t.Errorf("extra-ca.pem holds the wrong certs:\n%s", got)
	}
	if _, err := api.ReadToken(api.TokenPath(e.dir)); err != nil {
		t.Errorf("api token: %v", err)
	}
	if _, err := mcpserver.ReadToken(mcpserver.TokenPath(filepath.Join(e.dir, "post-office"))); err != nil {
		t.Errorf("post-office token: %v", err)
	}
	for _, want := range []string{"wrote from keychain", "WORKINGMAN_EXTRA_CA_CERTS=" + e.caPath(), "copied workingman/mcp/post-office/post_office_token"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}

	// A second run changes nothing and says so.
	apiTok, _ := api.ReadToken(api.TokenPath(e.dir))
	code, out = e.run()
	if code != 0 || !strings.Contains(out, "exists, matches keychain") || strings.Contains(out, "created") {
		t.Errorf("second run %d:\n%s", code, out)
	}
	if again, _ := api.ReadToken(api.TokenPath(e.dir)); again != apiTok {
		t.Error("second run replaced the api token")
	}
	if !strings.Contains(out, "in sync workingman/mcp/post-office/post_office_token") {
		t.Errorf("second run does not report the vault in sync:\n%s", out)
	}
}

func TestSetupCopiesPostOfficeTokenToVault(t *testing.T) {
	e := newSetupEnv(t)

	// First run: the vault has no token, so it gets the new disk token; the
	// service already runs with it, so no restart.
	code, out := e.run("--no-ca")
	if code != 0 {
		t.Fatalf("setup exit %d:\n%s", code, out)
	}
	tok, err := mcpserver.ReadToken(e.poTokenPath())
	if err != nil {
		t.Fatal(err)
	}
	if got := e.vaultToken(); got != tok {
		t.Errorf("vault token = %q, want the disk token", got)
	}
	if e.vault.writes != 1 || e.restarts != 0 {
		t.Errorf("first run: %d writes, %d restarts; want 1, 0", e.vault.writes, e.restarts)
	}
	if !strings.Contains(out, "vault              copied workingman/"+tokensync.Key) {
		t.Errorf("first run output:\n%s", out)
	}
	if strings.Contains(out, tok) {
		t.Errorf("output leaks the token:\n%s", out)
	}

	// Re-run with nothing changed: no write, no restart.
	code, out = e.run("--no-ca")
	if code != 0 || !strings.Contains(out, "in sync") {
		t.Fatalf("re-run %d:\n%s", code, out)
	}
	if e.vault.writes != 1 || e.restarts != 0 {
		t.Errorf("re-run: %d writes, %d restarts; want 1, 0", e.vault.writes, e.restarts)
	}

	// Rotation: the disk token changes, so the vault is updated and
	// post-office restarted to pick it up.
	newTok, _, err := mcpserver.EnsureToken(e.poTokenPath(), true)
	if err != nil {
		t.Fatal(err)
	}
	code, out = e.run("--no-ca")
	if code != 0 {
		t.Fatalf("after rotate %d:\n%s", code, out)
	}
	if got := e.vaultToken(); got != newTok || newTok == tok {
		t.Errorf("vault token after rotate = %q, want the new disk token", got)
	}
	if e.vault.writes != 2 || e.restarts != 1 {
		t.Errorf("rotate: %d writes, %d restarts; want 2, 1", e.vault.writes, e.restarts)
	}
	if !strings.Contains(out, "updated, restarted post-office") {
		t.Errorf("rotate output:\n%s", out)
	}

	// And once more: in sync again, no second restart.
	if code, out = e.run("--no-ca"); code != 0 || e.restarts != 1 || e.vault.writes != 2 {
		t.Errorf("after rotate re-run %d, %d restarts, %d writes:\n%s", code, e.restarts, e.vault.writes, out)
	}
}

func TestSetupVaultFlags(t *testing.T) {
	e := newSetupEnv(t)
	e.env[onepassword.EnvVault] = "from-env"
	if code, out := e.run("--no-ca"); code != 0 || len(e.vault.opened) != 1 || e.vault.opened[0] != "from-env" {
		t.Errorf("$OP_VAULT: %d, opened %q\n%s", code, e.vault.opened, out)
	}
	if code, out := e.run("--no-ca", "--vault", "other"); code != 0 || e.vault.opened[1] != "other" || !strings.Contains(out, "copied other/") {
		t.Errorf("--vault: %d, opened %q\n%s", code, e.vault.opened, out)
	}
	code, out := e.run("--no-ca", "--no-vault")
	if code != 0 || len(e.vault.opened) != 2 || !strings.Contains(out, "skipped (--no-vault)") {
		t.Errorf("--no-vault: %d, opened %q\n%s", code, e.vault.opened, out)
	}
	if code, out := e.run("--no-vault", "--vault", "x"); code != 2 || !strings.Contains(out, "mutually exclusive") {
		t.Errorf("--no-vault --vault: %d\n%s", code, out)
	}
}

func TestSetupVaultErrorFailsTheStep(t *testing.T) {
	e := newSetupEnv(t)
	e.vault.openErr = errors.New("onepassword: no 1Password service account token")
	code, out := e.run("--no-ca")
	if code != 1 || !strings.Contains(out, "vault              FAILED: onepassword: no 1Password service account token") {
		t.Errorf("open error: %d\n%s", code, out)
	}
	// The token steps still ran.
	tok, err := mcpserver.ReadToken(e.poTokenPath())
	if err != nil {
		t.Fatalf("post-office token after a vault failure: %v", err)
	}

	e.vault.openErr = nil
	e.vault.setErr = errors.New(`onepassword: creating item "mcp/post-office/post_office_token" in 1Password vault "workingman": denied`)
	code, out = e.run("--no-ca")
	if code != 1 || !strings.Contains(out, "FAILED: onepassword: creating item") || strings.Contains(out, tok) {
		t.Errorf("set error: %d\n%s", code, out)
	}
	if e.restarts != 0 {
		t.Errorf("restarted after a vault failure")
	}
}

func TestSetupKeepsADifferentCAUnlessForced(t *testing.T) {
	e := newSetupEnv(t)
	future := time.Now().AddDate(3, 0, 0)
	old := pemOf(testCA(t, "Some Other Root", future))
	if err := os.MkdirAll(e.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(e.caPath(), old, 0o644); err != nil {
		t.Fatal(err)
	}
	newRoot := testCA(t, defaultCAName, future)
	e.keychain = pemOf(newRoot)

	code, out := e.run()
	if code != 0 || !strings.Contains(out, "differs from keychain") {
		t.Fatalf("setup %d:\n%s", code, out)
	}
	if got, _ := os.ReadFile(e.caPath()); !bytes.Equal(got, old) {
		t.Error("setup replaced extra-ca.pem without --force")
	}

	code, out = e.run("--force")
	if code != 0 {
		t.Fatalf("--force %d:\n%s", code, out)
	}
	if got, _ := os.ReadFile(e.caPath()); !bytes.Equal(got, pemOf(newRoot)) {
		t.Error("--force did not replace extra-ca.pem")
	}
}

func TestSetupWithoutKeychainCert(t *testing.T) {
	e := newSetupEnv(t)

	// Default name, nothing in the keychain: skipped, not an error.
	code, out := e.run()
	if code != 0 || !strings.Contains(out, "skipped (no keychain certificate") {
		t.Fatalf("setup %d:\n%s", code, out)
	}
	if _, err := os.Stat(e.caPath()); !os.IsNotExist(err) {
		t.Errorf("extra-ca.pem exists after a skip: %v", err)
	}
	if strings.Contains(out, "WORKINGMAN_EXTRA_CA_CERTS") {
		t.Errorf("hint printed without a CA:\n%s", out)
	}

	// An explicit name that is missing fails, but the tokens are still made.
	code, out = e.run("--ca-name", "Nope CA")
	if code != 1 || !strings.Contains(out, `no keychain certificate with subject CN "Nope CA"`) {
		t.Errorf("--ca-name missing: %d\n%s", code, out)
	}
	if _, err := api.ReadToken(api.TokenPath(e.dir)); err != nil {
		t.Errorf("api token after a failed CA step: %v", err)
	}

	code, out = e.run("--no-ca")
	if code != 0 || !strings.Contains(out, "skipped (--no-ca)") {
		t.Errorf("--no-ca: %d\n%s", code, out)
	}
}

func TestSetupImportsDERFile(t *testing.T) {
	e := newSetupEnv(t)
	der := testCA(t, "Corp Root", time.Now().AddDate(1, 0, 0))
	src := filepath.Join(t.TempDir(), "corp.cer")
	if err := os.WriteFile(src, der, 0o644); err != nil {
		t.Fatal(err)
	}
	code, out := e.run("--ca-file", src)
	if code != 0 {
		t.Fatalf("--ca-file %d:\n%s", code, out)
	}
	if len(e.asked) != 0 {
		t.Errorf("--ca-file still read the keychain: %q", e.asked)
	}
	if got, _ := os.ReadFile(e.caPath()); !bytes.Equal(got, pemOf(der)) {
		t.Errorf("extra-ca.pem is not the PEM of the DER file:\n%s", got)
	}
}

func TestSetupFlagErrors(t *testing.T) {
	e := newSetupEnv(t)
	if code, out := e.run("--no-ca", "--ca-name", "x"); code != 2 || !strings.Contains(out, "mutually exclusive") {
		t.Errorf("--no-ca --ca-name: %d\n%s", code, out)
	}
	if code, _ := e.run("extra"); code != 2 {
		t.Errorf("positional arg exit %d, want 2", code)
	}
}

func (e *setupEnv) launchConfig() launchconfig.Config {
	e.t.Helper()
	c, exists, err := launchconfig.Load(launchconfig.Path(e.dir))
	if err != nil || !exists {
		e.t.Fatalf("daemon.yaml: exists %v, %v", exists, err)
	}
	return c
}

const (
	testKeyRef  = "op://workingman/SSH github/private key?ssh-format=openssh"
	testAtkoRef = "op://workingman/SSH github okta/private key?ssh-format=openssh"
)

func TestSetupRecordsKeyRefs(t *testing.T) {
	e := newSetupEnv(t)

	// No flags: the file is created empty and the summary says what is unset.
	code, out := e.run("--no-ca", "--no-vault")
	if code != 0 || !strings.Contains(out, "daemon.yaml        created "+launchconfig.Path(e.dir)) ||
		!strings.Contains(out, "(unset; give --ssh-key-ref)") {
		t.Fatalf("first run %d:\n%s", code, out)
	}
	if c := e.launchConfig(); !c.Equal(launchconfig.Config{}) {
		t.Errorf("no flags recorded %+v", c)
	}
	if fi, err := os.Stat(launchconfig.Path(e.dir)); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("daemon.yaml mode: %v, %v", fi, err)
	}

	// The flags replace the values.
	code, out = e.run("--no-ca", "--no-vault", "--ssh-key-ref", testKeyRef, "--ssh-atko-key-ref", testAtkoRef)
	if code != 0 || !strings.Contains(out, "daemon.yaml        updated") || !strings.Contains(out, testKeyRef) {
		t.Fatalf("with flags %d:\n%s", code, out)
	}
	if c := e.launchConfig(); c.SSHKeyRef != testKeyRef || c.SSHAtkoKeyRef != testAtkoRef {
		t.Errorf("recorded %+v", c)
	}

	// Re-running without the flags keeps them.
	code, out = e.run("--no-ca", "--no-vault")
	if code != 0 || !strings.Contains(out, "daemon.yaml        exists ") {
		t.Fatalf("re-run %d:\n%s", code, out)
	}
	if c := e.launchConfig(); c.SSHKeyRef != testKeyRef || c.SSHAtkoKeyRef != testAtkoRef {
		t.Errorf("re-run lost the refs: %+v", c)
	}

	// One flag replaces only its own value; none skips the atko key.
	if code, out := e.run("--no-ca", "--no-vault", "--ssh-atko-key-ref", "none"); code != 0 {
		t.Fatalf("atko none %d:\n%s", code, out)
	}
	if c := e.launchConfig(); c.SSHKeyRef != testKeyRef || c.SSHAtkoKeyRef != "none" {
		t.Errorf("after --ssh-atko-key-ref none: %+v", c)
	}
}

func TestSetupKeyRefFlagErrors(t *testing.T) {
	e := newSetupEnv(t)
	for _, args := range [][]string{
		{"--ssh-key-ref", "/Users/me/.ssh/id_ed25519"},
		{"--ssh-key-ref", "none"},
		{"--ssh-key-ref", ""},
		{"--ssh-key-ref", "op://workingman/SSH github"},
		{"--ssh-atko-key-ref", "skip"},
	} {
		if code, out := e.run(append([]string{"--no-ca", "--no-vault"}, args...)...); code != 2 || !strings.Contains(out, args[0]) {
			t.Errorf("%q: %d\n%s", args, code, out)
		}
	}
	if _, err := os.Stat(e.dir); !os.IsNotExist(err) {
		t.Errorf("a flag error still ran the steps: %v", err)
	}
	if code, out := e.run("--print-env", "--no-ca"); code != 2 || !strings.Contains(out, "--print-env") {
		t.Errorf("--print-env --no-ca: %d\n%s", code, out)
	}
}

func TestSetupRecordsExtraCA(t *testing.T) {
	e := newSetupEnv(t)
	e.keychain = pemOf(testCA(t, defaultCAName, time.Now().AddDate(3, 0, 0)))
	if code, out := e.run("--no-vault"); code != 0 || !strings.Contains(out, "extra_ca_certs   "+e.caPath()) {
		t.Fatalf("setup %d:\n%s", code, out)
	}
	if c := e.launchConfig(); c.ExtraCACerts != e.caPath() {
		t.Errorf("extra_ca_certs = %q, want %q", c.ExtraCACerts, e.caPath())
	}

	// A failed CA step keeps what was recorded.
	if code, _ := e.run("--no-vault", "--ca-file", filepath.Join(t.TempDir(), "missing.pem")); code != 1 {
		t.Errorf("--ca-file missing: exit %d", code)
	}
	if c := e.launchConfig(); c.ExtraCACerts != e.caPath() {
		t.Errorf("failed CA step changed extra_ca_certs to %q", c.ExtraCACerts)
	}

	// --no-ca clears it.
	if code, out := e.run("--no-vault", "--no-ca"); code != 0 || !strings.Contains(out, "extra_ca_certs   (none)") {
		t.Fatalf("--no-ca %d:\n%s", code, out)
	}
	if c := e.launchConfig(); c.ExtraCACerts != "" {
		t.Errorf("--no-ca kept extra_ca_certs %q", c.ExtraCACerts)
	}
}

func TestSetupPrintEnv(t *testing.T) {
	e := newSetupEnv(t)

	// Before setup: nothing on stdout, a note on stderr, success.
	var out, errs bytes.Buffer
	if code := setupMain([]string{"--print-env", "--sessions-root", e.sessions}, &out, &errs, setupDeps{}, time.Now()); code != 0 || out.Len() != 0 || !strings.Contains(errs.String(), "no "+launchconfig.Path(e.dir)) {
		t.Errorf("before setup: %d, stdout %q, stderr %q", code, out.String(), errs.String())
	}

	if code, out := e.run("--ca-file", writeTestCA(t), "--no-vault", "--ssh-key-ref", testKeyRef, "--ssh-atko-key-ref", "none"); code != 0 {
		t.Fatalf("setup %d:\n%s", code, out)
	}
	out.Reset()
	errs.Reset()
	if code := setupMain([]string{"--print-env", "--sessions-root", e.sessions}, &out, &errs, setupDeps{}, time.Now()); code != 0 {
		t.Fatalf("--print-env %d: %s", code, errs.String())
	}
	want := "export ORCH_SSH_KEY_REF='" + testKeyRef + "'\n" +
		"export ORCH_SSH_ATKO_KEY_REF='none'\n" +
		"export WORKINGMAN_EXTRA_CA_CERTS='" + e.caPath() + "'\n"
	if out.String() != want || errs.Len() != 0 {
		t.Errorf("--print-env stdout:\n%s\nwant:\n%s\nstderr: %s", out.String(), want, errs.String())
	}

	// An invalid file is an error, not partial output.
	if err := os.WriteFile(launchconfig.Path(e.dir), []byte("ssh_key_ref: $(id)\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errs.Reset()
	if code := setupMain([]string{"--print-env", "--sessions-root", e.sessions}, &out, &errs, setupDeps{}, time.Now()); code != 1 || out.Len() != 0 {
		t.Errorf("invalid file: %d, stdout %q", code, out.String())
	}
	// And setup leaves it for the user to fix.
	if code, out := e.run("--no-ca", "--no-vault", "--ssh-key-ref", testKeyRef); code != 1 || !strings.Contains(out, "daemon.yaml        FAILED") || !strings.Contains(out, "fix or remove it") {
		t.Errorf("setup over an invalid file: %d\n%s", code, out)
	}
}

func writeTestCA(t *testing.T) string {
	t.Helper()
	src := filepath.Join(t.TempDir(), "corp.pem")
	if err := os.WriteFile(src, pemOf(testCA(t, "Corp Root", time.Now().AddDate(1, 0, 0))), 0o644); err != nil {
		t.Fatal(err)
	}
	return src
}

func TestSetupRecordsGitHubRepos(t *testing.T) {
	e := newSetupEnv(t)
	if code, out := e.run("--no-ca", "--no-vault", "--github-repos", "acme/widgets, acme/gadgets"); code != 0 || !strings.Contains(out, "acme/widgets, acme/gadgets") {
		t.Fatalf("with repos %d:\n%s", code, out)
	}
	if c := e.launchConfig(); !slices.Equal(c.GitHubRepos, []string{"acme/widgets", "acme/gadgets"}) {
		t.Errorf("recorded %+v", c)
	}
	// Re-running without the flag keeps them; an empty value clears them.
	if code, out := e.run("--no-ca", "--no-vault"); code != 0 {
		t.Fatalf("re-run %d:\n%s", code, out)
	}
	if c := e.launchConfig(); len(c.GitHubRepos) != 2 {
		t.Errorf("re-run lost the repos: %+v", c)
	}
	if code, out := e.run("--no-ca", "--no-vault", "--github-repos", ""); code != 0 {
		t.Fatalf("clear %d:\n%s", code, out)
	}
	if c := e.launchConfig(); len(c.GitHubRepos) != 0 {
		t.Errorf("not cleared: %+v", c)
	}
	for _, bad := range []string{"widgets", "acme/widgets,acme/widgets", "acme/w;x"} {
		if code, out := e.run("--no-ca", "--no-vault", "--github-repos", bad); code != 2 || !strings.Contains(out, "--github-repos") {
			t.Errorf("%q: %d\n%s", bad, code, out)
		}
	}
}
