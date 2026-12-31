package toolchain

import (
	"os"
	"path/filepath"
	"testing"
)

func TestStoreRoundTrip(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "nested", "state")
	s := &Store{Dir: dir}
	if ok, err := s.Pushed("a"); ok || err != nil {
		t.Fatalf("empty store: %v %v", ok, err)
	}
	if err := s.Record("a", false); err != nil {
		t.Fatal(err)
	}
	if err := s.Record("b", true); err != nil {
		t.Fatal(err)
	}
	// A fresh Store on the same dir sees the records.
	s2 := &Store{Dir: dir}
	if ok, _ := s2.Pushed("a"); ok {
		t.Error("a is built, not pushed")
	}
	if ok, _ := s2.Pushed("b"); !ok {
		t.Error("b should be pushed")
	}
	if err := s2.Record("a", true); err != nil {
		t.Fatal(err)
	}
	if ok, _ := s.Pushed("a"); !ok {
		t.Error("a should now be pushed")
	}
	l, err := s.List()
	if err != nil || len(l) != 2 || l[0].Ref != "a" {
		t.Fatalf("%v %v", l, err)
	}
	ents, _ := os.ReadDir(dir)
	if len(ents) != 1 {
		t.Errorf("temp files left behind: %v", ents)
	}
}

func TestStoreCorrupt(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, storeFile), []byte("{nope"), 0o644)
	if _, err := (&Store{Dir: dir}).Pushed("a"); err == nil {
		t.Error("corrupt store not reported")
	}
}
