package api_test

import (
	"net/http"
	"testing"

	"github.com/TorstenDittmann/sbx/internal/config"
)

// An anonymous visitor of a public preview may not wake a sleeping
// sandbox; a visitor with an API key may, and so may anyone once
// network.public_previews_wake is on.
func TestPublicPreviewDoesNotWakeForAnonymousVisitors(t *testing.T) {
	for _, wakeAll := range []bool{false, true} {
		cfg := config.Default()
		cfg.Network.PublicPreviewsWake = wakeAll
		h := newConfiguredHarness(t, cfg)
		var created struct {
			ID string `json:"id"`
		}
		decode(t, h.do(t, http.MethodPost, "/v1/sandboxes", h.key, map[string]any{
			"image": "alpine:3.20", "idle_timeout_seconds": 60, "idle_action": "pause",
		}), &created)
		resp := h.do(t, http.MethodPost, "/v1/sandboxes/"+created.ID+"/previews", h.key, map[string]any{"port": 3000, "public": true})
		if resp.StatusCode != http.StatusCreated {
			t.Fatal(resp.Status)
		}
		resp.Body.Close()
		status := func() string {
			var sb struct {
				Status string `json:"status"`
			}
			decode(t, h.do(t, http.MethodGet, "/v1/sandboxes/"+created.ID, h.key, nil), &sb)
			return sb.Status
		}
		pause := func() {
			resp := h.do(t, http.MethodPost, "/v1/sandboxes/"+created.ID+"/pause", h.key, nil)
			resp.Body.Close()
			if got := status(); got != "paused" {
				t.Fatalf("after pause: %s", got)
			}
		}
		url := h.srv.URL + "/p/" + created.ID + "/3000/"

		pause()
		resp, err := http.Get(url)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if !wakeAll {
			if resp.StatusCode != http.StatusServiceUnavailable || status() != "paused" {
				t.Fatalf("anonymous visit: %s, sandbox %s", resp.Status, status())
			}
		} else if status() != "running" {
			t.Fatalf("anonymous visit with public_previews_wake: %s, sandbox %s", resp.Status, status())
		}

		pause()
		req, _ := http.NewRequest(http.MethodGet, url, nil)
		req.Header.Set("Authorization", "Bearer "+h.key)
		resp, err = http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if status() != "running" {
			t.Fatalf("visit with an API key: %s, sandbox %s", resp.Status, status())
		}
	}
}
