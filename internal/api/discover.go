package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// EnvDaemonsDir names the environment variable that overrides the daemon
// registry directory ([DaemonsDir]); tests point it at a temp dir.
const EnvDaemonsDir = "WORKINGMAN_DAEMONS_DIR"

// DaemonsSubdir is the registry directory's name under the workingman
// directory (~/.workingman).
const DaemonsSubdir = "daemons"

// ProbeTimeout is how long [Discover] waits for a listener to answer.
const ProbeTimeout = time.Second

// DaemonsDir is the per-user registry every daemon with an API listener
// records itself in: $WORKINGMAN_DAEMONS_DIR when set, else
// ~/.workingman/daemons. It is fixed, whatever --sessions-root or
// --api-listen a daemon was started with, so one directory lists them all.
func DaemonsDir() (string, error) {
	if d := strings.TrimSpace(os.Getenv(EnvDaemonsDir)); d != "" {
		return filepath.Abs(d)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("api: resolve home dir: %w", err)
	}
	return filepath.Join(home, ".workingman", DaemonsSubdir), nil
}

// Daemon is a running daemon's discovery record, as written to the
// registry by [Server.Start] and returned by [Discover].
type Daemon struct {
	PID int `json:"pid"`
	// Mode is the listener's binding, "unix" or "loopback" ("" for a
	// legacy listener found without a record).
	Mode Mode `json:"mode,omitempty"`
	// Addr is the socket path or host:port, what [Client.Addr] takes.
	Addr string `json:"addr"`
	// TokenPath is the bearer token file ([ResolveToken]'s tokenFile).
	TokenPath    string    `json:"token_path,omitempty"`
	Roots        []string  `json:"roots,omitempty"`
	SessionsRoot string    `json:"sessions_root,omitempty"`
	StartedAt    time.Time `json:"started_at"`
	// Version is the orch build serving the API.
	Version string `json:"version,omitempty"`
	// Record is the registry file this came from; "" for the legacy
	// default listener answering without one.
	Record string `json:"-"`
}

// recordName is the registry file name for a listener of this process on
// addr. The address hash keeps two servers in one process (tests) apart.
func recordName(pid int, addr string) string {
	sum := sha256.Sum256([]byte(addr))
	return strconv.Itoa(pid) + "-" + hex.EncodeToString(sum[:4]) + ".json"
}

// writeRecord writes d into dir (created 0700) as a 0600 file, atomically,
// and returns its path.
func writeRecord(dir string, d Daemon) (string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("api: registry: %w", err)
	}
	// MkdirAll leaves an existing directory's mode alone.
	if err := os.Chmod(dir, 0o700); err != nil {
		return "", fmt.Errorf("api: registry: %w", err)
	}
	body, err := json.MarshalIndent(d, "", "  ")
	if err != nil {
		return "", fmt.Errorf("api: registry: %w", err)
	}
	f, err := os.CreateTemp(dir, ".record-*")
	if err != nil {
		return "", fmt.Errorf("api: registry: %w", err)
	}
	tmp := f.Name()
	_, err = f.Write(append(body, '\n'))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(tmp, 0o600)
	}
	path := filepath.Join(dir, recordName(d.PID, d.Addr))
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		os.Remove(tmp)
		return "", fmt.Errorf("api: registry: %w", err)
	}
	return path, nil
}

// readRecords reads every record in dir. A missing dir is no records; a
// file that does not parse is skipped (it cannot be proven dead).
func readRecords(dir string) ([]Daemon, error) {
	ents, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("api: registry: %w", err)
	}
	var out []Daemon
	for _, e := range ents {
		name := e.Name()
		if e.IsDir() || strings.HasPrefix(name, ".") || filepath.Ext(name) != ".json" {
			continue
		}
		path := filepath.Join(dir, name)
		b, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var d Daemon
		if json.Unmarshal(b, &d) != nil || d.Addr == "" {
			continue
		}
		d.Record = path
		out = append(out, d)
	}
	return out, nil
}

// pidAlive reports whether a process with pid exists. EPERM means it does,
// owned by someone else.
func pidAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// DiscoverOptions tunes [DiscoverWith].
type DiscoverOptions struct {
	// Dir is the registry directory; "" is [DaemonsDir].
	Dir string
	// Legacy is a workingman directory whose default listener
	// ([ResolveAddr]) is a candidate even without a record; "" skips it.
	Legacy string
	// Timeout bounds each probe; <= 0 is [ProbeTimeout].
	Timeout time.Duration
}

// Discover lists the daemons running on this machine whose API answers:
// the registry's records ([DaemonsDir]) and the legacy default listener of
// ~/.workingman (or of the registry's parent directory when
// $WORKINGMAN_DAEMONS_DIR is set). See [DiscoverWith].
func Discover(ctx context.Context) ([]Daemon, error) {
	dir, err := DaemonsDir()
	if err != nil {
		return nil, err
	}
	return DiscoverWith(ctx, DiscoverOptions{Dir: dir, Legacy: filepath.Dir(dir)})
}

