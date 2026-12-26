package api_test

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/TorstenDittmann/sbx/internal/config"
)

// /metrics lists every sandbox id on the node, so it needs the metrics
// token or an admin key unless auth.public_metrics is set.
func TestMetricsNeedAuth(t *testing.T) {
	cfg := config.Default()
	cfg.Auth.MetricsToken = "scrape-secret"
	h := newConfiguredHarness(t, cfg)
	reader := h.newKey(t, map[string]any{"name": "reader", "scopes": []string{"read"}})

	get := func(bearer string) (int, string) {
		t.Helper()
		resp := h.do(t, http.MethodGet, "/metrics", bearer, nil)
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	for name, bearer := range map[string]string{
		"no auth": "", "wrong token": "nope", "read-only key": reader.Key,
	} {
		if code, _ := get(bearer); code != http.StatusUnauthorized {
			t.Fatalf("%s: %d, want 401", name, code)
		}
	}
	for name, bearer := range map[string]string{"metrics token": "scrape-secret", "admin key": h.key} {
		if code, body := get(bearer); code != http.StatusOK || !strings.Contains(body, "sbx_sandboxes") {
			t.Fatalf("%s: %d %s", name, code, body)
		}
	}

	cfg = config.Default()
	cfg.Auth.PublicMetrics = true
	open := newConfiguredHarness(t, cfg)
	resp := open.do(t, http.MethodGet, "/metrics", "", nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("public_metrics: %s", resp.Status)
	}
}
