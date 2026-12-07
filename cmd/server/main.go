// Command server exposes the Phase 1 HTTP API: create runs, poll and cancel
// them, and stream their events over SSE.
//
// It owns the process lifecycle only — configuration, listener, signals and
// graceful shutdown. Admission and execution live in internal/runmgr, the wire
// protocol in internal/api, and the shared component wiring in internal/app.
//
// Design: docs/backend/phase1.md. Operation: README.md (HTTP 服务).
package main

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
	"sort"
	"strings"
	"syscall"
	"time"

	"simpleagent/internal/api"
	"simpleagent/internal/app"
	"simpleagent/internal/config"
	"simpleagent/internal/metrics"
	"simpleagent/internal/obs"
	"simpleagent/internal/runmgr"
	"simpleagent/internal/store"
	"simpleagent/internal/store/memory"
	"simpleagent/internal/store/postgres"
	"simpleagent/internal/version"
)

// Exit codes mirror cmd/agent.
const (
	exitOK  = 0 // clean shutdown
	exitRun = 1 // serving failed, or shutdown exceeded its budget
	exitUse = 2 // flag, configuration or startup failure
)

// flagDone marks a successful flag parse; any other value is the exit code.
const flagDone = -1

// localTenantID is the tenant the authenticator injects in dev-local mode. It
// is a reserved deployment-mode identifier, not a configured tenant: config
// rejects it and clients cannot claim it.
const localTenantID = "local"

