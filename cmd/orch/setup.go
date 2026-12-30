package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/slimslenderslacks/work/internal/api"
	"github.com/slimslenderslacks/work/internal/launchconfig"
	"github.com/slimslenderslacks/work/internal/onepassword"
	"github.com/slimslenderslacks/work/internal/postoffice"
	"github.com/slimslenderslacks/work/internal/postoffice/mcpserver"
	"github.com/slimslenderslacks/work/internal/postoffice/tokensync"
	"github.com/slimslenderslacks/work/internal/sbx"
)

// extraCAFile is the per-laptop extra-CA bundle's file name in ~/.workingman,
// recorded in daemon.yaml as extra_ca_certs, the path the launch script
// exports as $WORKINGMAN_EXTRA_CA_CERTS.
const extraCAFile = "extra-ca.pem"

// defaultCAName is the keychain certificate the Okta VPN chains to today
// (docs/how-to/custom-ca.md). Matched exactly against the subject CN, because
// `security find-certificate -c` is a substring match.
const defaultCAName = "Okta Inc Decryption Root CA"

const setupUsage = `usage: orch setup [--ca-name name | --ca-file path | --no-ca] [--force] [--sessions-root dir]
                  [--vault name | --no-vault]
                  [--ssh-key-ref op://...] [--ssh-atko-key-ref op://...|none]
                  [--github-repos owner/name,owner/name]
       orch setup --print-env [--sessions-root dir]

Prepares ~/.workingman on this laptop. Every step is idempotent: what already
exists is kept and reported. The steps:

  extra-ca.pem      export the TLS-inspecting VPN's root CA from the macOS
                    keychain (default --ca-name %q),
                    or import --ca-file (PEM or DER). Skipped when the keychain
                    has no such cert and no flag asked for one.
  api/token         the orch API's bearer token (as "orch api token")
  post-office/token the post-office MCP token (as "post-office setup")
  vault             copy the post-office token into the 1Password vault
                    (default %q) as %s,
                    where the MCP gateway reads it; when the vault held a
                    different token, update it and restart post-office
  daemon.yaml       the daemon's launch settings (mode 0600): the 1Password
                    references of the default and atko signing keys
                    (--ssh-key-ref, --ssh-atko-key-ref; kept when the flags
                    are not given) and the extra-ca.pem path (recorded when
                    that step left a usable bundle, cleared by --no-ca or
                    when there is none) and the GitHub repositories to track
                    (--github-repos replaces the list; kept when the flag is
                    not given): with any, the daemon runs the GitHub-issue
                    agent, which turns each new issue into a project

--print-env prints daemon.yaml as shell export lines, for
eval "$(orch setup --print-env)", and does nothing else: %s,
%s, %s and %s, single-quoted; unset fields are omitted.

To replace a token, use "orch api token --rotate" or "post-office setup --rotate"
(which also updates the vault and restarts post-office).

`

// keychainExportFn returns the PEM of every keychain certificate whose label
// contains name; tests replace it.
type keychainExportFn func(name string) ([]byte, error)

func realKeychainExport(name string) ([]byte, error) {
	if runtime.GOOS != "darwin" {
		return nil, errNoKeychain
	}
	out, err := exec.Command("security", "find-certificate", "-a", "-c", name, "-p").Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && len(out) == 0 {
			// security exits 44 when nothing matches.
			return nil, nil
		}
		return nil, fmt.Errorf("security find-certificate: %w", err)
	}
	return out, nil
}

var errNoKeychain = errors.New("no macOS keychain on this platform")

// vaultOpenFn returns the 1Password vault named name, authenticated as the
// codemode service account; tests replace it.
type vaultOpenFn func(ctx context.Context, name string) (tokensync.Secrets, error)

// setupDeps are setupMain's outside world.
type setupDeps struct {
	keychain  keychainExportFn
	openVault vaultOpenFn
	// restart restarts the post-office service after a vault update.
	restart tokensync.Restarter
	getenv  func(string) string
}

// runSetup implements `orch setup`. Returns the process exit code.
func runSetup(args []string, stdout, stderr io.Writer) int {
	return setupMain(args, stdout, stderr, setupDeps{
		keychain:  realKeychainExport,
		openVault: tokensync.OpenVault,
		restart:   tokensync.DefaultRestarter(os.Getuid()),
		getenv:    os.Getenv,
	}, time.Now())
}

