// Package api is the /v1 HTTP server.
package api

import (
	"bufio"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/TorstenDittmann/sbx/internal/core"
	"github.com/TorstenDittmann/sbx/internal/dashboard"
	"github.com/TorstenDittmann/sbx/internal/driver"
	"github.com/TorstenDittmann/sbx/internal/id"
	"github.com/TorstenDittmann/sbx/internal/store"
	"github.com/TorstenDittmann/sbx/internal/version"
)

type contextKey int

const actorKey contextKey = 1

type principal struct {
	actor core.Actor
	key   store.APIKey
}

// Server serves the sbx HTTP API.
type Server struct {
	mgr  *core.Manager
	log  *slog.Logger
	spec []byte
	lim  *limiter
	// revokeMu makes counting admin keys and revoking one a single step,
	// so two concurrent revokes cannot remove the last two admin keys.
	revokeMu sync.Mutex
}

// New returns a server. spec is the OpenAPI document served at /openapi.yaml.
func New(mgr *core.Manager, log *slog.Logger, spec []byte) *Server {
	if log == nil {
		log = slog.Default()
	}
	return &Server{mgr: mgr, log: log, spec: spec, lim: newLimiter(mgr.Config().Limits.RequestsPerMinute)}
}

// Handler is the root HTTP handler.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.root)
	mux.HandleFunc("GET /healthz", s.health)
	mux.HandleFunc("GET /readyz", s.ready)
	mux.HandleFunc("GET /metrics", s.metrics)
	mux.HandleFunc("GET /openapi.yaml", s.openapi)
	if s.mgr.Config().Dashboard {
		mux.Handle("GET "+dashboard.Prefix, dashboard.Handler())
		mux.Handle("GET /ui", http.RedirectHandler(dashboard.Prefix, http.StatusMovedPermanently))
	}

	mux.HandleFunc("POST /v1/keys", s.auth("admin", s.createKey))
	mux.HandleFunc("GET /v1/keys", s.auth("admin", s.listKeys))
	mux.HandleFunc("GET /v1/keys/{id}", s.auth("admin", s.getKey))
	mux.HandleFunc("DELETE /v1/keys/{id}", s.auth("admin", s.revokeKey))
	mux.HandleFunc("PUT /v1/keys/{id}/registries", s.auth("admin", s.setKeyRegistries))
	mux.HandleFunc("PUT /v1/keys/{id}/quota", s.auth("admin", s.setKeyQuota))
	mux.HandleFunc("GET /v1/me", s.auth("read", s.me))

	mux.HandleFunc("GET /v1/backends", s.auth("read", s.listBackends))
	mux.HandleFunc("GET /v1/templates", s.auth("read", s.listTemplates))
	mux.HandleFunc("POST /v1/templates", s.auth("admin", s.createTemplate))
	mux.HandleFunc("DELETE /v1/templates/{name}", s.auth("admin", s.deleteTemplate))
	mux.HandleFunc("POST /v1/builds", s.auth("sandbox", s.createBuild))

	mux.HandleFunc("POST /v1/volumes", s.auth("sandbox", s.createVolume))
	mux.HandleFunc("GET /v1/volumes", s.auth("read", s.listVolumes))
	mux.HandleFunc("GET /v1/volumes/{id}", s.auth("read", s.getVolume))
	mux.HandleFunc("DELETE /v1/volumes/{id}", s.auth("sandbox", s.deleteVolume))

	mux.HandleFunc("GET /v1/events", s.auth("read", s.streamEvents))

	mux.HandleFunc("POST /v1/webhooks", s.auth("sandbox", s.createWebhook))
	mux.HandleFunc("GET /v1/webhooks", s.auth("sandbox", s.listWebhooks))
	mux.HandleFunc("GET /v1/webhooks/{id}", s.auth("sandbox", s.getWebhook))
	mux.HandleFunc("PATCH /v1/webhooks/{id}", s.auth("sandbox", s.updateWebhook))
	mux.HandleFunc("DELETE /v1/webhooks/{id}", s.auth("sandbox", s.deleteWebhook))
	mux.HandleFunc("POST /v1/webhooks/{id}/rotate-secret", s.auth("sandbox", s.rotateWebhookSecret))
	mux.HandleFunc("POST /v1/webhooks/{id}/test", s.auth("sandbox", s.testWebhook))

	mux.HandleFunc("POST /v1/sandboxes", s.auth("sandbox", s.createSandbox))
	mux.HandleFunc("GET /v1/sandboxes", s.auth("read", s.listSandboxes))
	mux.HandleFunc("GET /v1/sandboxes/{id}", s.auth("read", s.getSandbox))
	mux.HandleFunc("DELETE /v1/sandboxes/{id}", s.auth("sandbox", s.deleteSandbox))
	mux.HandleFunc("POST /v1/sandboxes/{id}/timeout", s.auth("sandbox", s.timeoutSandbox))
	mux.HandleFunc("PUT /v1/sandboxes/{id}/secrets", s.auth("sandbox", s.setSecrets))
	mux.HandleFunc("PATCH /v1/sandboxes/{id}/network", s.auth("sandbox", s.updateNetwork))
	mux.HandleFunc("POST /v1/sandboxes/{id}/pause", s.auth("sandbox", s.pauseSandbox))
	mux.HandleFunc("POST /v1/sandboxes/{id}/resume", s.auth("sandbox", s.resumeSandbox))
	mux.HandleFunc("POST /v1/sandboxes/{id}/snapshot", s.auth("sandbox", s.snapshotSandbox))
	mux.HandleFunc("POST /v1/sandboxes/{id}/exec", s.auth("sandbox", s.execSandbox))
	mux.HandleFunc("GET /v1/sandboxes/{id}/stats", s.auth("read", s.sandboxStats))

	mux.HandleFunc("POST /v1/sandboxes/{id}/processes", s.auth("sandbox", s.createProcess))
	mux.HandleFunc("GET /v1/sandboxes/{id}/processes", s.auth("read", s.listProcesses))
	mux.HandleFunc("GET /v1/sandboxes/{id}/processes/{procId}", s.auth("read", s.getProcess))
	mux.HandleFunc("DELETE /v1/sandboxes/{id}/processes/{procId}", s.auth("sandbox", s.deleteProcess))
	mux.HandleFunc("POST /v1/sandboxes/{id}/processes/{procId}/signal", s.auth("sandbox", s.signalProcess))
	mux.HandleFunc("POST /v1/sandboxes/{id}/processes/{procId}/stdin", s.auth("sandbox", s.processStdin))
	mux.HandleFunc("GET /v1/sandboxes/{id}/processes/{procId}/stream", s.auth("read", s.streamProcess))

	mux.HandleFunc("POST /v1/sandboxes/{id}/terminals", s.auth("sandbox", s.createTerminal))
	mux.HandleFunc("DELETE /v1/sandboxes/{id}/terminals/{termId}", s.auth("sandbox", s.deleteTerminal))
	mux.HandleFunc("POST /v1/sandboxes/{id}/terminals/{termId}/resize", s.auth("sandbox", s.resizeTerminal))
	mux.HandleFunc("GET /v1/sandboxes/{id}/terminals/{termId}/ws", s.auth("sandbox", s.terminalSocket))

	mux.HandleFunc("GET /v1/sandboxes/{id}/files", s.auth("read", s.listFiles))
	mux.HandleFunc("DELETE /v1/sandboxes/{id}/files", s.auth("sandbox", s.deleteFile))
	mux.HandleFunc("GET /v1/sandboxes/{id}/files/content", s.auth("read", s.downloadFile))
	mux.HandleFunc("PUT /v1/sandboxes/{id}/files/content", s.auth("sandbox", s.uploadFile))
	mux.HandleFunc("GET /v1/sandboxes/{id}/files/archive", s.auth("read", s.downloadArchive))
	mux.HandleFunc("POST /v1/sandboxes/{id}/files/archive", s.auth("sandbox", s.uploadArchive))
	mux.HandleFunc("GET /v1/sandboxes/{id}/files/stat", s.auth("read", s.statFile))
	mux.HandleFunc("POST /v1/sandboxes/{id}/files/mkdir", s.auth("sandbox", s.mkdir))
	mux.HandleFunc("GET /v1/sandboxes/{id}/files/watch", s.auth("read", s.watchFiles))

	mux.HandleFunc("POST /v1/sandboxes/{id}/previews", s.auth("sandbox", s.createPreview))
	mux.HandleFunc("GET /v1/sandboxes/{id}/previews", s.auth("read", s.listPreviews))
	mux.HandleFunc("DELETE /v1/sandboxes/{id}/previews/{previewId}", s.auth("sandbox", s.deletePreview))
	mux.HandleFunc("/v1/sandboxes/{id}/previews/{previewId}/{$}", s.auth("sandbox", s.proxyPreview))
	mux.HandleFunc("/v1/sandboxes/{id}/previews/{previewId}/{path...}", s.auth("sandbox", s.proxyPreview))
	mux.HandleFunc("/p/{sandboxId}/{port}/{$}", s.proxyPublicPath)
	mux.HandleFunc("/p/{sandboxId}/{port}/{path...}", s.proxyPublicPath)

	return s.recover(s.logRequests(s.limitBody(s.routePreviewHost(mux))))
}