func main() {
	ctx, stop := signal.NotifyContext(
		context.Background(),
		os.Interrupt,
		syscall.SIGTERM,
	)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

// run starts the server and blocks until ctx is canceled or serving fails.
// It is the testable entry point: main only owns the signal context.
func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	opts, code := parseFlags(args, stdout, stderr)
	if code != flagDone {
		return code
	}
	code = exitOK
	if opts.version {
		_, _ = fmt.Fprintf(stdout, "server %s\n", version.String())
		return exitOK
	}
	if opts.healthcheck {
		return runHealthcheck(ctx, opts.addr, stderr)
	}

	cfg, err := config.Load(opts.config)
	if err != nil {
		printError(stderr, err)
		return exitUse
	}
	if opts.addr != "" {
		cfg.Server.Addr = opts.addr
		if err := cfg.Validate(); err != nil {
			printError(stderr, err)
			return exitUse
		}
	}

	logger := obs.New(slog.LevelInfo, stderr)

	// The mode is fixed for the process lifetime: no key on a loopback address
	// means dev-local, every other combination must carry a key. api.NewAuth
	// owns the loopback check so main cannot disagree with the authenticator.
	keysSpec := strings.TrimSpace(os.Getenv(cfg.Server.APIKeysEnv))
	devLocal := keysSpec == ""
	auth, err := api.NewAuth(cfg.Server.Addr, keysSpec, tenantNames(cfg.Server.Tenants))
	if err != nil {
		printError(stderr, err)
		return exitUse
	}

	policies, roots := tenantPolicies(cfg, devLocal)
	runner, err := app.BuildAgent(cfg, roots)
	if err != nil {
		printError(stderr, err)
		return exitUse
	}

	runStore, err := openStore(ctx, cfg, logger)
	if err != nil {
		printError(stderr, err)
		return exitUse
	}
	defer func() { _ = runStore.Close(context.Background()) }()

	// A disabled /metrics also disables collection: counting into a registry
	// nobody can scrape is pure overhead.
	var metricsRecorder *metrics.Metrics
	if cfg.Server.MetricsEnabled {
		metricsRecorder = metrics.New()
	}

	manager, err := runmgr.New(runmgr.Config{
		MaxConcurrent:  cfg.Server.MaxConcurrentRuns,
		QueueSize:      cfg.Server.QueueSize,
		RunTimeout:     time.Duration(cfg.Server.RunTimeoutSeconds) * time.Second,
		Tenants:        policies,
		Logger:         logger,
		PollInterval:   time.Duration(cfg.Worker.PollIntervalMS) * time.Millisecond,
		Heartbeat:      time.Duration(cfg.Worker.HeartbeatSeconds) * time.Second,
		QueueTTL:       time.Duration(cfg.Worker.QueueTTLSeconds) * time.Second,
		StaleAfter:     time.Duration(cfg.Worker.StaleAfterSeconds) * time.Second,
		Metrics:        metricsRecorder,
		SweepRetention: time.Duration(cfg.Retention.Days) * 24 * time.Hour,
		SweepInterval:  time.Duration(cfg.Retention.SweepMinutes) * time.Minute,
	}, runner, runStore)
	if err != nil {
		printError(stderr, err)
		return exitUse
	}

	apiServer, err := api.New(api.Deps{
		Manager: manager,
		Auth:    auth,
		Logger:  logger,
		Metrics: metricsRecorder,
	})
	if err != nil {
		_ = manager.Close(context.Background())
		printError(stderr, err)
		return exitUse
	}

	ln, err := net.Listen("tcp", cfg.Server.Addr)
	if err != nil {
		_ = manager.Close(context.Background())
		printError(stderr, fmt.Errorf("listen %s: %w", cfg.Server.Addr, err))
		return exitUse
	}

	httpSrv := &http.Server{
		Handler:           apiServer.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       120 * time.Second,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelError),
	}

	logger.Info("server.start",
		"addr", ln.Addr().String(),
		"mode", auth.Mode(),
		"tenants", len(policies),
		"max_concurrent_runs", cfg.Server.MaxConcurrentRuns,
		"queue_size", cfg.Server.QueueSize,
		"run_timeout_seconds", cfg.Server.RunTimeoutSeconds,
		"shutdown_seconds", cfg.Server.ShutdownSeconds,
	)
	if devLocal {
		logger.Warn("unauthenticated dev mode", "tenant", localTenantID, "bind", ln.Addr().String())
		if len(cfg.Server.Tenants) > 0 {
			logger.Warn("server.tenants is ignored in dev-local mode",
				"tenants", len(cfg.Server.Tenants), "root", cfg.Tools.AllowedRoot)
		}
	}

	serveErr := make(chan error, 1)
	go func() {
		err := httpSrv.Serve(ln)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		serveErr <- err
	}()

	select {
	case <-ctx.Done():
		logger.Info("server.stopping", "reason", "signal")
	case err := <-serveErr:
		serveErr = nil
		if err != nil {
			logger.Error("server.serve", "error", err.Error())
			code = exitRun
		}
	}

	// Drain runs before closing listeners: /readyz reports draining while SSE
	// clients keep receiving events for the runs already in flight.
	shutdownCtx, cancel := context.WithTimeout(
		context.Background(),
		time.Duration(cfg.Server.ShutdownSeconds)*time.Second,
	)
	defer cancel()

	if err := manager.Close(shutdownCtx); err != nil {
		logger.Warn("server.drain", "error", err.Error())
		code = exitRun
	}
	// A client that disconnects mid-stream can keep its connection out of the
	// idle set until the deadline; every run has drained by now, so force-close
	// the stragglers instead of waiting again.
	if err := httpSrv.Shutdown(shutdownCtx); err != nil {
		logger.Warn("server.shutdown", "error", err.Error())
		_ = httpSrv.Close()
	}
	if serveErr != nil {
		if err := <-serveErr; err != nil {
			logger.Error("server.serve", "error", err.Error())
			code = exitRun
		}
	}

	logger.Info("server.stopped")
	return code
}

// openStore builds the configured persistence. A postgres store is opened and
// migrated before the listener starts, so a bad database fails at startup; the
// memory store is for local runs and says so.
func openStore(ctx context.Context, cfg *config.Config, logger *slog.Logger) (store.Store, error) {
	switch cfg.Store.Driver {
	case "postgres":
		dsn, err := cfg.ResolvePostgresDSN()
		if err != nil {
			return nil, err
		}
		st, err := postgres.Open(ctx, postgres.Config{
			DSN:            dsn,
			MaxConns:       cfg.Store.Postgres.MaxConns,
			MinConns:       cfg.Store.Postgres.MinConns,
			ConnectTimeout: time.Duration(cfg.Store.Postgres.ConnectTimeoutSeconds) * time.Second,
		})
		if err != nil {
			return nil, err
		}
		if err := st.Migrate(ctx); err != nil {
			_ = st.Close(ctx)
			return nil, err
		}
		logger.Info("store.ready",
			"driver", "postgres",
			"host", cfg.Store.Postgres.Host,
			"database", cfg.Store.Postgres.Database,
		)
		return st, nil
	default:
		logger.Warn("store.memory: runs do not survive a restart")
		return memory.New(), nil
	}
}

