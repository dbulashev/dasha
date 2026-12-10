package autosnapshot

import (
	"context"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/dbulashev/dasha/internal/telemetry"
)

const (
	snapshotActivity = "activity"
	snapshotIO       = "io"
	snapshotLocks    = "locks"
	snapshotHot      = "hot"

	partitionsSnapshots = "snapshots"
	partitionsIO        = "io"
	partitionsHot       = "hot"
)

// The unlabelled daemon metrics are registered by NewDaemon rather than on
// import: the API process links this package too, and a leader gauge of 0 there
// would read as a replica waiting for the lock.
//
//nolint:gochecknoglobals
var (
	leaderGauge = prometheus.NewGauge(prometheus.GaugeOpts{ //nolint:exhaustruct
		Name: "dasha_autosnapshot_leader",
		Help: "1 while this process runs the autosnapshot jobs, 0 while it waits for the leader lock.",
	})

	heartbeatTimestamp = prometheus.NewGauge(prometheus.GaugeOpts{ //nolint:exhaustruct
		Name: "dasha_autosnapshot_heartbeat_timestamp_seconds",
		Help: "Unix time of the last heartbeat written to storage.",
	})

	lastTickTimestamp = prometheus.NewGauge(prometheus.GaugeOpts{ //nolint:exhaustruct
		Name: "dasha_autosnapshot_last_tick_timestamp_seconds",
		Help: "Unix time the last daemon tick ended.",
	})

	tickDuration = prometheus.NewHistogram(prometheus.HistogramOpts{ //nolint:exhaustruct
		Name:    "dasha_autosnapshot_tick_duration_seconds",
		Help:    "Duration of one daemon tick: triggers, deferred, hot and I/O snapshots, retention.",
		Buckets: telemetry.TickBuckets,
	})

	tickErrors = prometheus.NewCounter(prometheus.CounterOpts{ //nolint:exhaustruct
		Name: "dasha_autosnapshot_tick_errors_total",
		Help: "Tick-level failures: reading the config, the cluster list, the cluster overrides, deferred snapshots or last capture times; a panic in a cluster sweep.",
	})

	registerDaemonMetrics = sync.OnceFunc(func() {
		telemetry.Registry.MustRegister(leaderGauge, heartbeatTimestamp, lastTickTimestamp, tickDuration, tickErrors)
	})

	triggersFired = promauto.With(telemetry.Registry).NewCounterVec(prometheus.CounterOpts{ //nolint:exhaustruct
		Name: "dasha_autosnapshot_triggers_total",
		Help: "Triggers that went on to take a pg_stat_statements snapshot.",
	}, []string{"cluster", "trigger"})

	snapshotsTaken = promauto.With(telemetry.Registry).NewCounterVec(prometheus.CounterOpts{ //nolint:exhaustruct
		Name: "dasha_autosnapshot_snapshots_total",
		Help: "Snapshots stored by kind.",
	}, []string{"kind"})

	snapshotErrors = promauto.With(telemetry.Registry).NewCounterVec(prometheus.CounterOpts{ //nolint:exhaustruct
		Name: "dasha_autosnapshot_snapshot_errors_total",
		Help: "Snapshots that failed to be taken or stored.",
	}, []string{"cluster", "kind"})

	partitionsDropped = promauto.With(telemetry.Registry).NewCounterVec(prometheus.CounterOpts{ //nolint:exhaustruct
		Name: "dasha_autosnapshot_retention_partitions_dropped_total",
		Help: "Day partitions dropped by retention.",
	}, []string{"kind"})
)

func setTimestamp(g prometheus.Gauge, t time.Time) {
	g.Set(float64(t.UnixNano()) / 1e9)
}

func observeTick(start time.Time) {
	end := time.Now()
	tickDuration.Observe(end.Sub(start).Seconds())
	setTimestamp(lastTickTimestamp, end)
}

// tickFailed skips failures caused by the shutdown of the process.
func tickFailed(ctx context.Context) {
	if ctx.Err() == nil {
		tickErrors.Inc()
	}
}

func triggerFired(cluster string, trigger TriggerType) {
	switch trigger {
	case TriggerActivitySpike, TriggerRoleChange, TriggerActivityDrop, TriggerDeferred:
		triggersFired.WithLabelValues(cluster, string(trigger)).Inc()
	default:
		triggersFired.WithLabelValues(cluster, "other").Inc()
	}
}

func snapshotStored(kind string) {
	snapshotsTaken.WithLabelValues(kind).Inc()
}

func snapshotFailed(cluster, kind string) {
	snapshotErrors.WithLabelValues(cluster, kind).Inc()
}

func partitionsRetired(kind string, n int) {
	if n > 0 {
		partitionsDropped.WithLabelValues(kind).Add(float64(n))
	}
}
