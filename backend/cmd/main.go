package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	nethttp "net/http"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"go.uber.org/zap"

	"github.com/dbulashev/dasha/internal/auth"
	"github.com/dbulashev/dasha/internal/autosnapshot"
	"github.com/dbulashev/dasha/internal/config"
	"github.com/dbulashev/dasha/internal/deps"
	"github.com/dbulashev/dasha/internal/http"
	"github.com/dbulashev/dasha/internal/httpx"
	"github.com/dbulashev/dasha/internal/piicatalog"
	"github.com/dbulashev/dasha/internal/repository"
	"github.com/dbulashev/dasha/internal/storage"
	"github.com/dbulashev/dasha/internal/telemetry"
	"github.com/dbulashev/dasha/internal/version"
)

// shutdownTimeout stays under the Helm chart's terminationGracePeriodSeconds (30s),
// so in-flight requests are cut by us rather than by SIGKILL.
const shutdownTimeout = 25 * time.Second

const metricsShutdownTimeout = 5 * time.Second

func main() {
	ctx, cancel := signal.NotifyContext(
		context.Background(),
		syscall.SIGINT,
		syscall.SIGTERM,
	)

	defer cancel()

	cobra.CheckErr(Execute(ctx))
}

func Execute(ctx context.Context) error {
	var dasha = &cobra.Command{ //nolint: exhaustruct
		Use:   "",
		Short: "dasha",
		CompletionOptions: cobra.CompletionOptions{ //nolint: exhaustruct
			DisableDefaultCmd: true,
		},
		RunE: dashaExec,
	}

	dasha.AddCommand(migrateCmd())
	dasha.AddCommand(autosnapshotCmd())

	return dasha.ExecuteContext(ctx) //nolint:wrapcheck
}

func migrateCmd() *cobra.Command {
	return &cobra.Command{ //nolint: exhaustruct
		Use:   "migrate",
		Short: "Create snapshot storage tables and partitions",
		RunE:  migrateExec,
	}
}

func migrateExec(cmd *cobra.Command, _ []string) error {
	container := deps.NewContainer()

	cfg := container.Config()
	logger := container.Logger()

	if !cfg.Storage.Enabled() && cfg.Storage.MigrationDSN() == "" {
		logger.Info("storage is not configured, skipping migration")

		return nil
	}

	// Use the DDL-capable connection (dsn_migration), falling back to dsn.
	return storage.Migrate(cmd.Context(), cfg.Storage.MigrationDSN(), logger)
}

func autosnapshotCmd() *cobra.Command {
	return &cobra.Command{ //nolint: exhaustruct
		Use:   "autosnapshot",
		Short: "Run the auto-snapshot daemon (leader-elected, polls clusters for trigger conditions)",
		RunE:  autosnapshotExec,
	}
}

func autosnapshotExec(cmd *cobra.Command, _ []string) error {
	container := deps.NewContainer()

	cfg := container.Config()
	logger := container.Logger()

	_ = zap.ReplaceGlobals(logger)

	defer func(l *zap.Logger) {
		if err := l.Sync(); err != nil {
			log.Printf("can`t sync zap logs: %s", err)
		}
	}(logger)

	if !cfg.Storage.Enabled() {
		logger.Fatal("storage.dsn is not configured; autosnapshot requires storage")
	}

	logger.Info("starting Dasha autosnapshot",
		zap.String("buildNumber", version.GetBuildNumber()),
		zap.String("buildDate", version.ResolvedBuildDate()),
	)

	// Up before runBackground: a replica waiting in leader.Acquire must answer
	// scrapes as "not the leader".
	stopMetrics, err := startMetrics(cfg.Telemetry, telemetry.ModeAutosnapshot, config.DefaultAutosnapshotMetricsListen, logger)
	if err != nil {
		return err
	}

	defer stopMetrics()

	st, err := storage.New(cmd.Context(), cfg.Storage, logger)
	if err != nil {
		return fmt.Errorf("initialize storage: %w", err)
	}

	defer st.Close()

	if engine := container.Discovery(); engine != nil {
		if err := engine.Start(cmd.Context()); err != nil {
			logger.Warn("failed to start discovery engine", zap.Error(err))
		}
	}

	// Dedicated repository with the daemon pool profile (e.g. short idle time so
	// the daemon frees monitoring-user connections between polls).
	repo := repository.NewRepositoryPgxPool(
		container.Clusters(),
		container.LogSources(),
		// The daemon builds no index advisor report, so it needs no plan evidence.
		nil,
		cfg.PgStatsView,
		cfg.PgssResetFunction,
		cfg.EffectiveAutosnapshotPool(),
		cfg.SchemaLint,
		cfg.IndexAdvisor,
		cfg.HealthScore.DatabaseConcurrency,
		logger,
	)

	var pii *piicatalog.Runner

	if cfg.PIICatalog.Enabled {
		pii, err = piicatalog.NewRunner(cfg.PIICatalog, container.Clusters(), repo, st, logger)
		if err != nil {
			return fmt.Errorf("pii catalog: %w", err)
		}
	}

	daemon := autosnapshot.NewDaemon(container.Clusters(), repo, st, logger)

	if err := runBackground(cmd.Context(), st, cfg.Storage.LeaderElection, daemon, pii, logger); err != nil {
		return err
	}

	logger.Info("autosnapshot shutdown complete")

	return nil
}