func setupMain(args []string, stdout, stderr io.Writer, deps setupDeps, now time.Time) int {
	fs := flag.NewFlagSet("orch setup", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintf(stderr, setupUsage, defaultCAName, onepassword.DefaultVault, tokensync.Key,
			launchconfig.EnvSSHKeyRef, launchconfig.EnvSSHAtkoKeyRef, launchconfig.EnvExtraCACerts, launchconfig.EnvGitHubRepos)
		fs.PrintDefaults()
	}
	caName := fs.String("ca-name", "", "keychain certificate (exact subject CN) to export as extra-ca.pem (default "+fmt.Sprintf("%q", defaultCAName)+")")
	caFile := fs.String("ca-file", "", "import this PEM or DER certificate file as extra-ca.pem instead of reading the keychain")
	noCA := fs.Bool("no-ca", false, "skip the extra-ca.pem step (a laptop whose network does not inspect TLS)")
	force := fs.Bool("force", false, "replace an existing extra-ca.pem")
	sessionsRoot := fs.String("sessions-root", "", "sessions root ~/.workingman is derived from (default ~/.workingman/sessions)")
	vaultName := fs.String("vault", onepassword.VaultName(deps.getenv), "1Password vault to copy the post-office token into (default $"+onepassword.EnvVault+", else "+fmt.Sprintf("%q", onepassword.DefaultVault)+")")
	noVault := fs.Bool("no-vault", false, "skip copying the post-office token into the vault")
	sshKeyRef := fs.String("ssh-key-ref", "", "1Password reference (op://vault/item/field) of the default signing key, recorded in daemon.yaml")
	sshAtkoKeyRef := fs.String("ssh-atko-key-ref", "", "1Password reference of the atko* orgs' signing key, or \"none\" to skip it, recorded in daemon.yaml")
	githubRepos := fs.String("github-repos", "", "comma-separated GitHub repositories (owner/name) workingman tracks, recorded in daemon.yaml: the GitHub-issue agent turns each new issue in them into a project. Replaces the recorded list; give \"\" to clear it")
	printEnv := fs.Bool("print-env", false, "print daemon.yaml as shell export lines and exit")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "orch setup: unexpected argument %q\n", fs.Arg(0))
		return 2
	}
	set := 0
	for _, b := range []bool{*caName != "", *caFile != "", *noCA} {
		if b {
			set++
		}
	}
	if set > 1 {
		fmt.Fprintln(stderr, "orch setup: --ca-name, --ca-file and --no-ca are mutually exclusive")
		return 2
	}
	given := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { given[f.Name] = true })
	vaultSet := given["vault"]
	if *noVault && vaultSet {
		fmt.Fprintln(stderr, "orch setup: --vault and --no-vault are mutually exclusive")
		return 2
	}
	if strings.TrimSpace(*vaultName) == "" {
		fmt.Fprintln(stderr, "orch setup: --vault is empty")
		return 2
	}
	if given["ssh-key-ref"] {
		if err := launchconfig.ValidateRef(*sshKeyRef, false); err != nil {
			fmt.Fprintf(stderr, "orch setup: --ssh-key-ref: %v\n", err)
			return 2
		}
	}
	if given["ssh-atko-key-ref"] {
		if err := launchconfig.ValidateRef(*sshAtkoKeyRef, true); err != nil {
			fmt.Fprintf(stderr, "orch setup: --ssh-atko-key-ref: %v\n", err)
			return 2
		}
	}
	repos := launchconfig.SplitRepos(*githubRepos)
	if given["github-repos"] {
		if err := launchconfig.ValidateRepos(repos); err != nil {
			fmt.Fprintf(stderr, "orch setup: --github-repos: %v\n", err)
			return 2
		}
	}
	if *printEnv {
		for name := range given {
			if name != "print-env" && name != "sessions-root" {
				fmt.Fprintf(stderr, "orch setup: --print-env takes no other flag but --sessions-root (got --%s)\n", name)
				return 2
			}
		}
		return setupPrintEnv(*sessionsRoot, stdout, stderr)
	}

	dir, err := workingmanDirFor(*sessionsRoot)
	if err != nil {
		fmt.Fprintf(stderr, "orch setup: %v\n", err)
		return 1
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		fmt.Fprintf(stderr, "orch setup: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "orch setup: %s\n\n", dir)

	failed := false
	step := func(name string, err error) {
		if err != nil {
			fmt.Fprintf(stdout, "  %-18s FAILED: %v\n", name, err)
			failed = true
		}
	}

	// 1. extra-ca.pem
	caPath := filepath.Join(dir, extraCAFile)
	var caReady, caErr bool
	switch {
	case *noCA:
		fmt.Fprintf(stdout, "  %-18s skipped (--no-ca)\n", extraCAFile)
	default:
		ok, err := setupExtraCA(stdout, caPath, *caName, *caFile, *force, deps.keychain, now)
		step(extraCAFile, err)
		caReady, caErr = ok, err != nil
	}

	// 2. api/token
	{
		path := api.TokenPath(dir)
		_, created, err := api.EnsureToken(path, false)
		step("api/token", err)
		if err == nil {
			fmt.Fprintf(stdout, "  %-18s %s %s\n", "api/token", createdOrKept(created), path)
		}
	}

	// 3. post-office/token
	var poToken string
	{
		poDir, err := postOfficeDirFor(*sessionsRoot)
		if err == nil {
			_, err = postoffice.Open(poDir)
		}
		var created bool
		var tok string
		path := mcpserver.TokenPath(poDir)
		if err == nil {
			tok, created, err = mcpserver.EnsureToken(path, false)
		}
		step("post-office/token", err)
		if err == nil {
			poToken = tok
			fmt.Fprintf(stdout, "  %-18s %s %s\n", "post-office/token", createdOrKept(created), path)
		}
	}

	// 4. vault: the gateway's copy of the post-office token
	switch {
	case *noVault:
		fmt.Fprintf(stdout, "  %-18s skipped (--no-vault); the gateway reads the post-office token from %s\n", "vault", tokensync.Key)
	case poToken == "":
		fmt.Fprintf(stdout, "  %-18s skipped (no post-office token)\n", "vault")
	default:
		step("vault", syncVault(stdout, *vaultName, poToken, deps))
	}

	// 5. daemon.yaml: the launch script's settings
	{
		var upd launchUpdate
		if given["ssh-key-ref"] {
			upd.sshKeyRef = sshKeyRef
		}
		if given["ssh-atko-key-ref"] {
			upd.sshAtkoKeyRef = sshAtkoKeyRef
		}
		if given["github-repos"] {
			upd.githubRepos = &repos
		}
		switch {
		case caReady:
			upd.extraCA = &caPath
		case *noCA || !caErr:
			// --no-ca, or the step found no usable bundle: nothing to trust.
			// A failed step keeps what was recorded.
			none := ""
			upd.extraCA = &none
		}
		step(launchconfig.FileName, setupLaunchConfig(stdout, launchconfig.Path(dir), upd))
	}

	fmt.Fprintln(stdout)
	if caReady {
		fmt.Fprintf(stdout, `Sandboxes trust the extra CA when orch runs with it. %s records it as
extra_ca_certs, which workingman-service exports (orch setup --print-env);
to run orch daemon by hand instead:
  export %s=%s      (or orch daemon --extra-ca-certs %s)
Check it from a throwaway sandbox with: workingman-check-ca %s
`, launchconfig.FileName, sbx.ExtraCAEnv, caPath, caPath, caPath)
	}
	if failed {
		return 1
	}
	return 0
}

// launchUpdate is what setup changes in daemon.yaml; nil fields are kept.
type launchUpdate struct {
	sshKeyRef, sshAtkoKeyRef, extraCA *string
	// githubRepos replaces the tracked repositories when non-nil (an empty,
	// non-nil slice clears them).
	githubRepos *[]string
}

// setupLaunchConfig applies upd to the daemon.yaml at path and prints the
// outcome and the resulting values. An unreadable or invalid file is an error
// and is left alone.
func setupLaunchConfig(w io.Writer, path string, upd launchUpdate) error {
	cur, exists, err := launchconfig.Load(path)
	if err != nil {
		return fmt.Errorf("%w (fix or remove it)", err)
	}
	next := cur
	for _, u := range []struct {
		v   *string
		dst *string
	}{{upd.sshKeyRef, &next.SSHKeyRef}, {upd.sshAtkoKeyRef, &next.SSHAtkoKeyRef}, {upd.extraCA, &next.ExtraCACerts}} {
		if u.v != nil {
			*u.dst = *u.v
		}
	}
	if upd.githubRepos != nil {
		next.GitHubRepos = *upd.githubRepos
	}
	what := "exists "
	switch {
	case !exists:
		what = "created"
	case !next.Equal(cur):
		what = "updated"
	}
	if !exists || !next.Equal(cur) {
		if err := launchconfig.Save(path, next); err != nil {
			return err
		}
	}
	const label = launchconfig.FileName
	fmt.Fprintf(w, "  %-18s %s %s\n", label, what, path)
	show := func(key, v, unset string) {
		if v == "" {
			v = unset
		}
		fmt.Fprintf(w, "  %-18s   %-16s %s\n", "", key, v)
	}
	show("ssh_key_ref", next.SSHKeyRef, "(unset; give --ssh-key-ref)")
	show("ssh_atko_key_ref", next.SSHAtkoKeyRef, "(unset; give --ssh-atko-key-ref, or none)")
	show("extra_ca_certs", next.ExtraCACerts, "(none)")
	show("github_repos", strings.Join(next.GitHubRepos, ", "), "(none; give --github-repos to enable the GitHub-issue agent)")
	return nil
}

// setupPrintEnv implements `orch setup --print-env`.
func setupPrintEnv(sessionsRoot string, stdout, stderr io.Writer) int {
	dir, err := workingmanDirFor(sessionsRoot)
	if err != nil {
		fmt.Fprintf(stderr, "orch setup: %v\n", err)
		return 1
	}
	path := launchconfig.Path(dir)
	c, exists, err := launchconfig.Load(path)
	if err != nil {
		fmt.Fprintf(stderr, "orch setup: %v\n", err)
		return 1
	}
	if !exists {
		fmt.Fprintf(stderr, "orch setup: no %s; run orch setup\n", path)
	}
	if err := c.WriteEnv(stdout); err != nil {
		fmt.Fprintf(stderr, "orch setup: %v\n", err)
		return 1
	}
	return 0
}

// syncVault copies token into the vault (tokensync.Sync) and prints the
// outcome on the "vault" line.
func syncVault(w io.Writer, name, token string, deps setupDeps) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	v, err := deps.openVault(ctx, name)
	if err != nil {
		return err
	}
	res, err := tokensync.Sync(ctx, v, token, deps.restart)
	if err != nil {
		return err
	}
	fmt.Fprintf(w, "  %-18s %s %s/%s\n", "vault", res, name, tokensync.Key)
	return nil
}

