package telemetry

import (
	"context"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// Background jobs; the label set is closed, see JobOK and JobFailed. The label
// is "task": "job" belongs to the scrape target and would become exported_job.
const (
	JobPATSweeper            = "pat_sweeper"
	JobPIICatalog            = "pii_catalog"
	JobAutosnapshotRetention = "autosnapshot_retention"
	JobIORetention           = "io_retention"
	JobHotRetention          = "hot_retention"
	JobInsightsRetention     = "insights_retention"
)

//nolint:gochecknoglobals
var (
	jobLastSuccess = promauto.With(Registry).NewGaugeVec(prometheus.GaugeOpts{ //nolint:exhaustruct
		Name: "dasha_job_last_success_timestamp_seconds",
		Help: "Unix time the background job last finished without an error.",
	}, []string{"task"})

	jobErrors = promauto.With(Registry).NewCounterVec(prometheus.CounterOpts{ //nolint:exhaustruct
		Name: "dasha_job_errors_total",
		Help: "Runs of the background job that ended with an error.",
	}, []string{"task"})
)

// A run of a job cut short by the shutdown of the process says nothing about
// the job. Each helper takes the process context, not a per-run one with its
// own deadline, and records nothing once that context is done.

// JobOK records a run of job that finished without an error.
func JobOK(ctx context.Context, job string) {
	if ctx.Err() != nil {
		return
	}

	jobLastSuccess.WithLabelValues(job).Set(float64(time.Now().UnixNano()) / 1e9)
}

// JobFailed records a run of job that ended with an error.
func JobFailed(ctx context.Context, job string) {
	if ctx.Err() != nil {
		return
	}

	jobErrors.WithLabelValues(job).Inc()
}

// JobDone records a run of job by its error.
func JobDone(ctx context.Context, job string, err error) {
	if err != nil {
		JobFailed(ctx, job)

		return
	}

	JobOK(ctx, job)
}
