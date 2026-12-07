package telemetry

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// Background jobs; the label set is closed, see JobOK and JobFailed.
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
	}, []string{"job"})

	jobErrors = promauto.With(Registry).NewCounterVec(prometheus.CounterOpts{ //nolint:exhaustruct
		Name: "dasha_job_errors_total",
		Help: "Runs of the background job that ended with an error.",
	}, []string{"job"})
)

// JobOK records a run of job that finished without an error.
func JobOK(job string) {
	jobLastSuccess.WithLabelValues(job).Set(float64(time.Now().UnixNano()) / 1e9)
}

// JobFailed records a run of job that ended with an error.
func JobFailed(job string) {
	jobErrors.WithLabelValues(job).Inc()
}

// JobDone records a run of job by its error.
func JobDone(job string, err error) {
	if err != nil {
		JobFailed(job)

		return
	}

	JobOK(job)
}