func (s *Server) root(w http.ResponseWriter, r *http.Request) {
	dash := s.mgr.Config().Dashboard
	// A browser landing on / wants the dashboard; API clients keep the JSON.
	if dash && strings.Contains(r.Header.Get("Accept"), "text/html") {
		http.Redirect(w, r, dashboard.Prefix, http.StatusFound)
		return
	}
	body := map[string]string{
		"name":    "sbx",
		"version": version.Version,
		"health":  "/healthz",
		"openapi": "/openapi.yaml",
		"docs":    "https://github.com/TorstenDittmann/sbx",
	}
	if dash {
		body["dashboard"] = dashboard.Prefix
	}
	writeJSON(w, http.StatusOK, body)
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	d, ok := s.mgr.Driver(s.mgr.Config().Backend)
	body := map[string]string{
		"status":  "ok",
		"version": version.Version,
		"backend": s.mgr.Config().Backend,
		"docker":  "ok",
	}
	if !ok {
		body["status"] = "degraded"
		body["docker"] = "backend not configured"
		writeJSON(w, http.StatusServiceUnavailable, body)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := d.Ping(ctx); err != nil {
		body["status"] = "degraded"
		body["docker"] = "unreachable"
		writeJSON(w, http.StatusServiceUnavailable, body)
		return
	}
	writeJSON(w, http.StatusOK, body)
}

func (s *Server) ready(w http.ResponseWriter, r *http.Request) {
	if !s.mgr.Ready() {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"status":  "starting",
			"version": version.Version,
			"backend": s.mgr.Config().Backend,
			"docker":  "starting",
		})
		return
	}
	s.health(w, r)
}

// metricsAllowed reports whether r may read /metrics: with
// auth.public_metrics, with auth.metrics_token as a bearer token, or with an
// admin API key.
func (s *Server) metricsAllowed(r *http.Request) bool {
	auth := s.mgr.Config().Auth
	if auth.PublicMetrics {
		return true
	}
	scheme, bearer, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	if auth.MetricsToken != "" && strings.EqualFold(scheme, "Bearer") &&
		subtle.ConstantTimeCompare([]byte(bearer), []byte(auth.MetricsToken)) == 1 {
		return true
	}
	key, err := s.authenticate(r)
	return err == nil && key.HasScope("admin")
}

