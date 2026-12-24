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
