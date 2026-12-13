package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/slimslenderslacks/work/internal/api"
	"github.com/slimslenderslacks/work/internal/postoffice/mcpserver"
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

type setupEnv struct {
	t        *testing.T
	sessions string
	dir      string
	keychain []byte
	asked    []string
}

func newSetupEnv(t *testing.T) *setupEnv {
	sessions := filepath.Join(t.TempDir(), ".workingman", "sessions")
	t.Setenv("WORKINGMAN_POST_OFFICE_DIR", "")
	return &setupEnv{t: t, sessions: sessions, dir: filepath.Dir(sessions)}
}

func (e *setupEnv) run(args ...string) (int, string) {
	var out, errs bytes.Buffer
	kc := func(name string) ([]byte, error) {
		e.asked = append(e.asked, name)
		return e.keychain, nil
	}
	code := setupMain(append(args, "--sessions-root", e.sessions), &out, &errs, kc, time.Now())
	return code, out.String() + errs.String()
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
	for _, want := range []string{"wrote from keychain", "WORKINGMAN_EXTRA_CA_CERTS=" + e.caPath(), "mcp/post-office/post_office_token"} {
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
	if strings.Contains(out, "post_office_token") {
		t.Errorf("second run repeats the gateway-secret hint:\n%s", out)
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
