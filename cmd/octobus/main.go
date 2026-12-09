package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"octobus/internal/accesslog"
	"octobus/internal/admin"
	"octobus/internal/businessattribution"
	"octobus/internal/cli"
	"octobus/internal/daemonlog"
	"octobus/internal/domain"
	"octobus/internal/egressrules"
	"octobus/internal/hardening"
	"octobus/internal/packageimport"
	"octobus/internal/protocol"
	"octobus/internal/server"
	"octobus/internal/store"
	"octobus/internal/supervisor"

	"github.com/spf13/cobra"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/h2c"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string) error {
	cmd := newRootCommand(cli.New())
	cmd.SetArgs(args)
	return cmd.Execute()
}

func newRootCommand(adminCLI *cli.CLI) *cobra.Command {
	if adminCLI.AdminAddr == "" {
		adminCLI.AdminAddr = envDefault("OCTOBUS_ADDR", "127.0.0.1:9000")
	}
	return adminCLI.Command(newServeCommand(&adminCLI.AdminAddr), businessattribution.NewCommand())
}

func newServeCommand(addr *string) *cobra.Command {
	var dataDir string
	var dev bool
	var runtimeHardening string
	var httpHeaderForward []string
	var onDemandTimeoutText string
	var onDemandMaxOutputText string
	var onDemandConcurrency int
	var stzIdleTTLText string
	var scaleToZeroMaxInstances int
	var stzIdleTTLSet bool
	var scaleToZeroMaxSet bool
	var reconcileIntervalText string
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Run the Octobus daemon",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			forwardSource := "--http-header-forward"
			if !cmd.Flags().Changed("http-header-forward") {
				forwardSource = "OCTOBUS_HTTP_HEADER_FORWARD"
				if value := os.Getenv(forwardSource); value != "" {
					httpHeaderForward = strings.Split(value, ",")
				}
			}
			headerForwards, err := protocol.ParseHTTPHeaderForwards(httpHeaderForward)
			if err != nil {
				return fmt.Errorf("%s: %w", forwardSource, err)
			}
			source := "--runtime-hardening"
			if !cmd.Flags().Changed("runtime-hardening") {
				runtimeHardening = os.Getenv("OCTOBUS_RUNTIME_HARDENING")
				source = "OCTOBUS_RUNTIME_HARDENING"
			}
			level, err := hardening.ParseLevel(runtimeHardening)
			if err != nil {
				return fmt.Errorf("%s: %w", source, err)
			}
			if !cmd.Flags().Changed("on-demand-timeout") {
				onDemandTimeoutText = os.Getenv("OCTOBUS_ONDEMAND_TIMEOUT")
			}
			if !cmd.Flags().Changed("on-demand-max-output") {
				onDemandMaxOutputText = os.Getenv("OCTOBUS_ONDEMAND_MAX_OUTPUT")
			}
			if !cmd.Flags().Changed("on-demand-concurrency") {
				if v := os.Getenv("OCTOBUS_ONDEMAND_CONCURRENCY"); v != "" {
					parsed, parseErr := strconv.Atoi(v)
					if parseErr != nil {
						return fmt.Errorf("OCTOBUS_ONDEMAND_CONCURRENCY: %w", parseErr)
					}
					onDemandConcurrency = parsed
				}
			}
			if !cmd.Flags().Changed("scale-to-zero-idle-ttl") {
				stzIdleTTLText = os.Getenv("OCTOBUS_SCALE_TO_ZERO_IDLE_TTL")
			}
			stzIdleTTLSet = strings.TrimSpace(stzIdleTTLText) != ""
			if !cmd.Flags().Changed("scale-to-zero-max-instances") {
				if v := os.Getenv("OCTOBUS_SCALE_TO_ZERO_MAX_INSTANCES"); v != "" {
					parsed, parseErr := strconv.Atoi(v)
					if parseErr != nil {
						return fmt.Errorf("OCTOBUS_SCALE_TO_ZERO_MAX_INSTANCES: %w", parseErr)
					}
					if parsed < 0 {
						return fmt.Errorf("OCTOBUS_SCALE_TO_ZERO_MAX_INSTANCES must not be negative")
					}
					scaleToZeroMaxInstances = parsed
					scaleToZeroMaxSet = true
				}
			} else {
				if scaleToZeroMaxInstances < 0 {
					return fmt.Errorf("scale-to-zero-max-instances must not be negative")
				}
				scaleToZeroMaxSet = true
			}
			if !cmd.Flags().Changed("reconcile-interval") {
				reconcileIntervalText = os.Getenv("OCTOBUS_RECONCILE_INTERVAL")
			}
			onDemandTimeout, err := parseOptionalDuration("on-demand-timeout", onDemandTimeoutText)
			if err != nil {
				return err
			}
			onDemandMaxOutput, err := parseOptionalBytes("on-demand-max-output", onDemandMaxOutputText)
			if err != nil {
				return err
			}
			stzIdleTTL, err := parseOptionalDurationAllowZero("scale-to-zero-idle-ttl", stzIdleTTLText)
			if err != nil {
				return err
			}
			reconcileInterval, err := parseOptionalDuration("reconcile-interval", reconcileIntervalText)
			if err != nil {
				return err
			}
			return serve(serveOptions{
				dataDir:                 dataDir,
				addr:                    *addr,
				dev:                     dev,
				runtimeHardening:        level,
				httpHeaderForwards:      headerForwards,
				onDemandTimeout:         onDemandTimeout,
				onDemandMaxOutputBytes:  onDemandMaxOutput,
				onDemandConcurrency:     onDemandConcurrency,
				stzIdleTTL:              stzIdleTTL,
				stzIdleTTLSet:           stzIdleTTLSet,
				scaleToZeroMaxInstances: scaleToZeroMaxInstances,
				scaleToZeroMaxSet:       scaleToZeroMaxSet,
				reconcileInterval:       reconcileInterval,
			})
		},
	}
	cmd.Flags().StringVar(&dataDir, "data-dir", defaultDataDir(), "octobus data directory")
	cmd.Flags().StringSliceVar(&httpHeaderForward, "http-header-forward", nil, "copy HTTP headers to service metadata: SOURCE=x-octobus-ext-NAME (repeatable or comma-separated; env OCTOBUS_HTTP_HEADER_FORWARD; forwarding only, no authentication)")
	cmd.Flags().BoolVar(&dev, "dev", false, "seed a fixed development admin token when none exists; requires a loopback listen address (not for production)")
	cmd.Flags().StringVar(&runtimeHardening, "runtime-hardening", string(hardening.LevelOff), "restrictions applied to service runtimes: off, or node for an environment allowlist plus the Node.js permission model (requires Node.js 22.13+, 23.5+, or 24+; env OCTOBUS_RUNTIME_HARDENING)")
	cmd.Flags().StringVar(&onDemandTimeoutText, "on-demand-timeout", "", "per-invocation timeout for on-demand runtimes (default 30s; env OCTOBUS_ONDEMAND_TIMEOUT)")
	cmd.Flags().StringVar(&onDemandMaxOutputText, "on-demand-max-output", "", "stdout/stderr byte limit for one on-demand invocation (default 8388608; env OCTOBUS_ONDEMAND_MAX_OUTPUT)")
	cmd.Flags().IntVar(&onDemandConcurrency, "on-demand-concurrency", 0, "maximum concurrent on-demand processes (default 32; env OCTOBUS_ONDEMAND_CONCURRENCY)")
	cmd.Flags().StringVar(&stzIdleTTLText, "scale-to-zero-idle-ttl", "", "idle duration before a warm scale-to-zero instance is parked (default 15m; 0s disables idle parking; env OCTOBUS_SCALE_TO_ZERO_IDLE_TTL)")
	cmd.Flags().IntVar(&scaleToZeroMaxInstances, "scale-to-zero-max-instances", -1, "maximum warm scale-to-zero instances before LRU eviction (default 32; 0 disables the cap; env OCTOBUS_SCALE_TO_ZERO_MAX_INSTANCES)")
	cmd.Flags().StringVar(&reconcileIntervalText, "reconcile-interval", "", "period between runtime process reconciliation passes (default 5m; env OCTOBUS_RECONCILE_INTERVAL)")
	return cmd
}

