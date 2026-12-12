package logs

import (
	"context"
	"errors"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/dbulashev/dasha/internal/telemetry"
)

//nolint:gochecknoglobals
var (
	logRequests = promauto.With(telemetry.Registry).NewCounterVec(prometheus.CounterOpts{ //nolint:exhaustruct
		Name: "dasha_log_requests_total",
		Help: "Reads from the log sources by outcome; a read a limit ended early counts as ok.",
	}, []string{"source", "result"})

	logDuration = promauto.With(telemetry.Registry).NewHistogramVec(prometheus.HistogramOpts{ //nolint:exhaustruct
		Name:    "dasha_log_request_duration_seconds",
		Help:    "Duration of reads from the log sources.",
		Buckets: telemetry.UpstreamBuckets,
	}, []string{"source"})
)

// recordLogRead takes err after classify, which has already told a timeout
// from a cancel by the context.
func recordLogRead(sourceName string, start time.Time, err error) {
	logDuration.WithLabelValues(sourceName).Observe(time.Since(start).Seconds())
	logRequests.WithLabelValues(sourceName, logResult(err)).Inc()
}

func logResult(err error) string {
	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, ErrTimeout):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	default:
		return "error"
	}
}
