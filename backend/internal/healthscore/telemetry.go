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

	fleetLast = registerFleetLastCollector(telemetry.Registry)
)

// fleetLastRun is what the last pass published.
type fleetLastRun struct {
	set                                         bool
	duration, timestamp                         float64
	total, withMetrics, sqlFallback, uncomputed int
}

// fleetLastCollector serves the last pass as one snapshot: passes run
// concurrently, and separate gauges could reach a scrape half-updated, breaking
// metrics + sql_fallback = total.
type fleetLastCollector struct {
	mu   sync.Mutex
	last fleetLastRun

	duration, timestamp, instances *prometheus.Desc
}

func registerFleetLastCollector(reg prometheus.Registerer) *fleetLastCollector {
	c := &fleetLastCollector{ //nolint:exhaustruct
		duration: prometheus.NewDesc("dasha_fleet_last_run_duration_seconds",
			"Duration of the last fleet overview pass.", nil, nil),
		timestamp: prometheus.NewDesc("dasha_fleet_last_run_timestamp_seconds",
			"Unix time the last fleet overview pass ended.", nil, nil),
		instances: prometheus.NewDesc("dasha_fleet_last_run_instances",
			"Instances of the last fleet overview pass: total; planned with metrics and planned for SQL "+
				"without them, which add up to total; and left without a score within the budget.",
			[]string{"state"}, nil),
	}
	reg.MustRegister(c)

	return c
}

func (c *fleetLastCollector) set(run fleetLastRun) {
	run.set = true

	c.mu.Lock()
	defer c.mu.Unlock()

	c.last = run
}

func (c *fleetLastCollector) snapshot() fleetLastRun {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.last
}

func (c *fleetLastCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.duration
	ch <- c.timestamp
	ch <- c.instances
}

func (c *fleetLastCollector) Collect(ch chan<- prometheus.Metric) {
	run := c.snapshot()

	ch <- prometheus.MustNewConstMetric(c.duration, prometheus.GaugeValue, run.duration)
	ch <- prometheus.MustNewConstMetric(c.timestamp, prometheus.GaugeValue, run.timestamp)

	if !run.set {
		return
	}

	for state, v := range map[string]int{
		"total":        run.total,
		"metrics":      run.withMetrics,
		"sql_fallback": run.sqlFallback,
		"uncomputed":   run.uncomputed,
	} {
		ch <- prometheus.MustNewConstMetric(c.instances, prometheus.GaugeValue, float64(v), state)
	}
}

// recordFleetRun writes the outcome of a pass; the detailed breakdown stays in
// the "fleet health: done" log line.
func recordFleetRun(res FleetResult, plan fleetPlan) {
	result := "complete"
	if res.Incomplete {
		result = "incomplete"
	}

	withMetrics, sqlFallback := fleetSplit(plan)

	fleetRuns.WithLabelValues(result).Inc()

	fleetLast.set(fleetLastRun{ //nolint:exhaustruct
		duration:    res.Duration.Seconds(),
		timestamp:   float64(res.ComputedAt.Add(res.Duration).UnixNano()) / 1e9,
		total:       res.InstancesTotal,
		withMetrics: withMetrics,
		sqlFallback: sqlFallback,
		uncomputed:  res.Uncomputed,
	})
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