// DiscoverWith lists live daemons. A record whose pid is dead, or whose
// unix socket is gone, is provably stale and is deleted. A record whose
// listener does not answer GET /status within the timeout is left alone
// but not returned. Any HTTP answer, a 401 included, proves the listener
// is alive. The legacy listener counts when it answers and no record names
// its address. Results are de-duplicated by address and sorted by start
// time, then address.
func DiscoverWith(ctx context.Context, o DiscoverOptions) ([]Daemon, error) {
	if o.Dir == "" {
		dir, err := DaemonsDir()
		if err != nil {
			return nil, err
		}
		o.Dir = dir
	}
	if o.Timeout <= 0 {
		o.Timeout = ProbeTimeout
	}
	recs, err := readRecords(o.Dir)
	if err != nil {
		return nil, err
	}
	var cands []Daemon
	for _, d := range recs {
		if !pidAlive(d.PID) || (d.Mode == ModeUnix && socketGone(d.Addr)) {
			os.Remove(d.Record)
			continue
		}
		cands = append(cands, d)
	}
	if o.Legacy != "" {
		addr := ResolveAddr(o.Legacy)
		d := Daemon{Addr: addr}
		if isUnixAddr(addr) {
			d.Mode, d.TokenPath = ModeUnix, TokenPath(o.Legacy)
		}
		cands = append(cands, d)
	}

	alive := make([]bool, len(cands))
	var wg sync.WaitGroup
	for i := range cands {
		wg.Add(1)
		go func() {
			defer wg.Done()
			alive[i] = probe(ctx, &cands[i], o.Timeout)
		}()
	}
	wg.Wait()

	seen := map[string]int{}
	var out []Daemon
	for i, d := range cands {
		if !alive[i] {
			continue
		}
		key := addrKey(d.Addr)
		if j, ok := seen[key]; ok {
			// A record beats the legacy candidate; of two records, the
			// newer one is the listener now on the address.
			if prev := out[j]; prev.Record == "" || (d.Record != "" && d.StartedAt.After(prev.StartedAt)) {
				out[j] = d
			}
			continue
		}
		seen[key] = len(out)
		out = append(out, d)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].StartedAt.Equal(out[j].StartedAt) {
			return out[i].StartedAt.Before(out[j].StartedAt)
		}
		return out[i].Addr < out[j].Addr
	})
	return out, nil
}

func isUnixAddr(addr string) bool { return strings.Contains(addr, "/") }

// addrKey is addr in the form two spellings of one listener share.
func addrKey(addr string) string {
	if isUnixAddr(addr) {
		return filepath.Clean(addr)
	}
	return addr
}

func socketGone(path string) bool {
	_, err := os.Lstat(path)
	return errors.Is(err, fs.ErrNotExist)
}

// probe asks d's listener for GET /status, with d's token when its token
// file is readable. A 200 fills in what the record lacks (the legacy
// candidate's pid, roots, ...); any HTTP response means alive.
func probe(ctx context.Context, d *Daemon, timeout time.Duration) bool {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	tr := &http.Transport{DisableKeepAlives: true, Proxy: nil}
	if isUnixAddr(d.Addr) {
		sock := d.Addr
		tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			var nd net.Dialer
			return nd.DialContext(ctx, "unix", sock)
		}
	}
	defer tr.CloseIdleConnections()
	c := &Client{Addr: d.Addr, HTTP: &http.Client{Transport: tr}}
	if d.TokenPath != "" {
		c.Token, _ = ReadToken(d.TokenPath)
	}
	var st struct {
		Version string `json:"version"`
		Daemon  struct {
			PID          int       `json:"pid"`
			StartedAt    time.Time `json:"started_at"`
			SessionsRoot string    `json:"sessions_root"`
			Roots        []string  `json:"roots"`
		} `json:"daemon"`
		API APIInfo `json:"api"`
	}
	err := c.Get(ctx, Prefix+"/status", &st)
	var se *StatusError
	if err != nil {
		return errors.As(err, &se)
	}
	if d.PID == 0 {
		d.PID = st.Daemon.PID
	}
	if d.Mode == "" {
		d.Mode = Mode(st.API.Binding)
	}
	if d.Version == "" {
		d.Version = st.Version
	}
	if d.StartedAt.IsZero() {
		d.StartedAt = st.Daemon.StartedAt
	}
	if d.SessionsRoot == "" {
		d.SessionsRoot = st.Daemon.SessionsRoot
	}
	if d.Roots == nil {
		d.Roots = st.Daemon.Roots
	}
	return true
}
