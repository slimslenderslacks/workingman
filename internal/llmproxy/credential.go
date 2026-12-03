package llmproxy

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/slimslenderslacks/work/internal/onepassword"
)

// CredentialLoader returns the current gateway credential. Errors name the
// source, never the value.
type CredentialLoader func(ctx context.Context) (string, error)

// PassthroughRef is the --llm-proxy-credential-ref value that keeps the
// client's credential instead of setting one.
const PassthroughRef = "passthrough"

// ParseCredentialRef turns --llm-proxy-credential-ref (or
// --capsule-token-ref, which accepts the same forms minus passthrough) into
// a loader:
//
//   - op://vault/item/field — read with onepassword.Read through op, which
//     must be non-nil (a *onepassword.Client's Secrets());
//   - env:NAME — the daemon's environment variable NAME;
//   - file:PATH — the trimmed contents of PATH, which must be mode 0600 or
//     stricter;
//   - passthrough — passthrough is true and the loader is nil.
func ParseCredentialRef(ref string, op onepassword.Resolver) (load CredentialLoader, passthrough bool, err error) {
	ref = strings.TrimSpace(ref)
	switch {
	case ref == "":
		return nil, false, errors.New("llmproxy: no credential ref (want op://…, env:NAME, file:PATH or passthrough)")
	case ref == PassthroughRef:
		return nil, true, nil
	case strings.HasPrefix(ref, "op://"):
		if op == nil {
			return nil, false, fmt.Errorf("llmproxy: credential ref %s needs a 1Password client", ref)
		}
		return func(ctx context.Context) (string, error) {
			v, err := onepassword.Read(ctx, op, ref)
			if err != nil {
				return "", err
			}
			return nonEmpty(ref, v)
		}, false, nil
	case strings.HasPrefix(ref, "env:"):
		name := strings.TrimPrefix(ref, "env:")
		if name == "" {
			return nil, false, errors.New("llmproxy: credential ref env: needs a variable name")
		}
		return func(context.Context) (string, error) {
			return nonEmpty(ref, os.Getenv(name))
		}, false, nil
	case strings.HasPrefix(ref, "file:"):
		path := strings.TrimPrefix(ref, "file:")
		if path == "" {
			return nil, false, errors.New("llmproxy: credential ref file: needs a path")
		}
		return func(context.Context) (string, error) {
			fi, err := os.Stat(path)
			if err != nil {
				return "", fmt.Errorf("llmproxy: credential %s: %w", ref, err)
			}
			if fi.Mode().Perm()&0o077 != 0 {
				return "", fmt.Errorf("llmproxy: credential %s is mode %#o; it must be 0600", ref, fi.Mode().Perm())
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return "", fmt.Errorf("llmproxy: credential %s: %w", ref, err)
			}
			return nonEmpty(ref, string(data))
		}, false, nil
	}
	return nil, false, fmt.Errorf("llmproxy: credential ref %q: want op://…, env:NAME, file:PATH or passthrough", ref)
}

func nonEmpty(ref, v string) (string, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return "", fmt.Errorf("llmproxy: credential %s is empty", ref)
	}
	return v, nil
}