// runBackground runs the background jobs under the advisory-lock leader
// (opt-in, storage.leader_election: the dedicated session is incompatible with
// transaction-pooling proxies). pii is nil when the PII catalog is disabled.
func runBackground(
	ctx context.Context, st *storage.Storage, leaderElection bool,
	daemon *autosnapshot.Daemon, pii *piicatalog.Runner, logger *zap.Logger,
) error {
	leader := autosnapshot.NewLeader(st, logger)

	if leaderElection {
		if err := leader.Acquire(ctx); err != nil {
			return fmt.Errorf("autosnapshot: acquire leader: %w", err)
		}

		defer leader.Release()
	} else {
		leader.Standalone()
	}

	// Jobs are cancelled, then waited for, so they stop writing before the
	// caller closes storage, even when the daemon returns on its own.
	var wg sync.WaitGroup
	defer wg.Wait()

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Heartbeat always runs so UI liveness works regardless of leader election.
	wg.Go(func() { leader.RunHeartbeat(ctx) })

	if pii != nil {
		wg.Go(func() { pii.Run(ctx) })
	}

	if err := daemon.Run(ctx); err != nil {
		return fmt.Errorf("autosnapshot daemon: %w", err)
	}

	return nil
}

// startMetrics returns a no-op stop when the endpoint is disabled.
func startMetrics(cfg config.TelemetryConfig, mode telemetry.Mode, defaultListen string, logger *zap.Logger) (func(), error) {
	if !cfg.Metrics.IsEnabled() {
		logger.Info("metrics endpoint disabled")

		return func() {}, nil
	}

	stop, err := telemetry.Serve(mode, cfg.Metrics.ListenOr(defaultListen), logger)
	if err != nil {
		return nil, fmt.Errorf("metrics endpoint: %w; "+
			"change telemetry.metrics.listen (DASHA_TELEMETRY_METRICS_LISTEN) or turn it off with "+
			"telemetry.metrics.enabled: false (DASHA_TELEMETRY_METRICS_ENABLED)", err)
	}

	return func() {
		ctx, cancel := context.WithTimeout(context.Background(), metricsShutdownTimeout)
		defer cancel()

		if err := stop(ctx); err != nil {
			logger.Warn("stop metrics endpoint", zap.Error(err))
		}
	}, nil
}