func createdOrKept(created bool) string {
	if created {
		return "created"
	}
	return "exists "
}

// setupExtraCA writes caPath from --ca-file or the keychain, unless it
// already holds a valid bundle and force is unset. It reports whether caPath
// ends up holding a usable bundle.
func setupExtraCA(w io.Writer, caPath, caName, caFile string, force bool, keychain keychainExportFn, now time.Time) (bool, error) {
	const label = extraCAFile
	explicit := caName != "" || caFile != ""
	if caName == "" {
		caName = defaultCAName
	}

	var want []byte // the PEM we would write
	var source string
	if caFile != "" {
		data, err := os.ReadFile(caFile)
		if err != nil {
			return false, err
		}
		certs, err := parseCerts(data)
		if err != nil {
			return false, fmt.Errorf("%s: %w", caFile, err)
		}
		want, source = encodeCerts(certs), caFile
	} else {
		data, err := keychain(caName)
		if err != nil && !errors.Is(err, errNoKeychain) {
			return false, err
		}
		certs := selectByCN(data, caName, now)
		if len(certs) == 0 {
			if _, statErr := os.Stat(caPath); statErr == nil {
				// Nothing to export, but there is a bundle: keep it.
				return reportExisting(w, caPath, "kept; keychain has no "+fmt.Sprintf("%q", caName))
			}
			if explicit {
				if errors.Is(err, errNoKeychain) {
					return false, fmt.Errorf("%v; use --ca-file", err)
				}
				return false, fmt.Errorf("no keychain certificate with subject CN %q", caName)
			}
			fmt.Fprintf(w, "  %-18s skipped (no keychain certificate %q; use --ca-name or --ca-file if this network inspects TLS)\n", label, caName)
			return false, nil
		}
		want, source = encodeCerts(certs), "keychain "+fmt.Sprintf("%q", caName)
	}

	if existing, err := os.ReadFile(caPath); err == nil && !force {
		if _, loadErr := sbx.LoadExtraCA(caPath); loadErr == nil {
			if sameCerts(existing, want) {
				return reportExisting(w, caPath, "exists, matches "+source)
			}
			ok, _ := reportExisting(w, caPath, "kept; differs from "+source+" (use --force to replace)")
			return ok, nil
		}
		// An unusable file is replaced: nothing could have depended on it.
	}

	if err := writeFileAtomic(caPath, want, 0o644); err != nil {
		return false, err
	}
	return reportExisting(w, caPath, "wrote from "+source)
}

