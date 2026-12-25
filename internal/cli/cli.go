// Package cli is the sbx command line.
package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	apispec "github.com/TorstenDittmann/sbx/api"
	"github.com/TorstenDittmann/sbx/internal/api"
	"github.com/TorstenDittmann/sbx/internal/config"
	"github.com/TorstenDittmann/sbx/internal/core"
	"github.com/TorstenDittmann/sbx/internal/driver"
	"github.com/TorstenDittmann/sbx/internal/driver/docker"
	"github.com/TorstenDittmann/sbx/internal/driver/firecracker"
	"github.com/TorstenDittmann/sbx/internal/driver/kata"
	"github.com/TorstenDittmann/sbx/internal/id"
	"github.com/TorstenDittmann/sbx/internal/probe"
	"github.com/TorstenDittmann/sbx/internal/setup"
	"github.com/TorstenDittmann/sbx/internal/store"
	"github.com/TorstenDittmann/sbx/internal/version"
)

const usageText = `sbx is a single-node sandbox server.

Usage:
  sbx serve [--config sbx.yaml] [--addr 127.0.0.1:8080] [--data-dir ./data] [--backend docker|gvisor|kata]
  sbx doctor [--config sbx.yaml]
  sbx setup gvisor|kata|firecracker [--apply] [--data-dir ./data]
  sbx keys create --name NAME [--admin | --read-only] [--project P] [--max-sandboxes N] [--max-cpu C] [--max-memory-mb M] [--expires 720h] [--data-dir ./data]
  sbx keys list [--data-dir ./data]
  sbx keys revoke --id ID [--data-dir ./data]
  sbx healthcheck
  sbx version

Sandboxes (talk to a running server):
  sbx create [TEMPLATE] [--image IMAGE] [--ttl 5m] [--idle-timeout 2m --idle-action hibernate]
             [--network none|full|allow] [--allow RULE] [--deny RULE]
             [--egress-kbps N] [--max-connections N] [--env K=V] [--label K=V] [--volume ID:/path] [--json]
  sbx ls [--status S] [--template T] [--label key:value] [-q TEXT] [--quiet] [--json]
  sbx get ID
  sbx exec [--cwd DIR] [--env K=V] [--timeout 30s] [-i] ID [--] CMD [ARGS...]
  sbx shell [--cwd DIR] ID [-- CMD [ARGS...]]
  sbx cp SRC DST              one side is ID:PATH; relative paths are under /workspace
  sbx watch [-r] [-n COUNT] [--json] ID [PATH]   print file changes (default /workspace)
  sbx pause ID | sbx resume ID
  sbx ttl ID 10m
  sbx network ID [--mode full|allow] [--allow RULE] [--deny RULE] [--clear-allow] [--clear-deny]
             [--egress-kbps N] [--max-connections N]   show or change egress rules on a running sandbox
  sbx rm ID [ID...]
  sbx preview ID PORT [--public] [--json]   publish a port and print its URL
  sbx preview ls ID | sbx preview rm ID PREVIEW_ID
  These read SBX_URL (default http://127.0.0.1:8080) and SBX_API_KEY, or --url and --key.
  Without a key they read initial_api_key from SBX_DATA_DIR (default ./data).

Environment (overrides the config file):
  SBX_ADDR SBX_DATA_DIR SBX_BACKEND SBX_DOCKER_HOST SBX_BOOTSTRAP_KEY
  SBX_GVISOR_RUNTIME SBX_READ_ONLY_ROOTFS SBX_SANDBOX_ROOT SBX_LOG_LEVEL
  SBX_CONFIG SBX_AGENT_BIN SBX_NETWORK_MODE SBX_DNS SBX_IPV6
  SBX_PREVIEW_DOMAIN SBX_PUBLIC_URL
`