func dashaExec(cmd *cobra.Command, _ []string) error {
	container := deps.NewContainer()

	logger := container.Logger()

	_ = zap.ReplaceGlobals(logger)

	defer func(l *zap.Logger) {
		if err := l.Sync(); err != nil {
			log.Printf("can`t sync zap logs: %s", err)
		}
	}(logger)

	serverLogger := logger.With(
		zap.String("buildNumber", version.GetBuildNumber()),
		zap.String("buildDate", version.ResolvedBuildDate()),
	)

	serverLogger.Sugar().Infof("starting Dasha")

	// Deferred first, so it stops after the API has drained.
	stopMetrics, err := startMetrics(container.Config().Telemetry, telemetry.ModeAPI, config.DefaultMetricsListen, serverLogger)
	if err != nil {
		serverLogger.Fatal("failed to start metrics endpoint", zap.Error(err))
	}

	defer stopMetrics()

	engine := container.Discovery()
	if engine != nil {
		if err := engine.Start(cmd.Context()); err != nil {
			serverLogger.Warn("failed to start discovery engine", zap.Error(err))
		}
	}

	// /readyz does not wait for storage and auth: both are set up synchronously
	// before Serve. Add them to Readiness if that changes.
	st, err := storage.New(cmd.Context(), container.Config().Storage, serverLogger)
	if err != nil {
		serverLogger.Fatal("failed to initialize storage", zap.Error(err))
	}

	if st != nil {
		defer st.Close()
	}

	container.ProvideStorage(st)

	// Personal access tokens are resolved against snapshot storage; nil disables them.
	resolver := deps.NewPATResolver(st, serverLogger)

	authMW, err := container.AuthMiddlewares(cmd.Context(), resolver)
	if err != nil {
		serverLogger.Fatal("failed to initialize auth", zap.Error(err))
	}

	defer authMW.Stop()

	logSearch := container.Config().LogSearch
	logsSvc := container.Logs()

	groups := make(map[string]auth.RateLimitGroup, len(logSearch.Sources))
	for name, src := range logSearch.Sources {
		groups[name] = auth.RateLimitGroup{User: src.RateLimit, Admin: src.AdminRateLimit}
	}

	logsRL := auth.NewPathRateLimiter(
		auth.LimiterLogs,
		[]string{
			"/api/logs", "/api/logs/check", "/api/logs/insights",
			"/api/logs/plans", "/api/logs/plans/compare",
		},
		auth.RateLimitGroup{User: logSearch.RateLimit, Admin: logSearch.AdminRateLimit},
		groups,
		func(r *nethttp.Request) string {
			return logsSvc.SourceName(r.Context(), r.URL.Query().Get("cluster_name"))
		},
		logger,
	)

	defer logsRL.Stop()

	// A comparison reads two windows, so it carries a limit of its own on top of
	// the budget its source is given.
	compareLimit := container.Config().LogInsights.CompareRateLimit
	compareRL := auth.NewPathRateLimiter(
		auth.LimiterLogsCompare,
		[]string{"/api/logs/plans/compare"},
		auth.RateLimitGroup{User: compareLimit, Admin: compareLimit},
		nil,
		nil,
		logger,
	)

	defer compareRL.Stop()

	logsRateLimit := func(next httpx.HandlerFunc) httpx.HandlerFunc {
		return logsRL.Middleware(compareRL.Middleware(next))
	}

	d := http.NewDashaHandlers(
		container.Config(), container.Repository(), container.Metrics(), logsSvc, container.HandlerServices(),
	)
	httpServerCfg := container.Config().HTTPServer

	piiGate := auth.NewPIICatalogGate(container.Config().PIICatalog, serverLogger)

	opts := []http.ServeOptFunc{http.WithTimeouts(httpServerCfg)}
	// A nil *discovery.Engine is not a nil Readiness and would panic on Done.
	if engine != nil {
		opts = append(opts, http.WithReadiness(engine))
	}

	svc := http.New(
		d, authMW.RequireHTTPS, authMW.RateLimit, logsRateLimit, authMW.Auth, authMW.Casbin, piiGate, logger,
		opts...,
	)
	svc.WithBasePath(container.Config().BasePath)

	if container.Config().Auth.Mode == config.AuthModeOIDC {
		auth.RegisterBFFRoutes(svc.Mux, authMW.OIDCProvider, authMW.SessionManager, deps.NewLoginRecorder(st), logger)
	}

	if httpServerCfg.WriteCutsRead() {
		serverLogger.Warn("http_server.write_timeout is shorter than read_timeout: "+
			"a slow request body can leave no time to write the response",
			zap.Duration("write_timeout", httpServerCfg.WriteTimeout),
			zap.Duration("read_timeout", httpServerCfg.ReadTimeout))
	}

	wg := sync.WaitGroup{}

	wg.Go(
		func() {
			if err := svc.Serve(); err != nil && !errors.Is(err, nethttp.ErrServerClosed) {
				serverLogger.Fatal("unexpected error", zap.Error(err))
			}
		})

	// Revokes personal access tokens nobody has used for months; exits with the
	// server's context.
	wg.Go(
		func() {
			deps.RunIdleTokenSweeper(cmd.Context(), st, serverLogger)
		})

	<-cmd.Context().Done()

	// The signal has already cancelled cmd.Context(), so draining needs a context of its own.
	shutdownCtx, cancelShutdown := context.WithTimeout(context.WithoutCancel(cmd.Context()), shutdownTimeout)
	defer cancelShutdown()

	if shutdownErr := svc.Shutdown(shutdownCtx); shutdownErr != nil {
		serverLogger.Warn("graceful shutdown did not finish, closing remaining connections", zap.Error(shutdownErr))

		if closeErr := svc.Close(); closeErr != nil {
			serverLogger.Warn("close HTTP server", zap.Error(closeErr))
		}
	}

	wg.Wait()

	serverLogger.Info("shutdown service")

	return nil
}