func (s *Server) metrics(w http.ResponseWriter, r *http.Request) {
	if !s.metricsAllowed(r) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="sbx metrics"`)
		writeErr(w, http.StatusUnauthorized, "unauthorized", "metrics need auth.metrics_token or an admin API key (or set auth.public_metrics)")
		return
	}
	counts, err := s.mgr.Store().CountByStatus(r.Context())
	if err != nil {
		http.Error(w, "metrics unavailable", http.StatusInternalServerError)
		return
	}
	var b strings.Builder
	b.WriteString("# HELP sbx_info Build information.\n# TYPE sbx_info gauge\n")
	fmt.Fprintf(&b, "sbx_info{version=%q} 1\n", version.Version)
	b.WriteString("# HELP sbx_sandboxes Sandboxes by status.\n# TYPE sbx_sandboxes gauge\n")
	for _, status := range []string{"creating", "running", "paused", "hibernated", "stopped", "error"} {
		fmt.Fprintf(&b, "sbx_sandboxes{status=%q} %d\n", status, counts[status])
	}
	c := &s.mgr.Counts
	b.WriteString("# HELP sbx_sandbox_creates_total Sandboxes created.\n# TYPE sbx_sandbox_creates_total counter\n")
	fmt.Fprintf(&b, "sbx_sandbox_creates_total %d\n", c.Creates.Load())
	b.WriteString("# HELP sbx_sandbox_deletes_total Sandboxes deleted by API.\n# TYPE sbx_sandbox_deletes_total counter\n")
	fmt.Fprintf(&b, "sbx_sandbox_deletes_total %d\n", c.Deletes.Load())
	b.WriteString("# HELP sbx_sandbox_reaped_total Sandboxes stopped by the reaper.\n# TYPE sbx_sandbox_reaped_total counter\n")
	fmt.Fprintf(&b, "sbx_sandbox_reaped_total %d\n", c.Reaped.Load())
	b.WriteString("# HELP sbx_sandbox_idle_paused_total Idle sandboxes paused by the reaper.\n# TYPE sbx_sandbox_idle_paused_total counter\n")
	fmt.Fprintf(&b, "sbx_sandbox_idle_paused_total %d\n", c.IdlePaused.Load())
	b.WriteString("# HELP sbx_sandbox_hibernated_total Idle sandboxes hibernated to a snapshot by the reaper.\n# TYPE sbx_sandbox_hibernated_total counter\n")
	fmt.Fprintf(&b, "sbx_sandbox_hibernated_total %d\n", c.Hibernated.Load())
	b.WriteString("# HELP sbx_execs_total Completed exec calls.\n# TYPE sbx_execs_total counter\n")
	fmt.Fprintf(&b, "sbx_execs_total %d\n", c.Execs.Load())
	b.WriteString("# HELP sbx_exec_errors_total Failed exec calls.\n# TYPE sbx_exec_errors_total counter\n")
	fmt.Fprintf(&b, "sbx_exec_errors_total %d\n", c.ExecErrors.Load())
	b.WriteString("# HELP sbx_file_ops_total File operations.\n# TYPE sbx_file_ops_total counter\n")
	fmt.Fprintf(&b, "sbx_file_ops_total %d\n", c.FileOps.Load())
	b.WriteString("# HELP sbx_image_builds_total Template images built (cache misses).\n# TYPE sbx_image_builds_total counter\n")
	fmt.Fprintf(&b, "sbx_image_builds_total %d\n", c.Builds.Load())
	b.WriteString("# HELP sbx_image_gc_removed_total Unused template images removed.\n# TYPE sbx_image_gc_removed_total counter\n")
	fmt.Fprintf(&b, "sbx_image_gc_removed_total %d\n", c.ImagesGCed.Load())
	s.writeSandboxMetrics(r, &b)
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, b.String())
}

func (s *Server) openapi(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/yaml; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(s.spec)
}

func (s *Server) auth(scope string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key, err := s.authenticate(r)
		if err != nil {
			writeErr(w, http.StatusUnauthorized, "unauthorized", err.Error())
			return
		}
		if !key.HasScope(scope) {
			writeErr(w, http.StatusForbidden, "forbidden", "API key lacks the "+scope+" scope")
			return
		}
		if !s.lim.allow(key.ID) {
			writeErr(w, http.StatusTooManyRequests, "rate_limited", "too many requests")
			return
		}
		// last_used_at is coarse on purpose: a write per request would
		// serialize every call on the single SQLite connection.
		if now := time.Now().UTC(); key.LastUsedAt == nil || now.Sub(*key.LastUsedAt) >= time.Minute {
			_ = s.mgr.Store().TouchKey(r.Context(), key.ID, now)
		}
		p := principal{actor: actorOf(key), key: key}
		next(w, r.WithContext(context.WithValue(r.Context(), actorKey, p)))
	}
}

func (s *Server) authenticate(r *http.Request) (store.APIKey, error) {
	token := ""
	scheme, bearer, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	if ok && strings.EqualFold(scheme, "Bearer") {
		token = bearer
	}
	if token == "" {
		token = r.URL.Query().Get("access_token")
	}
	if token == "" {
		return store.APIKey{}, errors.New("missing bearer token")
	}
	if !strings.HasPrefix(token, "sbx_") {
		return store.APIKey{}, errors.New("invalid API key")
	}
	key, err := s.mgr.Store().KeyByHash(r.Context(), id.Hash(token))
	if errors.Is(err, store.ErrNotFound) {
		return store.APIKey{}, errors.New("invalid API key")
	}
	if err != nil {
		return store.APIKey{}, errors.New("invalid API key")
	}
	if !key.Usable(time.Now()) {
		return store.APIKey{}, errors.New("API key is revoked or expired")
	}
	return key, nil
}

// actorOf is the core caller for an authenticated key.
func actorOf(key store.APIKey) core.Actor {
	return core.Actor{
		KeyID: key.ID, Admin: key.Admin(), Project: key.Project, Quota: key.Quota,
		ReadOnly: !key.HasScope(store.ScopeSandbox),
	}
}

func actor(r *http.Request) core.Actor {
	p, _ := r.Context().Value(actorKey).(principal)
	return p.actor
}

func (s *Server) createKey(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name      string     `json:"name"`
		Scopes    []string   `json:"scopes"`
		ExpiresAt *time.Time `json:"expires_at"`
		Network   *struct {
			Mode       string    `json:"mode"`
			MaxMode    string    `json:"max_mode"`
			Allow      *[]string `json:"allow"`
			Deny       *[]string `json:"deny"`
			EgressKbps int       `json:"egress_kbps"`
			MaxConns   int       `json:"max_connections"`
		} `json:"network"`
		Registries []registryBody `json:"registries"`
		Project    string         `json:"project"`
		Quota      *quotaBody     `json:"quota"`
	}
	if err := decodeJSON(r, 1<<20, &body); err != nil {
		writeDecodeErr(w, err)
		return
	}
	registries, err := core.NormalizeRegistries(registryCreds(body.Registries))
	if err != nil {
		writeManager(w, err)
		return
	}
	var quota store.KeyQuota
	if body.Quota != nil {
		if quota, err = body.Quota.quota(); err != nil {
			writeErr(w, http.StatusBadRequest, "invalid", err.Error())
			return
		}
	}
	if body.Name == "" || len(body.Name) > 64 {
		writeErr(w, http.StatusBadRequest, "invalid", "name is required")
		return
	}
	if len(body.Scopes) == 0 {
		body.Scopes = []string{"sandbox"}
	}
	for _, scope := range body.Scopes {
		if !store.ValidScope(scope) {
			writeErr(w, http.StatusBadRequest, "invalid", "scopes must be admin, sandbox, or read")
			return
		}
	}
	if body.Project != "" {
		if !store.ValidProject(body.Project) {
			writeErr(w, http.StatusBadRequest, "invalid", "project must be 1 to 64 letters, digits, '.', '_' or '-', starting with a letter or digit")
			return
		}
		probe := store.APIKey{Scopes: body.Scopes}
		if probe.Admin() {
			writeErr(w, http.StatusBadRequest, "invalid", "admin keys see every project and cannot be bound to one")
			return
		}
	}
	var network store.KeyNetwork
	if body.Network != nil {
		network.Mode = body.Network.Mode
		network.MaxMode = body.Network.MaxMode
		network.Allow = body.Network.Allow
		network.Deny = body.Network.Deny
		network.EgressKbps = body.Network.EgressKbps
		network.MaxConns = body.Network.MaxConns
		if network.Mode != "" && network.Mode != "none" && network.Mode != "full" && network.Mode != "allow" {
			writeErr(w, http.StatusBadRequest, "invalid", "network.mode must be none, full, or allow")
			return
		}
		if !core.ValidMaxMode(network.MaxMode) {
			writeErr(w, http.StatusBadRequest, "invalid", "network.max_mode must be none, allow, or full")
			return
		}
		if network.MaxMode != "" && !core.ModeWithin(network.Mode, network.MaxMode) {
			writeErr(w, http.StatusBadRequest, "invalid", "network.mode cannot be looser than network.max_mode")
			return
		}
		if network.MaxMode == "allow" && (network.Allow == nil || len(*network.Allow) == 0) {
			writeErr(w, http.StatusBadRequest, "invalid", "network.max_mode allow requires an allow list")
			return
		}
		if network.EgressKbps < 0 || network.MaxConns < 0 {
			writeErr(w, http.StatusBadRequest, "invalid", "bandwidth and connection limits must be >= 0")
			return
		}
	}
	now := time.Now().UTC()
	var expires *time.Time
	if body.ExpiresAt != nil {
		if !body.ExpiresAt.After(now) {
			writeErr(w, http.StatusBadRequest, "invalid", "expires_at must be in the future")
			return
		}
		t := body.ExpiresAt.UTC()
		expires = &t
	}
	plain, hash, prefix := id.Key()
	key := store.APIKey{
		ID: id.RecordID(), Name: body.Name, Hash: hash, Prefix: prefix,
		Scopes: body.Scopes, Network: network, Registries: registries, CreatedAt: now, ExpiresAt: expires,
		Project: body.Project, Quota: quota,
	}
	if err := s.mgr.Store().CreateKey(r.Context(), key); err != nil {
		s.log.Error("create key", "err", err)
		writeErr(w, http.StatusInternalServerError, "internal", "could not create key")
		return
	}
	writeJSON(w, http.StatusCreated, keyJSON(key, plain))
}

func keyJSON(key store.APIKey, secret string) map[string]any {
	body := map[string]any{
		"id":         key.ID,
		"name":       key.Name,
		"prefix":     key.Prefix,
		"scopes":     key.Scopes,
		"created_at": key.CreatedAt,
		"network": map[string]any{
			"mode":            key.Network.Mode,
			"max_mode":        key.Network.MaxMode,
			"allow":           stringSlice(key.Network.Allow),
			"deny":            stringSlice(key.Network.Deny),
			"egress_kbps":     key.Network.EgressKbps,
			"max_connections": key.Network.MaxConns,
		},
	}
	body["project"] = key.Project
	body["quota"] = quotaJSON(key.Quota)
	// Registry secrets are write-only.
	regs := make([]map[string]any, 0, len(key.Registries))
	for _, reg := range key.Registries {
		entry := map[string]any{"server": reg.Server}
		if reg.Username != "" {
			entry["username"] = reg.Username
		}
		regs = append(regs, entry)
	}
	body["registries"] = regs
	if secret != "" {
		body["key"] = secret
	}
	if key.LastUsedAt != nil {
		body["last_used_at"] = key.LastUsedAt
	}
	if key.ExpiresAt != nil {
		body["expires_at"] = key.ExpiresAt
	}
	if key.RevokedAt != nil {
		body["revoked_at"] = key.RevokedAt
	}
	return body
}

type registryBody struct {
	Server        string `json:"server"`
	Username      string `json:"username"`
	Password      string `json:"password"`
	IdentityToken string `json:"identity_token"`
}

func registryCreds(in []registryBody) []store.RegistryCred {
	out := make([]store.RegistryCred, 0, len(in))
	for _, r := range in {
		out = append(out, store.RegistryCred{Server: r.Server, Username: r.Username, Password: r.Password, IdentityToken: r.IdentityToken})
	}
	return out
}

// setKeyRegistries replaces a key's registry credentials. An empty list
// removes them.
func (s *Server) setKeyRegistries(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Registries []registryBody `json:"registries"`
	}
	if err := decodeJSON(r, 1<<20, &body); err != nil {
		writeDecodeErr(w, err)
		return
	}
	registries, err := core.NormalizeRegistries(registryCreds(body.Registries))
	if err != nil {
		writeManager(w, err)
		return
	}
	st := s.mgr.Store()
	if err := st.SetKeyRegistries(r.Context(), r.PathValue("id"), registries); errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "not_found", "key not found")
		return
	} else if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", "could not update key")
		return
	}
	key, err := st.KeyByID(r.Context(), r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", "could not load key")
		return
	}
	writeJSON(w, http.StatusOK, keyJSON(key, ""))
}

type quotaBody struct {
	MaxSandboxes int     `json:"max_sandboxes"`
	MaxCPU       float64 `json:"max_cpu"`
	MaxMemoryMB  int     `json:"max_memory_mb"`
}

func (b quotaBody) quota() (store.KeyQuota, error) {
	if b.MaxSandboxes < 0 || b.MaxCPU < 0 || b.MaxMemoryMB < 0 {
		return store.KeyQuota{}, errors.New("quota values must be >= 0; 0 uses the server default")
	}
	return store.KeyQuota{MaxSandboxes: b.MaxSandboxes, MaxCPU: b.MaxCPU, MaxMemoryMB: b.MaxMemoryMB}, nil
}

func quotaJSON(q store.KeyQuota) map[string]any {
	return map[string]any{"max_sandboxes": q.MaxSandboxes, "max_cpu": q.MaxCPU, "max_memory_mb": q.MaxMemoryMB}
}

// setKeyQuota replaces a key's quota. Zero fields use the server default.
// Sandboxes already running are not stopped when a quota shrinks; the key
// cannot create more until it is back under the limit.
func (s *Server) setKeyQuota(w http.ResponseWriter, r *http.Request) {
	var body quotaBody
	if err := decodeJSON(r, 1<<16, &body); err != nil {
		writeDecodeErr(w, err)
		return
	}
	q, err := body.quota()
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid", err.Error())
		return
	}
	st := s.mgr.Store()
	if err := st.SetKeyQuota(r.Context(), r.PathValue("id"), q); errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "not_found", "key not found")
		return
	} else if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", "could not update key")
		return
	}
	key, err := st.KeyByID(r.Context(), r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", "could not load key")
		return
	}
	writeJSON(w, http.StatusOK, keyJSON(key, ""))
}

// me describes the calling key: its scopes, project, quota, and what its live
// sandboxes hold now, so a client can see its headroom before it creates.
func (s *Server) me(w http.ResponseWriter, r *http.Request) {
	p, _ := r.Context().Value(actorKey).(principal)
	u, err := s.mgr.Usage(r.Context(), p.actor)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", "could not load usage")
		return
	}
	body := keyJSON(p.key, "")
	// The effective sandbox limit, so the client need not know the server default.
	limits := quotaJSON(p.key.Quota)
	limits["max_sandboxes"] = s.mgr.MaxSandboxes(p.actor)
	body["limits"] = limits
	body["usage"] = map[string]any{"sandboxes": u.Sandboxes, "cpu": u.CPU, "memory_mb": u.MemoryMB}
	writeJSON(w, http.StatusOK, body)
}

func (s *Server) getKey(w http.ResponseWriter, r *http.Request) {
	key, err := s.mgr.Store().KeyByID(r.Context(), r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "not_found", "key not found")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", "could not load key")
		return
	}
	writeJSON(w, http.StatusOK, keyJSON(key, ""))
}

// revokeKey revokes a key. Sandboxes and volumes it owns are left in place
// for an admin to inspect or delete. The last usable admin key cannot be
// revoked, so the server never locks its operator out.
func (s *Server) revokeKey(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	st := s.mgr.Store()
	s.revokeMu.Lock()
	defer s.revokeMu.Unlock()
	key, err := st.KeyByID(ctx, r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, http.StatusNotFound, "not_found", "key not found")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", "could not load key")
		return
	}
	now := time.Now().UTC()
	if key.Admin() && key.Usable(now) {
		keys, err := st.ListKeys(ctx)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "internal", "could not list keys")
			return
		}
		admins := 0
		for _, k := range keys {
			if k.Admin() && k.Usable(now) {
				admins++
			}
		}
		if admins <= 1 {
			writeErr(w, http.StatusConflict, "conflict", "cannot revoke the last admin key")
			return
		}
	}
	if err := st.RevokeKey(ctx, key.ID, now); err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", "could not revoke key")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func stringSlice(v *[]string) []string {
	if v == nil {
		return []string{}
	}
	return *v
}

func (s *Server) listKeys(w http.ResponseWriter, r *http.Request) {
	keys, err := s.mgr.Store().ListKeys(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal", "could not list keys")
		return
	}
	out := make([]map[string]any, 0, len(keys))
	for _, k := range keys {
		out = append(out, keyJSON(k, ""))
	}
	writeJSON(w, http.StatusOK, map[string]any{"keys": out})
}

func (s *Server) listBackends(w http.ResponseWriter, r *http.Request) {
	items := s.mgr.ListBackends(r.Context())
	out := make([]any, 0, len(items))
	for _, item := range items {
		out = append(out, map[string]any{
			"name": item.Name, "available": item.Available, "detail": item.Detail,
			"isolation": item.Isolation, "pause": item.Pause, "snapshot": item.Snapshot,
			"exec": item.Exec, "pty": item.PTY, "files": item.Files, "watch": item.Watch,
			"preview": item.Preview, "networks": item.Networks, "requirements": item.Requirements,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"backends": out})
}

func (s *Server) listTemplates(w http.ResponseWriter, r *http.Request) {
	items, err := s.mgr.ListTemplates(r.Context())
	if err != nil {
		writeManager(w, err)
		return
	}
	out := make([]any, 0, len(items))
	for _, t := range items {
		out = append(out, templateJSON(t))
	}
	writeJSON(w, http.StatusOK, map[string]any{"templates": out})
}

func (s *Server) createTemplate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name         string            `json:"name"`
		Image        string            `json:"image"`
		Description  string            `json:"description"`
		CPU          float64           `json:"cpu"`
		MemoryMB     int               `json:"memory_mb"`
		DiskMB       int               `json:"disk_mb"`
		Env          map[string]string `json:"env"`
		Backend      string            `json:"backend"`
		Network      string            `json:"network"`
		Setup        []string          `json:"setup"`
		SetupTimeout int               `json:"setup_timeout_seconds"`
		Warm         int               `json:"warm"`
		Steps        []store.BuildStep `json:"steps"`
	}
	if err := decodeJSON(r, 1<<20, &body); err != nil {
		writeDecodeErr(w, err)
		return
	}
	t, err := s.mgr.CreateTemplate(r.Context(), actor(r), core.TemplateInput{
		Name: body.Name, Image: body.Image, Description: body.Description,
		CPU: body.CPU, MemoryMB: body.MemoryMB, DiskMB: body.DiskMB, Env: body.Env,
		Backend: body.Backend, Network: body.Network, Setup: body.Setup, SetupTimeout: body.SetupTimeout, Warm: body.Warm,
		Steps: body.Steps,
	})
	if err != nil {
		writeManager(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, templateJSON(t))
}

func (s *Server) createBuild(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Template string            `json:"template"`
		Image    string            `json:"image"`
		Steps    []store.BuildStep `json:"steps"`
		Backend  string            `json:"backend"`
	}
	if err := decodeJSON(r, 1<<20, &body); err != nil {
		writeDecodeErr(w, err)
		return
	}
	res, err := s.mgr.Build(r.Context(), actor(r), core.BuildInput{
		Template: body.Template, Image: body.Image, Steps: body.Steps, Backend: body.Backend,
	})
	if err != nil {
		writeManager(w, err)
		return
	}
	status := http.StatusCreated
	if res.Cached {
		status = http.StatusOK
	}
	writeJSON(w, status, map[string]any{
		"id": res.ID, "image": res.Image, "base": res.Base, "steps": stepsJSON(res.Steps),
		"cached": res.Cached, "duration_ms": res.Duration.Milliseconds(),
	})
}

func (s *Server) snapshotSandbox(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Template    string `json:"template"`
		Description string `json:"description"`
	}
	if err := decodeOptionalJSON(r, 1<<20, &body); err != nil {
		writeDecodeErr(w, err)
		return
	}
	res, err := s.mgr.Snapshot(r.Context(), actor(r), r.PathValue("id"), core.SnapshotInput{
		Template: body.Template, Description: body.Description,
	})
	if err != nil {
		writeManager(w, err)
		return
	}
	var tpl any
	if res.Template != nil {
		tpl = templateJSON(*res.Template)
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"id": res.ID, "image": res.Image, "sandbox_id": res.SandboxID, "base": res.Base,
		"workspace": res.Workspace, "template": tpl, "duration_ms": res.Duration.Milliseconds(),
	})
}

func (s *Server) createVolume(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Name     string `json:"name"`
		Backend  string `json:"backend"`
		IfExists string `json:"if_exists"`
	}
	if err := decodeJSON(r, 1<<20, &body); err != nil {
		writeDecodeErr(w, err)
		return
	}
	var vol store.Volume
	var err error
	created := true
	switch body.IfExists {
	case "", "error":
		vol, err = s.mgr.CreateVolume(r.Context(), actor(r), body.Name, body.Backend)
	case "reuse":
		vol, created, err = s.mgr.EnsureVolume(r.Context(), actor(r), body.Name, body.Backend)
	default:
		writeErr(w, http.StatusBadRequest, "invalid", "if_exists must be error or reuse")
		return
	}
	if err != nil {
		writeManager(w, err)
		return
	}
	status := http.StatusCreated
	if !created {
		status = http.StatusOK
	}
	writeJSON(w, status, volumeJSON(vol))
}

func (s *Server) listVolumes(w http.ResponseWriter, r *http.Request) {
	items, err := s.mgr.ListVolumes(r.Context(), actor(r))
	if err != nil {
		writeManager(w, err)
		return
	}
	out := make([]volumeResponse, 0, len(items))
	for _, vol := range items {
		out = append(out, volumeJSON(vol))
	}
	writeJSON(w, http.StatusOK, map[string]any{"volumes": out})
}

func (s *Server) getVolume(w http.ResponseWriter, r *http.Request) {
	vol, err := s.mgr.GetVolume(r.Context(), actor(r), r.PathValue("id"))
	if err != nil {
		writeManager(w, err)
		return
	}
	writeJSON(w, http.StatusOK, volumeJSON(vol))
}

func (s *Server) deleteVolume(w http.ResponseWriter, r *http.Request) {
	if err := s.mgr.DeleteVolume(r.Context(), actor(r), r.PathValue("id")); err != nil {
		writeManager(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) deleteTemplate(w http.ResponseWriter, r *http.Request) {
	if err := s.mgr.DeleteTemplate(r.Context(), r.PathValue("name")); err != nil {
		writeManager(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) createSandbox(w http.ResponseWriter, r *http.Request) {
	var body createRequest
	if err := decodeJSON(r, 1<<20, &body); err != nil {
		writeDecodeErr(w, err)
		return
	}
	in := core.CreateInput{
		Template: body.Template, Image: body.Image, CPU: body.CPU, MemoryMB: body.MemoryMB,
		DiskMB: body.DiskMB, PIDs: body.PIDs, TTLSeconds: body.TTLSeconds,
		IdleTimeoutSeconds: body.IdleTimeoutSeconds, IdleAction: body.IdleAction, Env: body.Env, Secrets: body.Secrets, Backend: body.Backend, Labels: body.Labels,
		Steps: body.Steps,
	}
	if body.Network != nil {
		in.Network = body.Network.Mode
		if body.Network.Allow != nil {
			in.HasAllow = true
			in.Allow = *body.Network.Allow
		}
		if body.Network.Deny != nil {
			in.HasDeny = true
			in.Deny = *body.Network.Deny
		}
		in.EgressKbps = body.Network.EgressKbps
		in.MaxConns = body.Network.MaxConns
	}
	for _, m := range body.Mounts {
		in.Mounts = append(in.Mounts, core.MountInput{VolumeID: m.VolumeID, Path: m.Path})
	}
	sb, err := s.mgr.Create(r.Context(), actor(r), in)
	if err != nil {
		writeManager(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, sandboxJSON(sb))
}

func (s *Server) listSandboxes(w http.ResponseWriter, r *http.Request) {
	labels, err := store.ParseLabelQuery(r.URL.Query()["label"])
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid", err.Error())
		return
	}
	items, err := s.mgr.List(r.Context(), actor(r), core.ListInput{
		Status: r.URL.Query().Get("status"), Backend: r.URL.Query().Get("backend"),
		Template: r.URL.Query().Get("template"), Query: r.URL.Query().Get("q"), Labels: labels,
	})
	if err != nil {
		writeManager(w, err)
		return
	}
	out := make([]sandboxResponse, 0, len(items))
	for _, sb := range items {
		out = append(out, sandboxJSON(sb))
	}
	writeJSON(w, http.StatusOK, map[string]any{"sandboxes": out})
}

func (s *Server) getSandbox(w http.ResponseWriter, r *http.Request) {
	sb, err := s.mgr.Get(r.Context(), actor(r), r.PathValue("id"))
	if err != nil {
		writeManager(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sandboxJSON(sb))
}

func (s *Server) deleteSandbox(w http.ResponseWriter, r *http.Request) {
	sb, err := s.mgr.Delete(r.Context(), actor(r), r.PathValue("id"))
	if err != nil {
		writeManager(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sandboxJSON(sb))
}

func (s *Server) timeoutSandbox(w http.ResponseWriter, r *http.Request) {
	var body struct {
		TTL int `json:"ttl_seconds"`
	}
	if err := decodeJSON(r, 1<<20, &body); err != nil {
		writeDecodeErr(w, err)
		return
	}
	sb, err := s.mgr.SetTTL(r.Context(), actor(r), r.PathValue("id"), body.TTL)
	if err != nil {
		writeManager(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sandboxJSON(sb))
}

func (s *Server) setSecrets(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Secrets map[string]string `json:"secrets"`
	}
	if err := decodeJSON(r, 1<<20, &body); err != nil {
		writeDecodeErr(w, err)
		return
	}
	sb, err := s.mgr.SetSecrets(r.Context(), actor(r), r.PathValue("id"), body.Secrets)
	if err != nil {
		writeManager(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sandboxJSON(sb))
}

// updateNetwork changes the egress policy of a running sandbox. Omitted
// fields keep their current value; see core.NetworkUpdate.
func (s *Server) updateNetwork(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Mode       string    `json:"mode"`
		Allow      *[]string `json:"allow"`
		Deny       *[]string `json:"deny"`
		EgressKbps *int      `json:"egress_kbps"`
		MaxConns   *int      `json:"max_connections"`
	}
	if err := decodeJSON(r, 1<<20, &body); err != nil {
		writeDecodeErr(w, err)
		return
	}
	sb, err := s.mgr.UpdateNetwork(r.Context(), actor(r), r.PathValue("id"), core.NetworkUpdate{
		Mode: body.Mode, Allow: body.Allow, Deny: body.Deny, EgressKbps: body.EgressKbps, MaxConns: body.MaxConns,
	})
	if err != nil {
		writeManager(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sandboxJSON(sb))
}

func (s *Server) pauseSandbox(w http.ResponseWriter, r *http.Request) {
	sb, err := s.mgr.Pause(r.Context(), actor(r), r.PathValue("id"))
	if err != nil {
		writeManager(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sandboxJSON(sb))
}

func (s *Server) resumeSandbox(w http.ResponseWriter, r *http.Request) {
	sb, err := s.mgr.Resume(r.Context(), actor(r), r.PathValue("id"))
	if err != nil {
		writeManager(w, err)
		return
	}
	writeJSON(w, http.StatusOK, sandboxJSON(sb))
}

func (s *Server) execSandbox(w http.ResponseWriter, r *http.Request) {
	in, err := decodeExec(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid", err.Error())
		return
	}
	stream := r.URL.Query().Get("stream")
	if stream == "1" || stream == "true" {
		s.streamExec(w, r, r.PathValue("id"), in)
		return
	}
	res, err := s.mgr.Exec(r.Context(), actor(r), r.PathValue("id"), in)
	if err != nil {
		writeManager(w, err)
		return
	}
	writeJSON(w, http.StatusOK, execJSON(res))
}

func (s *Server) streamExec(w http.ResponseWriter, r *http.Request, sandboxID string, in core.ExecInput) {
	s.streamChunks(w, r, func(emit func(driver.ExecChunk) error) (driver.ExecResult, error) {
		return s.mgr.ExecStream(r.Context(), actor(r), sandboxID, in, emit)
	})
}

func (s *Server) listFiles(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Query().Get("path")
	entries, err := s.mgr.ListFiles(r.Context(), actor(r), r.PathValue("id"), p)
	if err != nil {
		writeManager(w, err)
		return
	}
	out := make([]map[string]any, 0, len(entries))
	for _, e := range entries {
		out = append(out, map[string]any{
			"name": e.Name, "path": e.Path, "type": e.Type, "size": e.Size,
			"mode": fmt.Sprintf("%o", e.Mode), "mtime": e.ModTime,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"path": p, "entries": out})
}

func (s *Server) downloadFile(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Query().Get("path")
	b, err := s.mgr.ReadFile(r.Context(), actor(r), r.PathValue("id"), p)
	if err != nil {
		writeManager(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Length", strconv.Itoa(len(b)))
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", fileBase(p)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(b)
}

func (s *Server) uploadFile(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Query().Get("path")
	mode, err := parseMode(r.URL.Query().Get("mode"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid", err.Error())
		return
	}
	body, ok := readRequestBody(w, r, s.uploadLimit())
	if !ok {
		return
	}
	if err := s.mgr.WriteFile(r.Context(), actor(r), r.PathValue("id"), p, body, mode); err != nil {
		writeManager(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) deleteFile(w http.ResponseWriter, r *http.Request) {
	if err := s.mgr.RemoveFile(r.Context(), actor(r), r.PathValue("id"), r.URL.Query().Get("path")); err != nil {
		writeManager(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) uploadArchive(w http.ResponseWriter, r *http.Request) {
	// The manager streams the body and enforces max_archive_bytes itself;
	// limitBody already refused a Content-Length over it.
	if err := s.mgr.WriteArchive(r.Context(), actor(r), r.PathValue("id"), r.URL.Query().Get("path"), r.Body); err != nil {
		writeManager(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) downloadArchive(w http.ResponseWriter, r *http.Request) {
	b, err := s.mgr.ReadArchive(r.Context(), actor(r), r.PathValue("id"), r.URL.Query().Get("path"))
	if err != nil {
		writeManager(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Content-Disposition", "attachment; filename=\"archive.tar.gz\"")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(b)
}

func (s *Server) logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(sw, r)
		s.log.Info("request", "method", r.Method, "path", r.URL.Path, "status", sw.status, "ms", time.Since(start).Milliseconds())
	})
}

func (s *Server) recover(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				s.log.Error("panic", "err", rec, "path", r.URL.Path)
				writeErr(w, http.StatusInternalServerError, "internal", "internal error")
			}
		}()
		next.ServeHTTP(w, r)
	})
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *statusWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("hijack is not supported")
	}
	return h.Hijack()
}

type createRequest struct {
	Template           string            `json:"template"`
	Image              string            `json:"image"`
	CPU                *float64          `json:"cpu"`
	MemoryMB           *int              `json:"memory_mb"`
	DiskMB             *int              `json:"disk_mb"`
	PIDs               *int              `json:"pids"`
	TTLSeconds         *int              `json:"ttl_seconds"`
	IdleTimeoutSeconds *int              `json:"idle_timeout_seconds"`
	IdleAction         string            `json:"idle_action"`
	Env                map[string]string `json:"env"`
	Network            *struct {
		Mode       string    `json:"mode"`
		Allow      *[]string `json:"allow"`
		Deny       *[]string `json:"deny"`
		EgressKbps *int      `json:"egress_kbps"`
		MaxConns   *int      `json:"max_connections"`
	} `json:"network"`
	Backend string            `json:"backend"`
	Labels  map[string]string `json:"labels"`
	Mounts  []struct {
		VolumeID string `json:"volume_id"`
		Path     string `json:"path"`
	} `json:"mounts"`
	Secrets map[string]string `json:"secrets"`
	Steps   []store.BuildStep `json:"steps"`
}

type execRequest struct {
	Cmd            []string          `json:"cmd"`
	Cwd            string            `json:"cwd"`
	Env            map[string]string `json:"env"`
	TimeoutSeconds *int              `json:"timeout_seconds"`
	Stdin          string            `json:"stdin"`
	StdinBase64    string            `json:"stdin_base64"`
}

type sandboxResponse struct {
	ID                 string            `json:"id"`
	Status             string            `json:"status"`
	Backend            string            `json:"backend"`
	Template           string            `json:"template,omitempty"`
	Image              string            `json:"image"`
	CPU                float64           `json:"cpu"`
	MemoryMB           int               `json:"memory_mb"`
	DiskMB             int               `json:"disk_mb"`
	PIDs               int               `json:"pids"`
	Network            string            `json:"network"`
	Allow              []string          `json:"egress_allow,omitempty"`
	Deny               []string          `json:"egress_deny,omitempty"`
	EgressKbps         int               `json:"egress_kbps,omitempty"`
	MaxConns           int               `json:"max_connections,omitempty"`
	Env                map[string]string `json:"env,omitempty"`
	Labels             map[string]string `json:"labels,omitempty"`
	IdleTimeoutSeconds int               `json:"idle_timeout_seconds,omitempty"`
	IdleAction         string            `json:"idle_action,omitempty"`
	ExpiresAt          time.Time         `json:"expires_at"`
	CreatedAt          time.Time         `json:"created_at"`
	Node               string            `json:"node"`
	Mounts             []mountResponse   `json:"mounts,omitempty"`
	SecretKeys         []string          `json:"secret_keys,omitempty"`
}

type mountResponse struct {
	VolumeID string `json:"volume_id"`
	Path     string `json:"path"`
}

type volumeResponse struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Backend   string    `json:"backend"`
	CreatedAt time.Time `json:"created_at"`
}

func sandboxJSON(sb store.Sandbox) sandboxResponse {
	var mounts []mountResponse
	for _, m := range sb.Mounts {
		mounts = append(mounts, mountResponse{VolumeID: m.VolumeID, Path: m.Path})
	}
	return sandboxResponse{
		ID: sb.ID, Status: sb.Status, Backend: sb.Backend, Template: sb.Template, Image: sb.Image,
		CPU: sb.CPU, MemoryMB: sb.MemoryMB, DiskMB: sb.DiskMB, PIDs: sb.PIDs, Network: sb.Network,
		Allow: sb.Allow, Deny: sb.Deny, EgressKbps: sb.EgressKbps, MaxConns: sb.MaxConns,
		Env: sb.Env, Labels: sb.Labels, IdleTimeoutSeconds: sb.IdleTimeoutSeconds, IdleAction: idleActionJSON(sb),
		ExpiresAt: sb.ExpiresAt, CreatedAt: sb.CreatedAt, Node: "local", Mounts: mounts,
		SecretKeys: secretKeys(sb.Secrets),
	}
}

// idleActionJSON shows the idle action only when an idle timeout makes it
// matter.
func idleActionJSON(sb store.Sandbox) string {
	if sb.IdleTimeoutSeconds <= 0 {
		return ""
	}
	if sb.IdleAction == "" {
		return core.IdleStop
	}
	return sb.IdleAction
}

func volumeJSON(v store.Volume) volumeResponse {
	return volumeResponse{ID: v.ID, Name: v.Name, Backend: v.Backend, CreatedAt: v.CreatedAt}
}

func secretKeys(secrets map[string]string) []string {
	if len(secrets) == 0 {
		return nil
	}
	keys := make([]string, 0, len(secrets))
	for k := range secrets {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func templateJSON(t store.Template) map[string]any {
	setup := t.Setup
	if setup == nil {
		setup = []string{}
	}
	network := t.Network
	if network == "" {
		network = "none"
	}
	return map[string]any{
		"name": t.Name, "image": t.Image, "description": t.Description,
		"cpu": t.CPU, "memory_mb": t.MemoryMB, "disk_mb": t.DiskMB,
		"env": t.Env, "backend": t.Backend, "network": network, "setup": setup,
		"setup_timeout_seconds": t.SetupTimeout, "warm": t.Warm, "steps": stepsJSON(t.Steps),
		"builtin": t.Builtin, "created_at": t.CreatedAt,
	}
}

func stepsJSON(steps []store.BuildStep) []store.BuildStep {
	if steps == nil {
		return []store.BuildStep{}
	}
	return steps
}

func execJSON(res driver.ExecResult) map[string]any {
	return map[string]any{
		"exit_code":   res.ExitCode,
		"stdout":      string(res.Stdout),
		"stderr":      string(res.Stderr),
		"duration_ms": res.Duration.Milliseconds(),
		"truncated":   res.Truncated,
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

func writeErr(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{"error": map[string]string{"code": code, "message": msg}})
}

func writeManager(w http.ResponseWriter, err error) {
	var op *core.OpError
	if errors.As(err, &op) {
		writeErr(w, op.Status, op.Code, op.Msg)
		return
	}
	writeErr(w, http.StatusInternalServerError, "internal", "internal error")
}

func writeDecodeErr(w http.ResponseWriter, err error) {
	writeErr(w, http.StatusBadRequest, "invalid", "invalid JSON: "+err.Error())
}

func decodeJSON(r *http.Request, max int64, dst any) error {
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, max))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	return nil
}

// decodeOptionalJSON is decodeJSON for endpoints where every field is
// optional, so an empty body means the defaults.
func decodeOptionalJSON(r *http.Request, max int64, dst any) error {
	if err := decodeJSON(r, max, dst); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

// readRequestBody reads the whole body. On failure it writes the error response and
// returns false: 413 naming the limit when the body is too large.
func readRequestBody(w http.ResponseWriter, r *http.Request, l bodyLimit) ([]byte, bool) {
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, l.max))
	var tooBig *http.MaxBytesError
	if errors.As(err, &tooBig) {
		writeErr(w, http.StatusRequestEntityTooLarge, "payload_too_large", l.message())
		return nil, false
	}
	if err != nil {
		writeErr(w, http.StatusBadRequest, "invalid", "could not read request body")
		return nil, false
	}
	return b, true
}

func parseMode(s string) (uint32, error) {
	if s == "" {
		return 0o644, nil
	}
	n, err := strconv.ParseUint(s, 8, 32)
	if err != nil || n > 0o777 {
		return 0, errors.New("mode must be an octal permission like 644")
	}
	return uint32(n), nil
}

func fileBase(p string) string {
	if i := strings.LastIndex(p, "/"); i >= 0 {
		return p[i+1:]
	}
	return p
}