type serveOptions struct {
	dataDir            string
	addr               string
	dev                bool
	runtimeHardening   hardening.Level
	httpHeaderForwards protocol.HTTPHeaderForwards
	// Zero values keep the on-demand defaults.
	onDemandTimeout        time.Duration
	onDemandMaxOutputBytes int64
	onDemandConcurrency    int
	// An unset scale-to-zero pair keeps the defaults; an explicit zero
	// disables the idle park (0s) or the warm-pool cap (0). reconcileInterval
	// zero keeps its default.
	stzIdleTTL              time.Duration
	stzIdleTTLSet           bool
	scaleToZeroMaxInstances int
	scaleToZeroMaxSet       bool
	reconcileInterval       time.Duration
	checkNode               func(context.Context) (hardening.Node, error)
	stderr                  io.Writer
	logger                  *slog.Logger
	startupInventory        func(context.Context, *slog.Logger, *store.Store) error
}

func parseOptionalDuration(name, value string) (time.Duration, error) {
	if strings.TrimSpace(value) == "" {
		return 0, nil
	}
	parsed, err := time.ParseDuration(value)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", name, err)
	}
	if parsed <= 0 {
		return 0, fmt.Errorf("%s must be positive", name)
	}
	return parsed, nil
}

// parseOptionalDurationAllowZero additionally accepts an explicit zero, which
// for scale-to-zero settings means "disable": a 0s TTL disables idle parking
// and a 0-instance cap disables LRU eviction. An empty value still means "use
// the default".
func parseOptionalDurationAllowZero(name, value string) (time.Duration, error) {
	if strings.TrimSpace(value) == "" {
		return 0, nil
	}
	parsed, err := time.ParseDuration(value)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", name, err)
	}
	if parsed < 0 {
		return 0, fmt.Errorf("%s must not be negative", name)
	}
	return parsed, nil
}

