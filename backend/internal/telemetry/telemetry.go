// Package telemetry exposes Dasha's own metrics in the Prometheus format on a
// port of its own, apart from the API.
package telemetry

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.uber.org/zap"

	"github.com/dbulashev/dasha/internal/version"
)

// Registry holds every Dasha metric. Packages declare theirs with
// promauto.With(Registry) and write them even when the endpoint is off.
var Registry = prometheus.NewRegistry() //nolint:gochecknoglobals

type Mode string

const (
	ModeAPI          Mode = "api"
	ModeAutosnapshot Mode = "autosnapshot"
	ModeMCP          Mode = "mcp"
)

const (
	scrapeTimeout      = 5 * time.Second
	maxScrapesInFlight = 4
	readHeaderTimeout  = 5 * time.Second
	readTimeout        = 10 * time.Second
	writeTimeout       = 2 * scrapeTimeout
	idleTimeout        = time.Minute
)

// Serve registers the process, Go and build_info metrics, starts the server and
// returns its stop function. A bind error is returned at once.
func Serve(mode Mode, listen string, logger *zap.Logger) (stop func(context.Context) error, err error) {
	if err := registerProcess(Registry, mode); err != nil {
		return nil, err
	}

	return serve(Registry, listen, logger)
}

func registerProcess(reg prometheus.Registerer, mode Mode) error {
	buildInfo := prometheus.NewGauge(prometheus.GaugeOpts{ //nolint:exhaustruct
		Name: "dasha_build_info",
		Help: "Dasha build and process mode; always 1.",
		ConstLabels: prometheus.Labels{
			"version":    version.Resolved(),
			"build_date": version.ResolvedBuildDate(),
			"mode":       string(mode),
		},
	})
	buildInfo.Set(1)

	for _, c := range []prometheus.Collector{
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}), //nolint:exhaustruct
		buildInfo,
	} {
		if err := reg.Register(c); err != nil {
			return fmt.Errorf("register process metrics: %w", err)
		}
	}

	return nil
}

func serve(g prometheus.Gatherer, listen string, logger *zap.Logger) (func(context.Context) error, error) {
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		return nil, fmt.Errorf("listen on %s: %w", listen, err)
	}

	srv := &http.Server{ //nolint:exhaustruct
		Handler:           handler(g, logger),
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       readTimeout,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       idleTimeout,
		ErrorLog:          zap.NewStdLog(logger),
	}

	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("metrics endpoint stopped", zap.Error(err))
		}
	}()

	logger.Info("metrics endpoint listening", zap.String("addr", ln.Addr().String()))

	return srv.Shutdown, nil
}

// handler answers GET /metrics only, without the API's auth, rate limits and
// request log.
func handler(g prometheus.Gatherer, logger *zap.Logger) http.Handler {
	metrics := promhttp.HandlerFor(g, promhttp.HandlerOpts{ //nolint:exhaustruct
		ErrorLog:            zap.NewStdLog(logger),
		ErrorHandling:       promhttp.ContinueOnError,
		MaxRequestsInFlight: maxScrapesInFlight,
		Timeout:             scrapeTimeout,
	})

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/metrics" || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
			http.NotFound(w, r)

			return
		}

		metrics.ServeHTTP(w, r)
	})
}
