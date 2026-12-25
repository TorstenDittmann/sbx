package api_test

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/TorstenDittmann/sbx/internal/config"
)

// publicPreview creates a sandbox with a public preview on port 3000 and
// returns the sandbox ID.
func publicPreview(t *testing.T, h *harness) string {
	t.Helper()
	var created struct {
		ID string `json:"id"`
	}
	decode(t, h.do(t, http.MethodPost, "/v1/sandboxes", h.key, map[string]any{"image": "alpine:3.20"}), &created)
	resp := h.do(t, http.MethodPost, "/v1/sandboxes/"+created.ID+"/previews", h.key, map[string]any{"port": 3000, "public": true})
	if resp.StatusCode != http.StatusCreated {
		t.Fatal(resp.Status)
	}
	resp.Body.Close()
	return created.ID
}

// Path previews share the API and dashboard origin, so every response
// carries a CSP sandbox without allow-same-origin. Host previews have their
// own origin and are left alone.
func TestPathPreviewIsSandboxed(t *testing.T) {
	cfg := config.Default()
	cfg.Network.PreviewDomain = "sbx.example.com"
	h := newConfiguredHarness(t, cfg)
	id := publicPreview(t, h)

	resp, err := http.Get(h.srv.URL + "/p/" + id + "/3000/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	csp := strings.Join(resp.Header.Values("Content-Security-Policy"), ", ")
	if !strings.Contains(csp, "sandbox") || strings.Contains(csp, "allow-same-origin") {
		t.Fatalf("path preview CSP %q", csp)
	}

	req, _ := http.NewRequest(http.MethodGet, h.srv.URL+"/", nil)
	req.Host = "3000-sbx-" + strings.TrimPrefix(id, "sbx_") + ".sbx.example.com"
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if csp := resp.Header.Get("Content-Security-Policy"); csp != "" {
		t.Fatalf("host preview got CSP %q", csp)
	}
}

// A 101 handshake from the sandbox goes through the same header filter as
// any other response.
func TestPreviewUpgradeHeadersAreFiltered(t *testing.T) {
	h := newConfiguredHarness(t, config.Default())
	id := publicPreview(t, h)

	u, _ := url.Parse(h.srv.URL)
	conn, err := net.Dial("tcp", u.Host)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprintf(conn, "GET /p/%s/3000/upgrade HTTP/1.1\r\nHost: %s\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n", id, u.Host)
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("status %s", resp.Status)
	}
	if got := resp.Header.Values("Set-Cookie"); len(got) != 0 {
		t.Fatalf("upgrade passed Set-Cookie %q", got)
	}
	if got := resp.Header.Get("Service-Worker-Allowed"); got != "" {
		t.Fatalf("upgrade passed Service-Worker-Allowed %q", got)
	}
	if got := resp.Header.Get("Keep-Alive"); got != "" {
		t.Fatalf("upgrade passed Keep-Alive %q", got)
	}
	if !strings.EqualFold(resp.Header.Get("Upgrade"), "websocket") {
		t.Fatalf("upgrade lost the Upgrade header: %v", resp.Header)
	}
}

// A browser that gives up on a preview whose app never answers must free
// the upstream connection and the preview stream slot.
func TestPreviewReleasesUpstreamWhenClientLeaves(t *testing.T) {
	h := newConfiguredHarness(t, config.Default())
	id := publicPreview(t, h)

	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, h.srv.URL+"/p/"+id+"/3000/hang", nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
	}()
	waitFor(t, func() bool { return h.docker.HungPreviews() == 1 })
	cancel()
	<-done
	waitFor(t, func() bool { return h.docker.HungPreviews() == 0 })
	if err := h.mgr.AcquirePreview(id); err != nil {
		t.Fatal(err)
	}
	h.mgr.ReleasePreview(id)
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