func parseOptionalBytes(name, value string) (int64, error) {
	if strings.TrimSpace(value) == "" {
		return 0, nil
	}
	parsed, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", name, err)
	}
	if parsed <= 0 {
		return 0, fmt.Errorf("%s must be positive", name)
	}
	return parsed, nil
}

const (
	bootstrapAdminTokenID   = "bootstrap-admin"
	bootstrapAdminTokenName = "Bootstrap admin"
	devAdminTokenID         = "dev-admin"
	devAdminTokenName       = "Development admin"
	devAdminTokenSecret     = "octobus-dev-admin-token"
)

type adminAuthOptions struct {
	dev  bool
	addr string
	warn io.Writer
}

func serve(opts serveOptions) error {
	if opts.dev {
		if err := requireDevLoopback(opts.addr); err != nil {
			return err
		}
	}
	stderr := opts.stderr
	if stderr == nil {
		stderr = os.Stderr
	}
	logger := opts.logger
	if logger == nil {
		logger = daemonlog.New(stderr)
	}
	dataDir, err := filepath.Abs(opts.dataDir)
	if err != nil {
		return fmt.Errorf("resolve data dir: %w", err)
	}
	logger.Info("daemon_starting", "addr", opts.addr, "data_dir", dataDir, "runtime_hardening", string(opts.runtimeHardening))
	if sources := opts.httpHeaderForwards.CredentialSources(); len(sources) > 0 {
		logger.Warn("http_header_forward_credentials", "sources", strings.Join(sources, ","), "detail", "forwarded values are visible to the service package; do not forward admin or capset credentials to untrusted packages")
	}
	var runtimeNode hardening.Node
	var runtimeRulesPath string
	if opts.runtimeHardening == hardening.LevelNode {
		// Written before the node check, which loads it: rules that are missing
		// or unreadable fail startup here rather than once the daemon serves.
		runtimeRulesPath, err = egressrules.Ensure(dataDir)
		if err != nil {
			return fmt.Errorf("runtime hardening: %w", err)
		}
		checkNode := func(ctx context.Context) (hardening.Node, error) {
			return hardening.CheckNode(ctx, runtimeRulesPath)
		}
		if opts.checkNode != nil {
			checkNode = opts.checkNode
		}
		checkCtx, cancel := context.WithTimeout(context.Background(), nodeCheckTimeout)
		runtimeNode, err = checkNode(checkCtx)
		cancel()
		if err != nil {
			return fmt.Errorf("runtime hardening: %w", err)
		}
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return err
	}
	st, err := store.Open(filepath.Join(dataDir, "octobus.db"))
	if err != nil {
		return err
	}
	defer st.Close()
	importer := &packageimport.Importer{DataDir: dataDir, Store: st}
	if !opts.dev {
		if err := checkLeftoverDevAdminToken(context.Background(), st, opts.addr, stderr); err != nil {
			return err
		}
	}
	accessLogger, err := accesslog.Open(dataDir)
	if err != nil {
		return fmt.Errorf("open access log: %w", err)
	}
	defer accessLogger.Close()
	gateway := &protocol.Gateway{
		Store:                  st,
		HTTPHeaderForwards:     opts.httpHeaderForwards,
		DataDir:                dataDir,
		AccessLogger:           accessLogger,
		Logger:                 logger,
		RuntimeHardening:       opts.runtimeHardening,
		RuntimeNode:            runtimeNode,
		RuntimeRulesPath:       runtimeRulesPath,
		OnDemandTimeout:        opts.onDemandTimeout,
		OnDemandMaxOutputBytes: opts.onDemandMaxOutputBytes,
		OnDemandConcurrency:    opts.onDemandConcurrency,
	}
	sup := supervisor.New(dataDir, st)
	sup.Logger = logger
	sup.RuntimeHardening = opts.runtimeHardening
	sup.RuntimeNode = runtimeNode
	sup.RuntimeRulesPath = runtimeRulesPath
	sup.OnInstanceChanged = gateway.InvalidateInstance
	gateway.ScaleToZeroWarmer = sup
	ctx, stop := signal.NotifyContext(context.Background(), shutdownSignals(opts.runtimeHardening, signal.Ignored(syscall.SIGHUP))...)
	defer stop()
	// Take the port before touching the data dir. The startup steps below are
	// destructive — they finish interrupted commits, delete abandoned staging
	// trees and start instances — and nothing guards a data dir across
	// processes, so a second `serve` on the same data dir would run them and
	// then exit on the bind. Failing on the bind first is the cheap guard.
	publicListener, err := net.Listen("tcp", opts.addr)
	if err != nil {
		return err
	}
	// The steps below can still fail and return, and Shutdown closes the
	// listener on the way out, so this only matters on those paths — where
	// leaving the port bound would keep it unusable for the rest of the process.
	defer func() { _ = publicListener.Close() }()
	// Finish interrupted commits before instances are recovered, so that a
	// restored service dir is in place before anything starts from it.
	if recovery, err := importer.RecoverServiceDirs(ctx); err != nil {
		logger.Warn("recover_service_dirs_failed", "error", err)
	} else if len(recovery.Restored) > 0 || len(recovery.Discarded) > 0 || len(recovery.Staging) > 0 {
		logger.Warn("recover_service_dirs_done", "restored", recovery.Restored, "discarded", recovery.Discarded, "staging", recovery.Staging)
	}
	logger.Info("recover_enabled_started")
	recovered, err := sup.RecoverEnabled(ctx)
	// The scale-to-zero loop owns idle parking and LRU eviction; the reconcile loop is
	// the leak backstop. Both stop with the supervisor's lifecycle context.
	stzIdleTTL := supervisor.DefaultScaleToZeroIdleTTL
	if opts.stzIdleTTLSet {
		stzIdleTTL = opts.stzIdleTTL
	}
	maxWarm := supervisor.DefaultScaleToZeroMaxInstances
	if opts.scaleToZeroMaxSet {
		maxWarm = opts.scaleToZeroMaxInstances
	}
	sup.StartScaleToZeroLoop(ctx, stzIdleTTL, maxWarm)
	sup.StartReconcileLoop(ctx, reconcileIntervalOrDefault(opts.reconcileInterval))
	supervisorShutdownNeeded := true
	shutdownSupervisorOnce := func() {
		if !supervisorShutdownNeeded {
			return
		}
		supervisorShutdownNeeded = false
		shutdownSupervisor(logger, sup)
	}
	defer shutdownSupervisorOnce()
	if err != nil {
		logger.Warn("recover_enabled_failed", "error", err)
	}
	logger.Info("recover_enabled_done", "count", recovered)
	// Shared runtime trees are published per distinct content, so superseded
	// ones accumulate for the life of the daemon unless reclaimed.
	if removed, err := (&packageimport.Importer{DataDir: dataDir}).SweepOrphanedTrees(ctx, time.Now(), packageimport.OrphanTreeMinAge); err != nil {
		logger.Warn("sweep_orphaned_trees_failed", "error", err)
	} else if len(removed) > 0 {
		logger.Info("sweep_orphaned_trees_done", "count", len(removed))
	}
	startupInventory := logStartupInventory
	if opts.startupInventory != nil {
		startupInventory = opts.startupInventory
	}
	if err := startupInventory(ctx, logger, st); err != nil {
		return err
	}
	if err := initializeAdminAuth(ctx, st, adminAuthOptions{dev: opts.dev, addr: opts.addr, warn: stderr}); err != nil {
		return fmt.Errorf("initialize admin authentication: %w", err)
	}
	adminServer := &admin.Server{Store: st, Importer: importer, Supervisor: sup, Gateway: gateway, AccessLogPath: filepath.Join(dataDir, accesslog.FileName), Logger: logger, RequireAdminToken: true}
	grpcServer := protocol.GRPCServer(gateway)
	publicServer := admin.NewHTTPServer(opts.addr, h2c.NewHandler(server.CombinedHandler(adminServer.Handler(), grpcServer, gateway), &http2.Server{}))
	serverErr := make(chan error, 1)
	go func() {
		if err := publicServer.Serve(publicListener); err != nil && err != http.ErrServerClosed {
			serverErr <- err
			return
		}
		serverErr <- nil
	}()
	logger.Info("daemon_listening", "addr", opts.addr)
	select {
	case err := <-serverErr:
		if err != nil {
			logger.Error("daemon_server_error", "error", err)
			stop()
			logger.Info("daemon_shutdown_started")
			grpcServer.GracefulStop()
			_ = gateway.Close()
			shutdownSupervisorOnce()
			logger.Info("daemon_shutdown_done")
			return err
		}
	case <-ctx.Done():
		logger.Info("daemon_shutdown_started")
		_ = publicServer.Shutdown(context.Background())
		grpcServer.GracefulStop()
		_ = gateway.Close()
		shutdownSupervisorOnce()
		<-serverErr
		logger.Info("daemon_shutdown_done")
	}
	return nil
}

