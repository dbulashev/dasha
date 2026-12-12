// Command dasha-mcp is a read-only MCP server over the Dasha REST API. It runs
// over stdio (for Claude Desktop / IDE) and exposes the fleet's PostgreSQL
// diagnostics as MCP tools, forwarding the configured token to Dasha as
// X-API-Key so its RBAC is preserved.
//
// Configure a Claude Desktop mcpServers entry, for example:
//
//	"dasha": {
//	  "command": "dasha-mcp",
//	  "args": ["--dasha-url", "http://localhost:8000"],
//	  "env": { "DASHA_MCP_TOKEN": "dasha_pat_…" }
//	}
package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/spf13/cobra"
	"go.uber.org/zap"

	"github.com/dbulashev/dasha/internal/mcpserver"
	"github.com/dbulashev/dasha/internal/telemetry"
	"github.com/dbulashev/dasha/internal/version"
)

// httpShutdownTimeout bounds the graceful drain of in-flight requests once
// SIGTERM/SIGINT arrives (Kubernetes sends SIGTERM on pod stop).
const httpShutdownTimeout = 10 * time.Second

const (
	metricsListenFlag    = "metrics-listen"
	defaultMetricsListen = ":9090"
)

// options carries the CLI flags; secrets stay in env (DASHA_MCP_TOKEN) so they
// never appear in process listings.
type options struct {
	dashaURL    string
	httpAddr    string
	timeout     time.Duration
	slowTimeout time.Duration
	lang        string
	maxResult   int

	metricsListen    string
	metricsListenSet bool
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	cobra.CheckErr(Execute(ctx))
}

// Execute builds and runs the root command (Cobra, matching the backend CLI).
func Execute(ctx context.Context) error {
	var opts options

	cmd := &cobra.Command{ //nolint:exhaustruct
		Use:   "dasha-mcp",
		Short: "Read-only MCP server over the Dasha REST API for AI assistants",
		Long: "dasha-mcp exposes Dasha's PostgreSQL fleet diagnostics as MCP tools, prompts and\n" +
			"knowledge-base resources. It runs over stdio (single identity from DASHA_MCP_TOKEN)\n" +
			"or HTTP/SSE (--http; per-user token passthrough).",
		SilenceUsage: true,
		// cobra.CheckErr in main is the single error printer; without this the
		// error would be printed twice (once by Execute, once by CheckErr).
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			opts.metricsListenSet = cmd.Flags().Changed(metricsListenFlag)

			return run(cmd.Context(), opts)
		},
	}

	f := cmd.Flags()
	f.StringVar(&opts.dashaURL, "dasha-url", "http://localhost:8000", "Dasha API base URL")
	f.StringVar(&opts.httpAddr, "http", "", "listen address for HTTP/SSE transport (e.g. :8765); empty = stdio")
	f.DurationVar(&opts.timeout, "timeout", 15*time.Second, "per-request timeout for Dasha API calls")
	f.DurationVar(&opts.slowTimeout, "slow-timeout", 90*time.Second,
		"timeout for reports Dasha builds on demand (index_advisor, describe_table bloat); keep it above the server's index_advisor.timeout")
	f.StringVar(&opts.lang, "lang", "", "knowledge-base language: en|ru (default: $DASHA_MCP_LANG or en)")
	f.IntVar(&opts.maxResult, "max-result-bytes", 0,
		"size budget of one tool result; keep it below the client's inline limit "+
			"(default: $DASHA_MCP_MAX_RESULT_BYTES or 65536)")
	f.StringVar(&opts.metricsListen, metricsListenFlag, "",
		"listen address for Prometheus /metrics; empty turns it off "+
			"(default: $DASHA_MCP_METRICS_LISTEN, else "+defaultMetricsListen+" with --http and off over stdio)")

	return cmd.ExecuteContext(ctx)
}

