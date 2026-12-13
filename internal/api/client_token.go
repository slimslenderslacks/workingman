package api

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// EnvToken names the environment variable [ResolveToken] reads the bearer
// token from.
const EnvToken = "WORKINGMAN_API_TOKEN"

// ResolveToken finds the bearer token for a client of addr, from the first
// of: token itself, the token file tokenFile, $WORKINGMAN_API_TOKEN, and —
// when addr is a unix socket — the token file of the workingman directory
// the socket lives in ([TokenPath] of its directory). A named token file
// that cannot be read is an error, not a reason to look further.
func ResolveToken(token, tokenFile, addr string) (string, error) {
	if tok := strings.TrimSpace(token); tok != "" {
		return tok, nil
	}
	if tokenFile != "" {
		return ReadToken(tokenFile)
	}
	if tok := strings.TrimSpace(os.Getenv(EnvToken)); tok != "" {
		return tok, nil
	}
	if strings.Contains(addr, "/") {
		return ReadToken(TokenPath(filepath.Dir(addr)))
	}
	return "", fmt.Errorf("api: no token for %s: pass one, or set %s (see `orch api token`)", addr, EnvToken)
}
