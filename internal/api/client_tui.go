package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"net/url"
	"time"
)

// NewTUIClientID returns a random id for [Client.RegisterTUI]: one per TUI
// process.
func NewTUIClientID() string {
	b := make([]byte, 8)
	rand.Read(b)
	return "tui-" + hex.EncodeToString(b)
}

// RegisterTUI reports the terminal the TUI runs in under id: POST
// /tui-clients. The lease it returns must be renewed with [Client.RenewTUI]
// before it expires; [Client.AttachTUI] does both.
func (c *Client) RegisterTUI(ctx context.Context, id string, t TUITerminal) (TUILease, error) {
	var l TUILease
	err := c.Do(ctx, http.MethodPost, Prefix+"/tui-clients", TUIRegistration{ID: id, Terminal: t}, &l)
	return l, err
}

// RenewTUI renews id's lease: POST /tui-clients/{id}/heartbeat. A
// [StatusError] with Status 404 means the lease expired or was never taken,
// so the caller registers again.
func (c *Client) RenewTUI(ctx context.Context, id string) (TUILease, error) {
	var l TUILease
	err := c.Do(ctx, http.MethodPost, Prefix+"/tui-clients/"+url.PathEscape(id)+"/heartbeat", nil, &l)
	return l, err
}

// UnregisterTUI drops id's registration: DELETE /tui-clients/{id}. Dropping
// one that is not registered is a no-op.
func (c *Client) UnregisterTUI(ctx context.Context, id string) error {
	return c.Do(ctx, http.MethodDelete, Prefix+"/tui-clients/"+url.PathEscape(id), nil, nil)
}

// tuiUnregisterTimeout bounds AttachTUI's last DELETE, made after ctx is done.
const tuiUnregisterTimeout = 2 * time.Second

// AttachTUI keeps the TUI registered under id with terminal t until ctx is
// done: it registers, renews the lease at a third of its length, registers
// again when a renewal finds the lease gone (the daemon restarted, or the
// TUI was suspended past the TTL), and unregisters when ctx ends, returning
// nil. A failure that retrying may cure (the daemon is unreachable, a 5xx
// other than 503) is passed to onErr, when set, and retried at the next
// beat. A refusal that will not change — a 4xx, or a 503 from a daemon that
// keeps no TUI clients — is returned at once.
func (c *Client) AttachTUI(ctx context.Context, id string, t TUITerminal, onErr func(error)) error {
	interval := TUIHeartbeatInterval
	registered := false
	defer func() {
		if registered {
			uctx, cancel := context.WithTimeout(context.Background(), tuiUnregisterTimeout)
			defer cancel()
			_ = c.UnregisterTUI(uctx, id)
		}
	}()
	for {
		var (
			l   TUILease
			err error
		)
		if registered {
			l, err = c.RenewTUI(ctx, id)
			if statusIs(err, http.StatusNotFound) {
				registered = false
			}
		}
		if !registered {
			l, err = c.RegisterTUI(ctx, id, t)
			// A registration cut short by ctx may still have reached the
			// daemon, so it is unregistered like one that succeeded.
			if err == nil || ctx.Err() != nil {
				registered = true
			}
		}
		switch {
		case ctx.Err() != nil:
			return nil
		case err != nil && permanent(err):
			return err
		case err != nil:
			if onErr != nil {
				onErr(err)
			}
		case l.LeaseSeconds > 0:
			interval = max(time.Duration(l.LeaseSeconds)*time.Second/3, time.Second)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(interval):
		}
	}
}

func statusIs(err error, status int) bool {
	var se *StatusError
	return errors.As(err, &se) && se.Status == status
}

// permanent reports whether a TUI registration's error will not go away by
// retrying.
func permanent(err error) bool {
	var se *StatusError
	if !errors.As(err, &se) {
		return false
	}
	return (se.Status >= 400 && se.Status < 500 && se.Status != http.StatusTooManyRequests) || se.Status == http.StatusServiceUnavailable
}