// tenantNames returns the configured tenant set for the authenticator.
func tenantNames(tenants map[string]config.TenantConfig) map[string]struct{} {
	names := make(map[string]struct{}, len(tenants))
	for name := range tenants {
		names[name] = struct{}{}
	}
	return names
}

// tenantPolicies maps each run's tenant to its readable roots, plus the union
// of roots used to validate the file tool once at startup.
//
// Dev-local mode gets exactly the single tools root: the reserved local tenant
// never widens access.
func tenantPolicies(cfg *config.Config, devLocal bool) (map[string]runmgr.TenantPolicy, []string) {
	if devLocal {
		roots := []string{cfg.Tools.AllowedRoot}
		return map[string]runmgr.TenantPolicy{localTenantID: {AllowedRoots: roots}}, roots
	}

	policies := make(map[string]runmgr.TenantPolicy, len(cfg.Server.Tenants))
	seen := make(map[string]struct{}, len(cfg.Server.Tenants))
	roots := make([]string, 0, len(cfg.Server.Tenants))
	for name, tenant := range cfg.Server.Tenants {
		policies[name] = runmgr.TenantPolicy{
			AllowedRoots: append([]string(nil), tenant.AllowedRoots...),
		}
		for _, root := range tenant.AllowedRoots {
			if _, duplicate := seen[root]; duplicate {
				continue
			}
			seen[root] = struct{}{}
			roots = append(roots, root)
		}
	}
	// Validate roots in a stable order so a bad configuration reports the same
	// error on every start.
	sort.Strings(roots)
	return policies, roots
}

// printError reports a startup failure on stderr. A failed write has nowhere
// left to go: the process is already exiting.
func printError(w io.Writer, err error) {
	_, _ = fmt.Fprintf(w, "error: %v\n", err)
}

// options are the command-line overrides layered on top of the config file.
type options struct {
	config      string
	addr        string
	version     bool
	healthcheck bool
}

func parseFlags(args []string, stdout, stderr io.Writer) (options, int) {
	fs := flag.NewFlagSet("server", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.Usage = func() {}

	var opts options
	fs.StringVar(&opts.config, "config", "", "YAML configuration file (JSON also accepted); empty uses built-in defaults")
	fs.StringVar(&opts.addr, "addr", "", "listen address; overrides server.addr (with -healthcheck: probe target)")
	fs.BoolVar(&opts.version, "version", false, "print build version and exit")
	fs.BoolVar(&opts.healthcheck, "healthcheck", false, "probe /readyz at -addr and exit 0 (ready) or 1 (not ready)")

	err := fs.Parse(args)
	switch {
	case errors.Is(err, flag.ErrHelp):
		printUsage(stdout, fs)
		return options{}, exitOK
	case err != nil:
		printError(stderr, err)
		printUsage(stderr, fs)
		return options{}, exitUse
	}
	if fs.NArg() > 0 {
		printError(stderr, fmt.Errorf("unexpected argument %q", fs.Arg(0)))
		printUsage(stderr, fs)
		return options{}, exitUse
	}
	return opts, flagDone
}

func printUsage(w io.Writer, fs *flag.FlagSet) {
	_, _ = fmt.Fprintln(w, "Usage: server [flags]")
	_, _ = fmt.Fprintln(w)
	_, _ = fmt.Fprintln(w, "Serve the SimpleAgent HTTP API: create runs, poll and cancel them, stream events.")
	_, _ = fmt.Fprintln(w)
	_, _ = fmt.Fprintln(w, "Authentication is a static Bearer key per tenant. With no key configured the")
	_, _ = fmt.Fprintf(w, "process only listens on a loopback address and injects the reserved tenant %q.\n", localTenantID)
	_, _ = fmt.Fprintln(w)
	_, _ = fmt.Fprintln(w, "Flags:")
	fs.SetOutput(w)
	fs.PrintDefaults()
	fs.SetOutput(io.Discard)
	_, _ = fmt.Fprintln(w)
	_, _ = fmt.Fprintln(w, "Examples:")
	_, _ = fmt.Fprintln(w, "  server -config config.example.yaml")
	_, _ = fmt.Fprintln(w, "  SIMPLEAGENT_API_KEYS=acme:secret server -config config.example.yaml -addr 0.0.0.0:8080")
	_, _ = fmt.Fprintln(w, "  server -healthcheck -addr 127.0.0.1:8080")
}
