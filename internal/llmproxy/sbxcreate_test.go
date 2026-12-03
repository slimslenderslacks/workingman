package llmproxy

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// sbx-create.sh builds a sandbox's proxy URL with openssl; its token must be
// TokenFor's, byte for byte, for keys whose bytes include NUL, newline and
// high bytes, and for keys longer than KeySize (only the first KeySize
// count, as in LoadOrCreateKey).
func TestSbxCreateTokenMatchesTokenFor(t *testing.T) {
	for _, bin := range []string{"bash", "openssl", "od", "base64"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s not on PATH", bin)
		}
	}
	script, err := filepath.Abs(filepath.Join("..", "..", "sbx-create.sh"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	keys := map[string][]byte{
		"generated":  nil,
		"edge bytes": append([]byte{0, '\n', 0xff, ' ', '-', 0x80}, make([]byte, KeySize-6)...),
		"long":       []byte(strings.Repeat("k", KeySize) + "ignored tail"),
	}
	for name, key := range keys {
		path := filepath.Join(dir, strings.ReplaceAll(name, " ", "-"))
		if key == nil {
			k, err := LoadOrCreateKey(path)
			if err != nil {
				t.Fatal(err)
			}
			key = k
		} else if err := os.WriteFile(path, key, 0o600); err != nil {
			t.Fatal(err)
		}
		for _, sandbox := range []string{"acp-abc", "session-widget", "my.sbx-1"} {
			out, err := exec.Command("bash", script, "--print-llm-proxy-token", sandbox, path).CombinedOutput()
			if err != nil {
				t.Fatalf("%s: %v: %s", name, err, out)
			}
			if got, want := strings.TrimSpace(string(out)), TokenFor(key[:KeySize], sandbox); got != want {
				t.Errorf("%s/%s: sbx-create.sh token %q, TokenFor %q", name, sandbox, got, want)
			}
		}
	}
}