// reportExisting validates the bundle at path and prints one line per cert.
func reportExisting(w io.Writer, path, what string) (bool, error) {
	ca, err := sbx.LoadExtraCA(path)
	if err != nil {
		return false, err
	}
	fmt.Fprintf(w, "  %-18s %s %s\n", extraCAFile, what, path)
	for _, c := range ca.Certs {
		sum := sha256.Sum256(c.Raw)
		fmt.Fprintf(w, "  %-18s   %s, expires %s, sha256 %X\n", "", c.Subject.CommonName, c.NotAfter.Format("2006-01-02"), sum[:])
	}
	usable := true
	for _, warn := range ca.Warnings {
		fmt.Fprintf(w, "  %-18s   warning: %s\n", "", warn)
		if strings.HasPrefix(warn, "ERROR: ") {
			usable = false
		}
	}
	return usable, nil
}

// parseCerts reads PEM CERTIFICATE blocks, or a single DER certificate.
func parseCerts(data []byte) ([]*x509.Certificate, error) {
	var certs []*x509.Certificate
	rest := data
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			continue
		}
		c, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, err
		}
		certs = append(certs, c)
	}
	if len(certs) > 0 {
		return certs, nil
	}
	// Raw DER first: trimming could eat a signature's last byte.
	c, err := x509.ParseCertificate(data)
	if err != nil {
		c, err = x509.ParseCertificate(bytes.TrimSpace(data))
	}
	if err != nil {
		return nil, errors.New("no PEM certificate and not a DER certificate")
	}
	return []*x509.Certificate{c}, nil
}