func run(ctx context.Context, opts options) error {
	// Logs go to stderr (zap's production default): stdout belongs to the MCP
	// stdio transport and must stay protocol-clean.
	logger := zap.Must(zap.NewProduction())
	defer func() { _ = logger.Sync() }()

	lang := opts.lang
	if lang == "" {
		lang = os.Getenv("DASHA_MCP_LANG")
	}

	if lang == "" {
		lang = "en"
	}

	if !slices.Contains(mcpserver.SupportedLangs(), lang) {
		return fmt.Errorf("unsupported lang %q (supported: %s)", lang, strings.Join(mcpserver.SupportedLangs(), ", "))
	}

	maxResult, err := resolveMaxResult(opts.maxResult)
	if err != nil {
		return err
	}

	metricsAddr := resolveMetricsListen(opts)
	if sharePort(opts.httpAddr, metricsAddr) {
		return fmt.Errorf("--http %s and the metrics endpoint %s use the same port; change --%s ($DASHA_MCP_METRICS_LISTEN) or set it empty to turn it off",
			opts.httpAddr, metricsAddr, metricsListenFlag)
	}

	client, err := mcpserver.NewDashaClient(mcpserver.Config{
		DashaURL:       opts.dashaURL,
		Token:          os.Getenv("DASHA_MCP_TOKEN"),
		Timeout:        opts.timeout,
		SlowTimeout:    opts.slowTimeout,
		MaxResultBytes: maxResult,
		Logger:         logger,
	})
	if err != nil {
		return fmt.Errorf("build Dasha client: %w", err)
	}

	if metricsAddr != "" {
		stop, err := telemetry.Serve(telemetry.ModeMCP, metricsAddr, logger)
		if err != nil {
			return fmt.Errorf("metrics endpoint: %w; change --%s ($DASHA_MCP_METRICS_LISTEN) or set it empty to turn it off",
				err, metricsListenFlag)
		}

		defer func() {
			ctx, cancel := context.WithTimeout(context.Background(), httpShutdownTimeout)
			defer cancel()

			if err := stop(ctx); err != nil {
				logger.Warn("stop metrics endpoint", zap.Error(err))
			}
		}()
	}

	if opts.httpAddr != "" {
		// HTTP/SSE: each request carries its own token (passthrough). A request
		// without an auth header falls back to DASHA_MCP_TOKEN when set; warn so
		// the shared-identity exposure is not a surprise.
		if os.Getenv("DASHA_MCP_TOKEN") != "" {
			logger.Warn("DASHA_MCP_TOKEN is set in HTTP mode: requests without an Authorization or X-API-Key header will use this shared identity; unset it to require per-user credentials")
		}

		return serveHTTP(ctx, opts.httpAddr, client, lang, logger)
	}

	// stdio: single identity from DASHA_MCP_TOKEN.
	logger.Info("stdio transport", zap.String("dasha", opts.dashaURL), zap.String("version", serverVersion()))

	server := mcpserver.NewMCPServer(client, serverVersion(), lang)
	// A cancelled context (SIGINT/SIGTERM) is a clean shutdown: the SDK's Run
	// returns ctx.Err() then, mirroring how the HTTP path treats ErrServerClosed.
	if err := server.Run(ctx, &mcp.StdioTransport{}); err != nil && !errors.Is(err, context.Canceled) {
		return fmt.Errorf("stdio transport: %w", err)
	}

	return nil
}

func resolveMaxResult(flag int) (int, error) {
	if flag != 0 {
		if flag < 0 {
			return 0, fmt.Errorf("--max-result-bytes must be positive, got %d", flag)
		}

		return flag, nil
	}

	env := os.Getenv("DASHA_MCP_MAX_RESULT_BYTES")
	if env == "" {
		return 0, nil
	}

	n, err := strconv.Atoi(env)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("DASHA_MCP_MAX_RESULT_BYTES must be a positive integer, got %q", env)
	}

	return n, nil
}

// resolveMetricsListen: an explicit flag, even empty, wins over the env. Over
// stdio the endpoint is off unless asked for: the client may start several
// copies on the user's machine, and the second would fail on a taken port.
func resolveMetricsListen(opts options) string {
	if opts.metricsListenSet {
		return opts.metricsListen
	}

	if env, ok := os.LookupEnv("DASHA_MCP_METRICS_LISTEN"); ok {
		return env
	}

	if opts.httpAddr != "" {
		return defaultMetricsListen
	}

	return ""
}

// sharePort reports whether two listen addresses would collide on bind. A
// malformed address is left for the bind to report.
func sharePort(a, b string) bool {
	hostA, portA, errA := net.SplitHostPort(a)
	hostB, portB, errB := net.SplitHostPort(b)

	if errA != nil || errB != nil || portA != portB || portA == "0" {
		return false
	}

	wildcard := func(h string) bool { return h == "" || h == "0.0.0.0" || h == "::" }

	return hostA == hostB || wildcard(hostA) || wildcard(hostB)
}

// serveHTTP runs the streamable-HTTP transport until the context is cancelled,
// then drains in-flight requests before exiting.
func serveHTTP(ctx context.Context, addr string, client *mcpserver.DashaClient, lang string, logger *zap.Logger) error {
	srv := &http.Server{ //nolint:exhaustruct
		Addr:              addr,
		Handler:           mcpserver.HTTPHandler(client, serverVersion(), lang),
		ReadHeaderTimeout: 10 * time.Second,
	}

	logger.Info("HTTP transport listening", zap.String("addr", addr), zap.String("version", serverVersion()))

	errCh := make(chan error, 1)

	go func() { errCh <- srv.ListenAndServe() }()

	select {
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("HTTP transport: %w", err)
		}
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), httpShutdownTimeout)
		defer cancel()

		if err := srv.Shutdown(shutdownCtx); err != nil {
			logger.Warn("shutdown incomplete", zap.Error(err))
		}

		logger.Info("stopped")
	}

	return nil
}

// serverVersion resolves the advertised MCP server version: an explicit
// DASHA_MCP_VERSION override, else the release build number stamped via ldflags
// (same internal/version scheme as the backend), else "dev".
func serverVersion() string {
	if v := os.Getenv("DASHA_MCP_VERSION"); v != "" {
		return v
	}

	return version.Resolved()
}
