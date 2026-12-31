package toolchain

import (
	"context"
	"errors"
	"reflect"
	"testing"
)

type fakeRun struct {
	calls [][]string
	out   string
	err   error
}

func (f *fakeRun) run(_ context.Context, name string, args ...string) ([]byte, error) {
	f.calls = append(f.calls, append([]string{name}, args...))
	return []byte(f.out), f.err
}

func TestResolverStoreHit(t *testing.T) {
	st := &Store{Dir: t.TempDir()}
	st.Record("img:1", true)
	f := &fakeRun{err: errors.New("must not run")}
	ok, err := (&RegistryResolver{Store: st, Run: f.run}).IsAvailable(context.Background(), "img:1")
	if !ok || err != nil || len(f.calls) != 0 {
		t.Fatalf("ok=%v err=%v calls=%v", ok, err, f.calls)
	}
}

func TestResolverRegistryHitRecords(t *testing.T) {
	st := &Store{Dir: t.TempDir()}
	f := &fakeRun{out: "{}"}
	r := &RegistryResolver{Store: st, Run: f.run}
	ok, err := r.IsAvailable(context.Background(), "img:1")
	if !ok || err != nil {
		t.Fatal(ok, err)
	}
	if want := [][]string{{"podman", "manifest", "inspect", "img:1"}}; !reflect.DeepEqual(f.calls, want) {
		t.Fatalf("calls %v", f.calls)
	}
	if p, _ := st.Pushed("img:1"); !p {
		t.Error("registry hit not recorded")
	}
	r.IsAvailable(context.Background(), "img:1")
	if len(f.calls) != 1 {
		t.Error("second lookup should hit the store")
	}
}

func TestResolverBuiltButNotPushedChecksRegistry(t *testing.T) {
	st := &Store{Dir: t.TempDir()}
	st.Record("img:1", false)
	f := &fakeRun{out: "Error: manifest unknown", err: errors.New("exit status 125")}
	ok, err := (&RegistryResolver{Store: st, Run: f.run}).IsAvailable(context.Background(), "img:1")
	if ok || err != nil || len(f.calls) != 1 {
		t.Fatalf("ok=%v err=%v calls=%v", ok, err, f.calls)
	}
}

func TestResolverMiss(t *testing.T) {
	f := &fakeRun{out: "Error: reading manifest 1 in docker.io/x/y: manifest unknown", err: errors.New("exit status 125")}
	ok, err := (&RegistryResolver{Run: f.run, Podman: "p"}).IsAvailable(context.Background(), "x/y:1")
	if ok || err != nil {
		t.Fatal(ok, err)
	}
	if f.calls[0][0] != "p" {
		t.Error("Podman override ignored")
	}
}

func TestResolverOtherFailureIsError(t *testing.T) {
	f := &fakeRun{out: "dial tcp: i/o timeout", err: errors.New("exit status 125")}
	ok, err := (&RegistryResolver{Run: f.run}).IsAvailable(context.Background(), "x:1")
	if ok || err == nil {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
}

func TestResolverCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	f := &fakeRun{err: errors.New("killed")}
	if _, err := (&RegistryResolver{Run: f.run}).IsAvailable(ctx, "x:1"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