// Run executes a command. args is os.Args[1:].
func Run(args []string) error {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, usageText)
		return errors.New("a command is required")
	}
	switch args[0] {
	case "serve", "server":
		return serve(args[1:])
	case "doctor":
		return doctor(args[1:])
	case "setup":
		return setupCmd(args[1:])
	case "healthcheck":
		return healthcheck(args[1:])
	case "keys":
		return keys(args[1:])
	case "create":
		return createCmd(args[1:])
	case "ls", "list":
		return listCmd(args[1:])
	case "get", "inspect":
		return getCmd(args[1:])
	case "exec":
		return execCmd(args[1:])
	case "shell", "sh":
		return shellCmd(args[1:])
	case "cp":
		return copyCmd(args[1:])
	case "watch":
		return watchCmd(args[1:])
	case "rm", "delete":
		return removeCmd(args[1:])
	case "pause", "resume":
		return stateCmd(args[0], args[1:])
	case "ttl":
		return ttlCmd(args[1:])
	case "network", "net":
		return networkCmd(args[1:])
	case "preview", "previews":
		return previewCmd(args[1:])
	case "version", "--version", "-v":
		fmt.Fprint(os.Stdout, version.Format())
		return nil
	case "help", "-h", "--help":
		fmt.Fprint(os.Stdout, usageText)
		return nil
	default:
		return fmt.Errorf("unknown command %q", args[0])
	}
}

func serve(args []string) error {
	cfg, err := loadFlags("serve", args)
	if err != nil {
		return err
	}
	log := newLogger(cfg.LogLevel, os.Stderr)
	if err := os.MkdirAll(cfg.DataDir, 0o755); err != nil {
		return err
	}
	st, err := store.Open(cfg.DBPath())
	if err != nil {
		return err
	}
	defer st.Close()

	cfg.Docker.AgentBin = agentBinary(cfg)
	if cfg.Docker.AgentBin == "" {
		log.Warn("sbx-agent not found; exec and files use a shell inside the image")
	} else {
		log.Info("sandbox agent", "path", cfg.Docker.AgentBin)
	}
	drivers, err := openDrivers(cfg)
	if err != nil {
		return err
	}
	if err := checkDrivers(context.Background(), cfg, drivers, log); err != nil {
		return err
	}
	mgr := core.New(cfg, st, drivers, log)
	if err := mgr.Seed(context.Background()); err != nil {
		return err
	}
	plain, err := ensureKey(context.Background(), st, cfg)
	if err != nil {
		return err
	}
	if plain != "" {
		// The key goes to stderr once and to the key file, never into the
		// structured log, which is often shipped and kept elsewhere.
		log.Warn("generated an admin API key; it is printed below once and saved to the key file", "path", cfg.KeyPath())
		fmt.Fprintf(os.Stderr, "\nSBX_API_KEY=%s\n\n", plain)
	}
	if _, err := mgr.Sweep(context.Background()); err != nil {
		log.Warn("startup sweep failed", "err", err)
	}
	if err := mgr.Reconcile(context.Background()); err != nil {
		log.Warn("startup reconcile failed", "err", err)
	}
	mgr.Replenish(context.Background())

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	return runServer(ctx, cfg, mgr, log)
}

