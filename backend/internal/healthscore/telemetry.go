package healthscore

import (
	"sync"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/dbulashev/dasha/internal/telemetry"
)

//nolint:gochecknoglobals
var (
	fleetRuns = promauto.With(telemetry.Registry).NewCounterVec(prometheus.CounterOpts{ //nolint:exhaustruct
		Name: "dasha_fleet_runs_total",
		Help: "Fleet overview passes; incomplete ones left instances without a score within the budget.",
	}, []string{"result"})

	fleetLastDuration = promauto.With(telemetry.Registry).NewGauge(prometheus.GaugeOpts{ //nolint:exhaustruct
		Name: "dasha_fleet_last_run_duration_seconds",
		Help: "Duration of the last fleet overview pass.",
	})

	fleetLastTimestamp = promauto.With(telemetry.Registry).NewGauge(prometheus.GaugeOpts{ //nolint:exhaustruct
		Name: "dasha_fleet_last_run_timestamp_seconds",
		Help: "Unix time the last fleet overview pass ended.",
	})

	fleetLastInstances = promauto.With(telemetry.Registry).NewGaugeVec(prometheus.GaugeOpts{ //nolint:exhaustruct
		Name: "dasha_fleet_last_run_instances",
		Help: "Instances of the last fleet overview pass: total; planned with metrics and planned for SQL " +
			"without them, which add up to total; and left without a score within the budget.",
	}, []string{"state"})

	// fleetPublish keeps the gauges of one pass together: passes run concurrently.
	fleetPublish sync.Mutex
)

// recordFleetRun writes the outcome of a pass; the detailed breakdown stays in
// the "fleet health: done" log line.
func recordFleetRun(res FleetResult, plan fleetPlan) {
	result := "complete"
	if res.Incomplete {
		result = "incomplete"
	}

	withMetrics, sqlFallback := fleetSplit(plan)

	fleetRuns.WithLabelValues(result).Inc()

	fleetPublish.Lock()
	defer fleetPublish.Unlock()

	fleetLastDuration.Set(res.Duration.Seconds())
	fleetLastTimestamp.Set(float64(res.ComputedAt.Add(res.Duration).UnixNano()) / 1e9)

	fleetLastInstances.WithLabelValues("total").Set(float64(res.InstancesTotal))
	fleetLastInstances.WithLabelValues("metrics").Set(float64(withMetrics))
	fleetLastInstances.WithLabelValues("sql_fallback").Set(float64(sqlFallback))
	fleetLastInstances.WithLabelValues("uncomputed").Set(float64(res.Uncomputed))
}

// fleetSplit divides the pass into instances prefiltered by metrics and those
// that went without. A target whose prefilter request failed counts once: with
// the datasource unavailable prefilter has already moved it to sqlOnly, otherwise
// it sits in withMetrics.
func fleetSplit(plan fleetPlan) (withMetrics, sqlFallback int) {
	if plan.unavailable {
		return plan.withMetrics, len(plan.sqlOnly)
	}

	return plan.withMetrics - plan.failed, len(plan.sqlOnly) + plan.failed
}
