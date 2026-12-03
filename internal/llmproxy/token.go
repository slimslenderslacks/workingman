package llmproxy

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"regexp"
)

// KeySize is the length of the HMAC key, in bytes.
const KeySize = 32

// tokenLen is the token's length in base64url characters: 22 × 6 = 132
// bits of the HMAC, so at least 128.
const tokenLen = 22

// DefaultKeyPath is ~/.workingman/llm-proxy/key.
func DefaultKeyPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("llmproxy: resolve home dir: %w", err)
	}
	return filepath.Join(home, ".workingman", "llm-proxy", "key"), nil
}

// LoadOrCreateKey reads the HMAC key at path, creating KeySize random bytes
// (mode 0600, directory 0700) when the file does not exist. The key is kept
// on disk so URLs baked into existing sandboxes stay valid across daemon
// restarts; deleting it invalidates every one.
func LoadOrCreateKey(path string) ([]byte, error) {
	key, err := os.ReadFile(path)
	if err == nil {
		if len(key) < KeySize {
			return nil, fmt.Errorf("llmproxy: key %s is %d bytes, want %d; delete it to make a new one", path, len(key), KeySize)
		}
		return key[:KeySize], nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("llmproxy: read key: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("llmproxy: key dir: %w", err)
	}
	key = make([]byte, KeySize)
	if _, err := rand.Read(key); err != nil {
		return nil, fmt.Errorf("llmproxy: generate key: %w", err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if errors.Is(err, fs.ErrExist) {
			// Another process won the race; use its key.
			return LoadOrCreateKey(path)
		}
		return nil, fmt.Errorf("llmproxy: create key: %w", err)
	}
	if _, err := f.Write(key); err != nil {
		f.Close()
		return nil, fmt.Errorf("llmproxy: write key: %w", err)
	}
	if err := f.Close(); err != nil {
		return nil, fmt.Errorf("llmproxy: write key: %w", err)
	}
	return key, nil
}

// TokenFor is the sandbox's URL token:
// base64url(HMAC-SHA256(key, sandbox))[:22]. sbx-create.sh computes the same
// with `openssl dgst -sha256 -hmac`.
func TokenFor(key []byte, sandbox string) string {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(sandbox))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))[:tokenLen]
}

// VerifyToken reports, in constant time, whether token is sandbox's.
func VerifyToken(key []byte, sandbox, token string) bool {
	if len(key) == 0 {
		return false
	}
	return hmac.Equal([]byte(TokenFor(key, sandbox)), []byte(token))
}

// sandboxNameRE is what the proxy accepts as a sandbox name in its path:
// the characters of an RFC 1123 label (sbx.SanitizeName output), up to 63.
var sandboxNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]{0,62}$`)

// SandboxBaseURL is the ANTHROPIC_BASE_URL for sandbox:
// http://host.docker.internal:<port>/s/<sandbox>/<token>, where port is
// listen's. It is the only Go implementation of that URL.
func SandboxBaseURL(listen string, key []byte, sandbox string) (string, error) {
	if !sandboxNameRE.MatchString(sandbox) {
		return "", fmt.Errorf("llmproxy: sandbox name %q is not a valid sbx name", sandbox)
	}
	if listen == "" {
		listen = DefaultListen
	}
	_, port, err := net.SplitHostPort(listen)
	if err != nil || port == "" {
		return "", fmt.Errorf("llmproxy: listen address %q has no port", listen)
	}
	if len(key) == 0 {
		return "", errors.New("llmproxy: no HMAC key")
	}
	return "http://" + net.JoinHostPort(SandboxHost, port) + "/s/" + sandbox + "/" + TokenFor(key, sandbox), nil
}