func runServer(ctx context.Context, cfg config.Config, mgr *core.Manager, log *slog.Logger) error {
	go mgr.RunReaper(ctx)

	srv := &http.Server{
		Addr:              cfg.Addr,
		Handler:           api.New(mgr, log, apispec.OpenAPI).Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		// Idle keep-alive connections are closed so clients that never hang
		// up cannot hold sockets open forever. Read and write timeouts stay
		// off: exec streams, watches, and terminals are long-lived.
		IdleTimeout: 2 * time.Minute,
	}
	errCh := make(chan error, 1)
	go func() { errCh <- srv.ListenAndServe() }()
	log.Info("listening", "addr", cfg.Addr, "backend", cfg.Backend, "version", version.Version)
	select {
	case <-ctx.Done():
		log.Info("shutting down")
		shut, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		return srv.Shutdown(shut)
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}

func doctor(args []string) error {
	cfg, err := loadFlags("doctor", args)
	if err != nil {
		return err
	}
	ok := true
	report := func(pass bool, name, detail string) {
		state := "ok"
		if !pass {
			state = "fail"
			ok = false
		}
		fmt.Printf("%-6s %s", state, name)
		if detail != "" {
			fmt.Printf(" — %s", detail)
		}
		fmt.Println()
	}
	if err := os.MkdirAll(cfg.DataDir, 0o755); err != nil {
		report(false, "data dir", err.Error())
	} else {
		report(true, "data dir", cfg.DataDir)
	}
	drivers, err := openDrivers(cfg)
	if err != nil {
		report(false, "docker socket", err.Error())
		return errors.New("doctor found problems")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	dock := drivers["docker"].(*docker.Driver)
	if err := dock.Ping(ctx); err != nil {
		report(false, "docker", err.Error())
	} else {
		report(true, "docker", "daemon reachable")
	}
	gvis := drivers["gvisor"].(*docker.Driver)
	if err := gvis.Check(ctx); err != nil {
		detail := err.Error() + " (optional unless --backend gvisor; sbx setup gvisor prints the steps)"
		if cfg.Backend == "gvisor" {
			report(false, "gvisor", detail)
		} else {
			fmt.Printf("%-6s %s — %s\n", "warn", "gvisor", detail)
		}
	} else {
		report(true, "gvisor", "runsc is registered")
	}
	reportHost(report)
	if k, ok := drivers["kata"].(*kata.Driver); ok {
		if err := k.Check(ctx); err != nil {
			detail := err.Error() + " (optional unless --backend kata)"
			if cfg.Backend == "kata" {
				report(false, "kata", detail)
			} else {
				fmt.Printf("%-6s %s — %s\n", "warn", "kata", detail)
			}
		} else {
			report(true, "kata", "runtime class is registered")
		}
	}
	if fc, ok := drivers["firecracker"].(*firecracker.Driver); ok {
		if err := fc.Check(ctx); err != nil {
			detail := err.Error() + " (optional unless --backend firecracker; sbx setup firecracker --apply)"
			if cfg.Backend == "firecracker" {
				report(false, "firecracker", detail)
			} else {
				fmt.Printf("%-6s %s — %s\n", "warn", "firecracker", detail)
			}
		} else {
			report(true, "firecracker", "kernel and binary are ready")
		}
	}
	report(true, "backend", cfg.Backend)
	bin := agentBinary(cfg)
	if bin == "" {
		fmt.Printf("%-6s %s — %s\n", "warn", "agent", "sbx-agent not found; exec and files use a shell inside the image")
	} else if st, err := os.Stat(bin); err != nil || st.IsDir() {
		report(false, "agent", bin)
	} else {
		report(true, "agent", bin)
	}
	if !ok {
		return errors.New("doctor found problems")
	}
	return nil
}

func reportHost(report func(bool, string, string)) {
	ok, detail := probe.KVM()
	if ok {
		report(true, "kvm", detail)
	} else {
		fmt.Printf("%-6s %s — %s\n", "warn", "kvm", detail+" (required for kata and firecracker)")
	}
}

func setupCmd(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: sbx setup gvisor|kata|firecracker [--apply]")
	}
	name := args[0]
	fs := flag.NewFlagSet("setup", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	apply := fs.Bool("apply", false, "download and write files")
	dataDir := fs.String("data-dir", "", "data directory")
	prefix := fs.String("prefix", "", "directory for downloaded binaries")
	configPath := fs.String("config", os.Getenv("SBX_CONFIG"), "config file")
	dockerConfig := fs.String("docker-config", "", "daemon.json to update")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	cfg, err := load(*configPath)
	if err != nil {
		return err
	}
	if *dataDir != "" {
		cfg.DataDir = *dataDir
	}
	opt := setup.Options{DataDir: cfg.DataDir, Prefix: *prefix, Apply: *apply, DockerConfig: *dockerConfig}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	var res setup.Result
	switch name {
	case "gvisor":
		res, err = setup.GVisor(ctx, opt)
	case "kata":
		res, err = setup.Kata(ctx, opt)
	case "firecracker":
		res, err = setup.Firecracker(ctx, opt)
	default:
		return fmt.Errorf("unknown setup target %q (use gvisor, kata, or firecracker)", name)
	}
	if err != nil {
		return err
	}
	fmt.Fprint(os.Stdout, res.String())
	return nil
}

func healthcheck(args []string) error {
	fs := flag.NewFlagSet("healthcheck", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	addr := fs.String("addr", os.Getenv("SBX_ADDR"), "listen address")
	if err := fs.Parse(args); err != nil {
		return err
	}
	url := healthURL(*addr)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("healthcheck %s returned %s", url, resp.Status)
	}
	return nil
}

// HealthURL maps a listen address to the local health endpoint.
func HealthURL(addr string) string { return healthURL(addr) }

func healthURL(addr string) string {
	if addr == "" {
		addr = "127.0.0.1:8080"
	}
	if strings.HasPrefix(addr, "http://") || strings.HasPrefix(addr, "https://") {
		return strings.TrimRight(addr, "/") + "/healthz"
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "http://127.0.0.1:8080/healthz"
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, port) + "/healthz"
}

const keysUsage = "usage: sbx keys create --name NAME [--admin | --read-only] [--project P] [--max-sandboxes N] [--max-cpu C] [--max-memory-mb M] [--expires 720h] | sbx keys list | sbx keys revoke --id ID"

func keys(args []string) error {
	if len(args) == 0 {
		return errors.New(keysUsage)
	}
	switch args[0] {
	case "create", "list", "revoke":
	default:
		return errors.New(keysUsage)
	}
	fs := flag.NewFlagSet("keys "+args[0], flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	name := fs.String("name", "", "key name")
	admin := fs.Bool("admin", false, "grant the admin scope")
	readOnly := fs.Bool("read-only", false, "grant only the read scope")
	project := fs.String("project", "", "share sandboxes and volumes with other keys of this project")
	maxSandboxes := fs.Int("max-sandboxes", 0, "live sandbox limit (0 uses limits.max_sandboxes_per_key)")
	maxCPU := fs.Float64("max-cpu", 0, "total CPUs across live sandboxes (0 means no total limit)")
	maxMemory := fs.Int("max-memory-mb", 0, "total memory in MB across live sandboxes (0 means no total limit)")
	expires := fs.Duration("expires", 0, "lifetime of the key, for example 720h (0 means no expiry)")
	keyID := fs.String("id", "", "key id")
	dataDir := fs.String("data-dir", "", "data directory")
	configPath := fs.String("config", os.Getenv("SBX_CONFIG"), "config file")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	switch {
	case args[0] == "create" && *name == "":
		return errors.New("--name is required")
	case args[0] == "revoke" && *keyID == "":
		return errors.New("--id is required")
	case *expires < 0:
		return errors.New("--expires must be positive")
	case *admin && *readOnly:
		return errors.New("--admin and --read-only cannot be combined")
	case *project != "" && *admin:
		return errors.New("admin keys see every project and cannot be bound to one")
	case *project != "" && !store.ValidProject(*project):
		return errors.New("--project must be 1 to 64 letters, digits, '.', '_' or '-', starting with a letter or digit")
	case *maxSandboxes < 0 || *maxCPU < 0 || *maxMemory < 0:
		return errors.New("quota flags must be >= 0")
	}
	cfg, err := load(*configPath)
	if err != nil {
		return err
	}
	if *dataDir != "" {
		cfg.DataDir = *dataDir
	}
	if err := os.MkdirAll(cfg.DataDir, 0o755); err != nil {
		return err
	}
	st, err := store.Open(cfg.DBPath())
	if err != nil {
		return err
	}
	defer st.Close()
	ctx := context.Background()
	now := time.Now().UTC()
	switch args[0] {
	case "list":
		list, err := st.ListKeys(ctx)
		if err != nil {
			return err
		}
		for _, k := range list {
			state := "active"
			switch {
			case k.RevokedAt != nil:
				state = "revoked"
			case !k.Usable(now):
				state = "expired"
			}
			project := k.Project
			if project == "" {
				project = "-"
			}
			fmt.Printf("%s\t%s\t%s\t%s\t%s\t%s\n", k.ID, k.Prefix, k.Name, strings.Join(k.Scopes, ","), project, state)
		}
		return nil
	case "revoke":
		// The CLI is the operator's recovery path, so unlike the API it
		// may revoke the last admin key; "keys create --admin" makes another.
		if err := st.RevokeKey(ctx, *keyID, now); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return fmt.Errorf("key %s not found", *keyID)
			}
			return err
		}
		return nil
	}
	scopes := []string{"sandbox"}
	switch {
	case *admin:
		scopes = []string{"admin"}
	case *readOnly:
		scopes = []string{"read"}
	}
	plain, hash, prefix := id.Key()
	key := store.APIKey{
		ID: id.RecordID(), Name: *name, Hash: hash, Prefix: prefix, Scopes: scopes, CreatedAt: now,
		Project: *project, Quota: store.KeyQuota{MaxSandboxes: *maxSandboxes, MaxCPU: *maxCPU, MaxMemoryMB: *maxMemory},
	}
	if *expires > 0 {
		t := now.Add(*expires)
		key.ExpiresAt = &t
	}
	if err := st.CreateKey(ctx, key); err != nil {
		return err
	}
	fmt.Println(plain)
	return nil
}

func loadFlags(name string, args []string) (config.Config, error) {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	configPath := fs.String("config", os.Getenv("SBX_CONFIG"), "config file")
	addr := fs.String("addr", "", "listen address")
	dataDir := fs.String("data-dir", "", "data directory")
	backend := fs.String("backend", "", "docker, gvisor, kata, or firecracker")
	dockerHost := fs.String("docker-host", "", "docker socket")
	agentBin := fs.String("agent-bin", "", "path to the sbx-agent binary")
	bootstrap := fs.String("bootstrap-key", "", "API key created on first boot")
	if err := fs.Parse(args); err != nil {
		return config.Config{}, err
	}
	cfg, err := load(*configPath)
	if err != nil {
		return config.Config{}, err
	}
	if *addr != "" {
		cfg.Addr = *addr
	}
	if *dataDir != "" {
		cfg.DataDir = *dataDir
	}
	if *backend != "" {
		cfg.Backend = *backend
	}
	if *dockerHost != "" {
		cfg.Docker.Host = *dockerHost
	}
	if *agentBin != "" {
		cfg.Docker.AgentBin = *agentBin
	}
	if *bootstrap != "" {
		cfg.Auth.BootstrapKey = *bootstrap
	}
	if err := cfg.Validate(); err != nil {
		return config.Config{}, err
	}
	return cfg, nil
}

func load(path string) (config.Config, error) {
	if path == "" {
		if _, err := os.Stat("sbx.yaml"); err == nil {
			path = "sbx.yaml"
		}
	}
	return config.Load(path)
}

func agentBinary(cfg config.Config) string {
	if cfg.Docker.AgentBin != "" {
		return cfg.Docker.AgentBin
	}
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	candidate := filepath.Join(filepath.Dir(exe), "sbx-agent")
	st, err := os.Stat(candidate)
	if err != nil || st.IsDir() {
		return ""
	}
	return candidate
}

func openDrivers(cfg config.Config) (map[string]driver.Driver, error) {
	base := docker.Options{
		Host:             cfg.Docker.Host,
		ReadOnlyRootfs:   cfg.Docker.ReadOnlyRootfs,
		UID:              cfg.Docker.SandboxUID,
		GID:              cfg.Docker.SandboxGID,
		MaxOutputBytes:   cfg.Limits.MaxOutputBytes,
		AgentBin:         agentBinary(cfg),
		Root:             cfg.Docker.SandboxRoot,
		ConfiguredPolicy: true,
		BlockPrivate:     cfg.Network.BlockPrivate,
		BlockMetadata:    cfg.Network.BlockMetadata,
		PrivateAllow:     append([]string{}, cfg.Network.PrivateAllow...),
		IPv6:             cfg.Network.IPv6,
	}
	dockOpt := base
	dockOpt.Name = "docker"
	gOpt := base
	gOpt.Name = "gvisor"
	gOpt.Runtime = cfg.Docker.GVisorRuntime
	dock, err := docker.New(dockOpt)
	if err != nil {
		return nil, err
	}
	gvis, err := docker.New(gOpt)
	if err != nil {
		return nil, err
	}
	kOpt := kata.Options{
		Host:           cfg.Docker.Host,
		Runtime:        cfg.Kata.Runtime,
		RuntimeType:    cfg.Kata.RuntimeType,
		ReadOnlyRootfs: cfg.Docker.ReadOnlyRootfs,
		UID:            cfg.Docker.SandboxUID,
		GID:            cfg.Docker.SandboxGID,
		MaxOutputBytes: cfg.Limits.MaxOutputBytes,
		AgentBin:       agentBinary(cfg),
	}
	kataDrv, err := kata.New(kOpt)
	if err != nil {
		return nil, err
	}
	fc, err := firecracker.New(firecracker.Options{
		Bin:            cfg.Firecracker.Bin,
		Kernel:         cfg.Firecracker.Kernel,
		Jailer:         cfg.Firecracker.Jailer,
		DataDir:        cfg.DataDir,
		DockerHost:     cfg.Docker.Host,
		AgentBin:       agentBinary(cfg),
		UID:            cfg.Firecracker.UID,
		GID:            cfg.Firecracker.GID,
		MaxOutputBytes: cfg.Limits.MaxOutputBytes,
	})
	if err != nil {
		return nil, err
	}
	return map[string]driver.Driver{"docker": dock, "gvisor": gvis, "kata": kataDrv, "firecracker": fc}, nil
}

func checkDrivers(ctx context.Context, cfg config.Config, drivers map[string]driver.Driver, log *slog.Logger) error {
	dock := drivers["docker"].(*docker.Driver)
	if err := dock.Ping(ctx); err != nil {
		return fmt.Errorf("docker is not reachable: %w", err)
	}
	gvis := drivers["gvisor"].(*docker.Driver)
	if err := gvis.Check(ctx); err != nil {
		if cfg.Backend == "gvisor" {
			return err
		}
		log.Warn("gvisor runtime is not registered; backend=gvisor will fail until runsc is installed", "err", err)
	}
	if k, ok := drivers["kata"].(*kata.Driver); ok {
		if err := k.Check(ctx); err != nil {
			if cfg.Backend == "kata" {
				return err
			}
			log.Warn("kata runtime is not registered; backend=kata will fail until the runtime class is installed", "err", err)
		}
	}
	if fc, ok := drivers["firecracker"].(*firecracker.Driver); ok {
		if err := fc.Check(ctx); err != nil {
			if cfg.Backend == "firecracker" {
				return err
			}
			log.Warn("firecracker is not ready; backend=firecracker will fail until the binary and kernel are installed", "err", err)
		}
	}
	return nil
}

func ensureKey(ctx context.Context, st *store.Store, cfg config.Config) (string, error) {
	n, err := st.CountKeys(ctx)
	if err != nil {
		return "", err
	}
	if n > 0 {
		return "", nil
	}
	plain := cfg.Auth.BootstrapKey
	generated := false
	if plain == "" {
		var hash, prefix string
		plain, hash, prefix = id.Key()
		generated = true
		if err := st.CreateKey(ctx, store.APIKey{
			ID: id.RecordID(), Name: "bootstrap", Hash: hash, Prefix: prefix,
			Scopes: []string{"admin"}, CreatedAt: time.Now().UTC(),
		}); err != nil {
			return "", err
		}
		if err := os.WriteFile(cfg.KeyPath(), []byte(plain+"\n"), 0o600); err != nil {
			return "", err
		}
		return plain, nil
	}
	prefix := plain
	if len(prefix) > 12 {
		prefix = plain[:12]
	}
	if err := st.CreateKey(ctx, store.APIKey{
		ID: id.RecordID(), Name: "bootstrap", Hash: id.Hash(plain), Prefix: prefix,
		Scopes: []string{"admin"}, CreatedAt: time.Now().UTC(),
	}); err != nil {
		return "", err
	}
	if generated {
		return plain, nil
	}
	return "", nil
}

func newLogger(level string, w io.Writer) *slog.Logger {
	var lv slog.Level
	switch strings.ToLower(level) {
	case "debug":
		lv = slog.LevelDebug
	case "warn":
		lv = slog.LevelWarn
	case "error":
		lv = slog.LevelError
	default:
		lv = slog.LevelInfo
	}
	return slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: lv}))
}
