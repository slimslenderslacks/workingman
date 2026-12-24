package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
)

type fakePromptsSource struct {
	fakeSource
}

func (fakePromptsSource) PromptResolution(context.Context) (any, error) {
	return map[string]any{"layers": []string{"/p", "embedded@dev"}}, nil
}

// GET /prompts serves the source's prompt resolution, and is a 503 for a
// source without a prompt store. It is read-only.
func TestPromptsEndpoint(t *testing.T) {
	for _, c := range []struct {
		name string
		src  Source
		want int
	}{
		{"prompts", &fakePromptsSource{}, http.StatusOK},
		{"none", &fakeSource{}, http.StatusServiceUnavailable},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, tok := newTestServer(t, c.src)
			ts := httptest.NewServer(s.Handler(""))
			t.Cleanup(ts.Close)
			u, _ := url.Parse(ts.URL)
			cl := &Client{Addr: "localhost:" + u.Port(), Token: tok}
			var got struct {
				Layers []string `json:"layers"`
			}
			err := cl.Get(context.Background(), Prefix+"/prompts", &got)
			if c.want == http.StatusOK {
				if err != nil || len(got.Layers) != 2 || got.Layers[0] != "/p" {
					t.Fatalf("GET /prompts = %+v, %v", got, err)
				}
				if err := cl.Do(context.Background(), http.MethodPost, Prefix+"/prompts", nil, nil); err == nil {
					t.Error("POST /prompts succeeded")
				}
				return
			}
			var se *StatusError
			if !errors.As(err, &se) || se.Status != c.want {
				t.Fatalf("GET /prompts err = %v, want status %d", err, c.want)
			}
		})
	}
}

type fakeReloadSource struct {
	fakeSource
	got []PromptReloadRequest
}

func (f *fakeReloadSource) ReloadPrompts(_ context.Context, _ WriteRequest, req PromptReloadRequest) (WriteResult, error) {
	f.got = append(f.got, req)
	return WriteResult{Body: map[string]any{"sessions": []any{}}, Path: "prompts"}, nil
}

// POST /prompts/reload hands the source a checked request; a bad policy is a
// 400 and a source that reloads nothing a 503.
func TestPromptReloadEndpoint(t *testing.T) {
	src := &fakeReloadSource{}
	for _, c := range []struct {
		name string
		src  Source
		req  PromptReloadRequest
		want int
	}{
		{"reload", src, PromptReloadRequest{Kind: " workingman ", Policy: " Restart"}, http.StatusAccepted},
		{"bad policy", src, PromptReloadRequest{Policy: "sometimes"}, http.StatusBadRequest},
		{"none", &fakeSource{}, PromptReloadRequest{}, http.StatusServiceUnavailable},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, tok := newTestServer(t, c.src)
			ts := httptest.NewServer(s.Handler(""))
			t.Cleanup(ts.Close)
			u, _ := url.Parse(ts.URL)
			cl := &Client{Addr: "localhost:" + u.Port(), Token: tok}
			res, err := cl.ReloadPrompts(context.Background(), c.req)
			if c.want == http.StatusAccepted {
				if err != nil || res.Status != c.want {
					t.Fatalf("POST /prompts/reload = %+v, %v", res, err)
				}
				return
			}
			var se *StatusError
			if !errors.As(err, &se) || se.Status != c.want {
				t.Fatalf("POST /prompts/reload err = %v, want status %d", err, c.want)
			}
		})
	}
	if len(src.got) != 1 || src.got[0] != (PromptReloadRequest{Kind: "workingman", Policy: "restart"}) {
		t.Errorf("source got %+v", src.got)
	}
}