func shutdownSupervisor(logger *slog.Logger, sup *supervisor.Supervisor) {
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := sup.Shutdown(shutdownCtx); err != nil {
		logger.Warn("daemon_supervisor_shutdown_failed", "error", err)
	}
}

func reconcileIntervalOrDefault(v time.Duration) time.Duration {
	if v > 0 {
		return v
	}
	return supervisor.DefaultReconcileInterval
}

func initializeAdminAuth(ctx context.Context, st *store.Store, opts adminAuthOptions) error {
	if opts.dev {
		if err := requireDevLoopback(opts.addr); err != nil {
			return err
		}
	}
	requires, err := st.AdminRequiresToken(ctx)
	if err != nil {
		return err
	}
	if requires {
		return nil
	}
	secret := os.Getenv("OCTOBUS_BOOTSTRAP_ADMIN_TOKEN")
	if secret != "" {
		_, err = st.AddAdminToken(ctx, domain.AdminToken{ID: bootstrapAdminTokenID, Name: bootstrapAdminTokenName}, secret)
		if err != nil {
			return fmt.Errorf("provision bootstrap admin token: %w", err)
		}
		return nil
	}
	if opts.dev {
		_, err = st.AddAdminToken(ctx, domain.AdminToken{ID: devAdminTokenID, Name: devAdminTokenName}, devAdminTokenSecret)
		if err != nil {
			return fmt.Errorf("provision development admin token: %w", err)
		}
		warn := opts.warn
		if warn == nil {
			warn = os.Stderr
		}
		fmt.Fprintf(warn, "warning: --dev seeded a fixed admin token; do not use this mode in production\nexport OCTOBUS_ADMIN_TOKEN=%s\n", devAdminTokenSecret)
		return nil
	}
	return errors.New("admin token authentication is not initialized; set OCTOBUS_BOOTSTRAP_ADMIN_TOKEN or start with --dev")
}

