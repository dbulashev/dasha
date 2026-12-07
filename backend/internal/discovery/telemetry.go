package discovery

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/dbulashev/dasha/internal/config"
	"github.com/dbulashev/dasha/internal/telemetry"
)

//nolint:gochecknoglobals
var (
	discoveryRuns = promauto.With(telemetry.Registry).NewCounterVec(prometheus.CounterOpts{ //nolint:exhaustruct
		Name: "dasha_discovery_runs_total",
		Help: "Discovery passes by entry and outcome; a failed pass keeps what the entry published before.",
	}, []string{"entry", "result"})

	discoveryLastDuration = promauto.With(telemetry.Registry).NewGaugeVec(prometheus.GaugeOpts{ //nolint:exhaustruct
		Name: "dasha_discovery_last_run_duration_seconds",
		Help: "Duration of the entry's last discovery pass, failed or not.",
	}, []string{"entry"})

	discoveryLastSuccess = promauto.With(telemetry.Registry).NewGaugeVec(prometheus.GaugeOpts{ //nolint:exhaustruct
		Name: "dasha_discovery_last_success_timestamp_seconds",
		Help: "Unix time the entry's last successful discovery pass ended.",
	}, []string{"entry"})

	discoveryClusters = promauto.With(telemetry.Registry).NewGaugeVec(prometheus.GaugeOpts{ //nolint:exhaustruct
		Name: "dasha_discovery_clusters",
		Help: "Clusters the entry found on its last successful pass.",
	}, []string{"entry"})

	discoveryInstances = promauto.With(telemetry.Registry).NewGaugeVec(prometheus.GaugeOpts{ //nolint:exhaustruct
		Name: "dasha_discovery_instances",
		Help: "Hosts of the clusters the entry found on its last successful pass.",
	}, []string{"entry"})
)

func recordDiscovery(entry string, start time.Time, discovered []config.Cluster, err error) {
	end := time.Now()
	discoveryLastDuration.WithLabelValues(entry).Set(end.Sub(start).Seconds())

	if err != nil {
		discoveryRuns.WithLabelValues(entry, "error").Inc()

		return
	}

	instances := 0
	for _, c := range discovered {
		instances += len(c.Hosts)
	}

	discoveryRuns.WithLabelValues(entry, "ok").Inc()
	discoveryLastSuccess.WithLabelValues(entry).Set(float64(end.UnixNano()) / 1e9)
	discoveryClusters.WithLabelValues(entry).Set(float64(len(discovered)))
	discoveryInstances.WithLabelValues(entry).Set(float64(instances))
}
