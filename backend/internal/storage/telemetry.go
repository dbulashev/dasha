package storage

import (
	"context"
	"fmt"
	"sync/atomic"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/dbulashev/dasha/internal/repository"
	"github.com/dbulashev/dasha/internal/telemetry"
)

//nolint:gochecknoglobals
var (
	storageErrors = promauto.With(telemetry.Registry).NewCounterVec(prometheus.CounterOpts{ //nolint:exhaustruct
		Name: "dasha_storage_errors_total",
		Help: "Failed queries and connections to snapshot storage, by error kind.",
	}, []string{"kind"})

	storagePool = registerPoolCollector(telemetry.Registry)
)

// connect opens a pool whose failed queries are counted in dasha_storage_errors_total.
func connect(ctx context.Context, dsn string) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("parse dsn: %w", err)
	}

	cfg.ConnConfig.Tracer = repository.NewErrorTracer(storageErrors)
	repository.AvoidClusterAppName(cfg.ConnConfig.RuntimeParams)

	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("new pool: %w", err)
	}

	return pool, nil
}

// poolCollector reports the service pool of the open Storage, nothing before
// New. The DDL pool is left out: it only creates partitions and migrates.
//
// The descriptors are fields for the reason given on repository's collector:
// package variables would still be nil when it is registered.
type poolCollector struct {
	pool atomic.Pointer[pgxpool.Pool]

	conns, maxConns, emptyWait *prometheus.Desc
}

func registerPoolCollector(reg prometheus.Registerer) *poolCollector {
	c := &poolCollector{ //nolint:exhaustruct
		conns: prometheus.NewDesc("dasha_storage_pool_connections",
			"Connections of the snapshot storage pool by state.", []string{"state"}, nil),
		maxConns: prometheus.NewDesc("dasha_storage_pool_max_connections",
			"MaxConns of the snapshot storage pool.", nil, nil),
		emptyWait: prometheus.NewDesc("dasha_storage_pool_empty_acquire_wait_seconds_total",
			"Time spent waiting for a free connection of the snapshot storage pool.", nil, nil),
	}
	reg.MustRegister(c)

	return c
}

func (c *poolCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.conns
	ch <- c.maxConns
	ch <- c.emptyWait
}

func (c *poolCollector) Collect(ch chan<- prometheus.Metric) {
	pool := c.pool.Load()
	if pool == nil {
		return
	}

	st := pool.Stat()

	for state, v := range map[string]int32{
		"acquired":     st.AcquiredConns(),
		"idle":         st.IdleConns(),
		"constructing": st.ConstructingConns(),
	} {
		ch <- prometheus.MustNewConstMetric(c.conns, prometheus.GaugeValue, float64(v), state)
	}

	ch <- prometheus.MustNewConstMetric(c.maxConns, prometheus.GaugeValue, float64(st.MaxConns()))
	ch <- prometheus.MustNewConstMetric(c.emptyWait, prometheus.CounterValue,
		st.EmptyAcquireWaitTime().Seconds())
}
