package conciergetui

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/slimslenderslacks/work/internal/api"
	"github.com/slimslenderslacks/work/internal/terminal"
)

// runAsync starts Run with input from the returned writer, and returns a
// channel with its result.
func runAsync(ctx context.Context, c *fakeClient, stderr io.Writer) (*io.PipeWriter, <-chan error) {
	return runAsyncWith(ctx, c, Options{Stderr: stderr})
}

// runAsyncWith is runAsync with o's other fields.
func runAsyncWith(ctx context.Context, c *fakeClient, o Options) (*io.PipeWriter, <-chan error) {
	in, w := io.Pipe()
	o.Input, o.Output, o.NoAltScreen = in, io.Discard, true
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, c, o)
	}()
	return w, done
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func wait(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return")
		return nil
	}
}

func TestRunQuitUnsummons(t *testing.T) {
	c := &fakeClient{relay: newFakeRelay()}
	var stderr bytes.Buffer
	w, done := runAsync(context.Background(), c, &stderr)
	waitFor(t, "the relay dial", func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return len(c.dials) > 0 && c.attached
	})
	w.Write([]byte{0x03}) // ctrl+c at an idle prompt
	if err := wait(t, done); err != nil {
		t.Fatalf("Run: %v (stderr %q)", err, stderr.String())
	}
	if s, u := c.counts(); s != 1 || u != 1 {
		t.Errorf("summons %d, unsummons %d; want 1, 1", s, u)
	}
	c.relay.mu.Lock()
	closed := c.relay.closed
	c.relay.mu.Unlock()
	if !closed {
		t.Error("relay left open")
	}
}

func TestRunSignalUnsummons(t *testing.T) {
	c := &fakeClient{relay: newFakeRelay()}
	ctx, cancel := context.WithCancel(context.Background())
	_, done := runAsync(ctx, c, io.Discard)
	waitFor(t, "the summon", func() bool { s, _ := c.counts(); return s == 1 })
	cancel() // SIGINT / SIGTERM
	if err := wait(t, done); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if _, u := c.counts(); u != 1 {
		t.Errorf("unsummons %d, want 1", u)
	}
}

func TestRunSummonRefused(t *testing.T) {
	c := &fakeClient{summonErr: &api.StatusError{Status: http.StatusConflict, Msg: "concierge unavailable"}}
	_, done := runAsync(context.Background(), c, io.Discard)
	err := wait(t, done)
	if err == nil || !strings.Contains(err.Error(), "unavailable") {
		t.Fatalf("Run: %v", err)
	}
	if _, u := c.counts(); u != 0 {
		t.Errorf("unsummoned a refused summon (%d)", u)
	}
}

// Options.Placement goes with the summon.
func TestRunSummonsWithPlacement(t *testing.T) {
	c := &fakeClient{relay: newFakeRelay()}
	ctx, cancel := context.WithCancel(context.Background())
	_, done := runAsyncWith(ctx, c, Options{Stderr: io.Discard, Placement: terminal.PlacementTab})
	waitFor(t, "the summon", func() bool { s, _ := c.counts(); return s == 1 })
	cancel()
	if err := wait(t, done); err != nil {
		t.Fatalf("Run: %v", err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.placements) != 1 || c.placements[0] != terminal.PlacementTab {
		t.Errorf("summoned with %q, want tab", c.placements)
	}
}
