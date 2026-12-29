package toolchain

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

const storeFile = "images.json"

// Entry records one image the daemon built or pushed.
type Entry struct {
	Ref    string    `json:"ref"`
	Pushed bool      `json:"pushed"`
	At     time.Time `json:"at"`
}

// Store records built and pushed image refs on local disk, in Dir/images.json.
// Writes are atomic (temp file and rename). Safe for concurrent use within a
// process.
type Store struct {
	Dir string

	mu sync.Mutex
}

type storeData struct {
	Images map[string]Entry `json:"images"`
}

func (s *Store) path() string { return filepath.Join(s.Dir, storeFile) }

func (s *Store) load() (storeData, error) {
	d := storeData{Images: map[string]Entry{}}
	data, err := os.ReadFile(s.path())
	if errors.Is(err, fs.ErrNotExist) {
		return d, nil
	}
	if err != nil {
		return d, fmt.Errorf("toolchain: %w", err)
	}
	if err := json.Unmarshal(data, &d); err != nil {
		return d, fmt.Errorf("toolchain: %s: %w", s.path(), err)
	}
	if d.Images == nil {
		d.Images = map[string]Entry{}
	}
	return d, nil
}

// Record notes that ref was built, and whether it has been pushed.
func (s *Store) Record(ref string, pushed bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, err := s.load()
	if err != nil {
		return err
	}
	d.Images[ref] = Entry{Ref: ref, Pushed: pushed, At: time.Now().UTC()}
	data, err := json.MarshalIndent(d, "", "  ")
	if err != nil {
		return fmt.Errorf("toolchain: %w", err)
	}
	if err := os.MkdirAll(s.Dir, 0o755); err != nil {
		return fmt.Errorf("toolchain: %w", err)
	}
	tmp, err := os.CreateTemp(s.Dir, storeFile+".tmp*")
	if err != nil {
		return fmt.Errorf("toolchain: %w", err)
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("toolchain: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("toolchain: %w", err)
	}
	if err := os.Rename(tmp.Name(), s.path()); err != nil {
		return fmt.Errorf("toolchain: %w", err)
	}
	return nil
}

// Lookup returns the entry for ref.
func (s *Store) Lookup(ref string) (Entry, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, err := s.load()
	if err != nil {
		return Entry{}, false, err
	}
	e, ok := d.Images[ref]
	return e, ok, nil
}

// Pushed reports whether ref is recorded as pushed to the registry.
func (s *Store) Pushed(ref string) (bool, error) {
	e, ok, err := s.Lookup(ref)
	return ok && e.Pushed, err
}

// List returns all entries sorted by ref.
func (s *Store) List() ([]Entry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, err := s.load()
	if err != nil {
		return nil, err
	}
	out := make([]Entry, 0, len(d.Images))
	for _, e := range d.Images {
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Ref < out[j].Ref })
	return out, nil
}