func requireDevLoopback(addr string) error {
	ok, err := listenAddrIsLoopback(addr)
	if err != nil {
		return fmt.Errorf("dev mode: parse listen address %q: %w", addr, err)
	}
	if !ok {
		return fmt.Errorf("dev mode requires a loopback listen address, got %q; use OCTOBUS_BOOTSTRAP_ADMIN_TOKEN instead of --dev", addr)
	}
	return nil
}

func checkLeftoverDevAdminToken(ctx context.Context, st *store.Store, addr string, warn io.Writer) error {
	_, err := st.GetAdminToken(ctx, devAdminTokenID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if warn == nil {
		warn = os.Stderr
	}
	fmt.Fprintf(warn, "warning: data directory has development admin token id=%s; do not use this token in production\n", devAdminTokenID)
	ok, err := listenAddrIsLoopback(addr)
	if err != nil {
		return fmt.Errorf("parse listen address %q: %w", addr, err)
	}
	if !ok {
		return fmt.Errorf("development admin token cannot be used with a non-loopback listen address, got %q; bind loopback or use a fresh data directory with OCTOBUS_BOOTSTRAP_ADMIN_TOKEN", addr)
	}
	return nil
}

func listenAddrIsLoopback(addr string) (bool, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false, err
	}
	if host == "" {
		return false, nil
	}
	if strings.EqualFold(host, "localhost") {
		return true, nil
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false, nil
	}
	return ip.IsLoopback(), nil
}