// selectByCN keeps the certificates whose subject CN is exactly name, once
// each (a cert in several keychains is listed several times), dropping
// expired ones when a current one is there.
func selectByCN(data []byte, name string, now time.Time) []*x509.Certificate {
	all, err := parseCerts(data)
	if err != nil {
		return nil
	}
	seen := map[[32]byte]bool{}
	var current, expired []*x509.Certificate
	for _, c := range all {
		if c.Subject.CommonName != name {
			continue
		}
		sum := sha256.Sum256(c.Raw)
		if seen[sum] {
			continue
		}
		seen[sum] = true
		if now.After(c.NotAfter) {
			expired = append(expired, c)
		} else {
			current = append(current, c)
		}
	}
	if len(current) > 0 {
		return current
	}
	return expired
}

func encodeCerts(certs []*x509.Certificate) []byte {
	var b bytes.Buffer
	for _, c := range certs {
		_ = pem.Encode(&b, &pem.Block{Type: "CERTIFICATE", Bytes: c.Raw})
	}
	return b.Bytes()
}

// sameCerts reports whether two bundles hold the same certificates, in order,
// ignoring PEM formatting.
func sameCerts(a, b []byte) bool {
	ca, errA := parseCerts(a)
	cb, errB := parseCerts(b)
	if errA != nil || errB != nil || len(ca) != len(cb) {
		return false
	}
	for i := range ca {
		if !bytes.Equal(ca[i].Raw, cb[i].Raw) {
			return false
		}
	}
	return true
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(f.Name(), perm)
	}
	if err == nil {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		os.Remove(f.Name())
	}
	return err
}