func logStartupInventory(ctx context.Context, logger *slog.Logger, st *store.Store) error {
	logger = daemonlog.OrNop(logger)
	capsets, err := st.ListCapsets(ctx)
	if err != nil {
		return fmt.Errorf("list startup capsets: %w", err)
	}
	instances, err := st.ListInstances(ctx)
	if err != nil {
		return fmt.Errorf("list startup instances: %w", err)
	}
	logger.Info("startup_inventory", "capsets", len(capsets), "instances", len(instances))
	for _, capset := range capsets {
		logger.Info("startup_capset", "capset_id", capset.ID, "enabled", capset.Enabled, "name", capset.Name)
	}
	for _, inst := range instances {
		logger.Info("startup_instance", "instance_id", inst.ID, "service_id", inst.ServiceID, "enabled", inst.Enabled, "status", inst.Status, "listen_addr", inst.ListenAddr)
	}
	return nil
}

func defaultDataDir() string {
	if v := os.Getenv("OCTOBUS_DATA_DIR"); v != "" {
		return v
	}
	return ".octobus"
}

// shutdownSignals lists the signals that trigger a graceful shutdown. At level
// node SIGHUP is included too: runtimes run in their own process group there,
// so a terminal hangup reaches only the daemon, and without a graceful
// shutdown they would outlive it. At level off they share the daemon's group
// and exit with it, as before. A daemon started with SIGHUP ignored
// (sighupIgnored), as under nohup, keeps ignoring it, since subscribing would
// undo that.
func shutdownSignals(level hardening.Level, sighupIgnored bool) []os.Signal {
	signals := []os.Signal{os.Interrupt, syscall.SIGTERM}
	if level == hardening.LevelNode && !sighupIgnored {
		signals = append(signals, syscall.SIGHUP)
	}
	return signals
}

// nodeCheckTimeout bounds the startup node checks, the version query and the
// NODE_OPTIONS probe, so a hung node on PATH cannot stall daemon startup.
const nodeCheckTimeout = 10 * time.Second

func envDefault(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
