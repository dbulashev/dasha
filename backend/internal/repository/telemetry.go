package repository

import (
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/dbulashev/dasha/internal/config"
	"github.com/dbulashev/dasha/internal/telemetry"
)

const (
	kindConnect          = "connect"
	kindTimeout          = "timeout"
	kindLockTimeout      = "lock_timeout"
	kindCanceled         = "canceled"
	kindPermissionDenied = "permission_denied"
	kindMissingExtension = "missing_extension"
	kindPoolBusy         = "pool_busy"
	kindOther            = "other"
)

// SQLSTATEs of a server that turns the connection away: starting up or
// shutting down, out of slots, or rejecting the credentials.
const (
	cannotConnectNowCode         = "57P03"
	tooManyConnectionsCode       = "53300"
	invalidPasswordCode          = "28P01"
	invalidAuthorizationSpecCode = "28000"
)

//nolint:gochecknoglobals
var (
	clusterErrors = promauto.With(telemetry.Registry).NewCounterVec(prometheus.CounterOpts{ //nolint:exhaustruct
		Name: "dasha_cluster_errors_total",
		Help: "Failed queries and connections to the fleet's clusters, by error kind.",
	}, []string{"cluster", "kind"})

	clusterQueryDuration = promauto.With(telemetry.Registry).NewHistogram(prometheus.HistogramOpts{ //nolint:exhaustruct
		Name:    "dasha_cluster_query_duration_seconds",
		Help:    "Duration of queries to the fleet's clusters; a batch counts as one query.",
		Buckets: telemetry.SQLBuckets,
	})

	clusterPoolBusy = promauto.With(telemetry.Registry).NewCounter(prometheus.CounterOpts{ //nolint:exhaustruct
		Name: "dasha_cluster_pool_busy_total",
		Help: "Acquires that found every connection of a cluster pool taken until the deadline.",
	})

	clusterPools = registerPoolCollector(telemetry.Registry)
)

// ErrorKind reduces a query or connection error to a metric label. Neither the
// SQL nor the message reaches it.
//
// A cancelled request is "canceled" even when it was cut off while connecting:
// only a failed connection says the cluster is unreachable.
func ErrorKind(err error) string {
	switch {
	case errors.Is(err, ErrPoolBusy):
		return kindPoolBusy
	case errors.Is(err, context.Canceled):
		return kindCanceled
	}

	var connErr *pgconn.ConnectError
	if errors.As(err, &connErr) {
		return kindConnect
	}

	if IsTimeout(err) {
		return kindTimeout
	}

	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return kindOther
	}

	switch pgErr.Code {
	case cannotConnectNowCode, tooManyConnectionsCode, invalidPasswordCode, invalidAuthorizationSpecCode:
		return kindConnect
	case lockNotAvailableCode:
		return kindLockTimeout
	case insufficientPrivilegeCode:
		return kindPermissionDenied
	case undefinedFunctionCode, undefinedTableCode, invalidSchemaNameCode, objectNotInPrerequisiteStateCode:
		return kindMissingExtension
	default:
		return kindOther
	}
}

// PoolTracer is a pgx tracer that counts failed queries and connections by
// ErrorKind and, optionally, times queries. It never reads the SQL or its
// arguments.
type PoolTracer struct {
	errors   *prometheus.CounterVec // labelled by kind only
	duration prometheus.Observer    // nil: queries are not timed
}

// NewErrorTracer counts errors into errs, a vector labelled by kind only.
func NewErrorTracer(errs *prometheus.CounterVec) *PoolTracer {
	return &PoolTracer{errors: errs, duration: nil}
}

func newClusterTracer(cluster config.ClusterName) *PoolTracer {
	return &PoolTracer{
		errors:   clusterErrors.MustCurryWith(prometheus.Labels{"cluster": string(cluster)}),
		duration: clusterQueryDuration,
	}
}

type traceStartKey struct{}

func (t *PoolTracer) start(ctx context.Context) context.Context {
	if t.duration == nil {
		return ctx
	}

	return context.WithValue(ctx, traceStartKey{}, time.Now())
}

func (t *PoolTracer) end(ctx context.Context, err error) {
	if t.duration != nil {
		if start, ok := ctx.Value(traceStartKey{}).(time.Time); ok {
			t.duration.Observe(time.Since(start).Seconds())
		}
	}

	if err != nil {
		t.count(err)
	}
}

func (t *PoolTracer) count(err error) {
	t.errors.WithLabelValues(ErrorKind(err)).Inc()
}

func (t *PoolTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	return t.start(ctx)
}

func (t *PoolTracer) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	t.end(ctx, data.Err)
}

type batchEndKey struct{}

// TraceBatchStart marks the batch so that it is counted once: when the batch
// fails while being sent, pgx calls TraceBatchEnd from SendBatch and again from
// Close of its results.
func (t *PoolTracer) TraceBatchStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceBatchStartData) context.Context {
	return context.WithValue(t.start(ctx), batchEndKey{}, new(atomic.Bool))
}

func (t *PoolTracer) TraceBatchQuery(context.Context, *pgx.Conn, pgx.TraceBatchQueryData) {}

func (t *PoolTracer) TraceBatchEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceBatchEndData) {
	if ended, ok := ctx.Value(batchEndKey{}).(*atomic.Bool); ok && ended.Swap(true) {
		return
	}

	t.end(ctx, data.Err)
}

func (t *PoolTracer) TraceCopyFromStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceCopyFromStartData) context.Context {
	return t.start(ctx)
}

func (t *PoolTracer) TraceCopyFromEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceCopyFromEndData) {
	t.end(ctx, data.Err)
}

func (t *PoolTracer) TraceConnectStart(ctx context.Context, _ pgx.TraceConnectStartData) context.Context {
	return ctx
}

func (t *PoolTracer) TraceConnectEnd(_ context.Context, data pgx.TraceConnectEndData) {
	if data.Err != nil {
		t.count(data.Err)
	}
}

func countPoolBusy(pool *pgxpool.Pool) {
	clusterPoolBusy.Inc()

	if t, ok := pool.Config().ConnConfig.Tracer.(*PoolTracer); ok {
		t.count(ErrPoolBusy)
	}
}

// poolCounters are the cumulative pgxpool statistics. A closed pool's go to
// PgxPool.retired, so the process-wide sums never go back.
type poolCounters struct {
	emptyAcquires    int64
	emptyAcquireWait time.Duration
}

func (c *poolCounters) add(st *pgxpool.Stat) {
	c.emptyAcquires += st.EmptyAcquireCount()
	c.emptyAcquireWait += st.EmptyAcquireWaitTime()
}

type poolTotals struct {
	poolCounters

	pools, acquired, idle, constructing, maxConns int64
}

// retire keeps the counters of a pool about to be closed. Called under p.mu,
// in the same critical section that drops the pool from p.pools: a scrape in
// between would see the sums go back, which Prometheus takes for a reset.
func (p *PgxPool) retire(pool *pgxpool.Pool) {
	p.retired.add(pool.Stat())
}

func (p *PgxPool) addPoolStats(t *poolTotals) {
	p.mu.RLock()
	defer p.mu.RUnlock()

	t.emptyAcquires += p.retired.emptyAcquires
	t.emptyAcquireWait += p.retired.emptyAcquireWait

	for _, items := range p.pools {
		for _, it := range items {
			st := it.pool.Stat()

			t.pools++
			t.acquired += int64(st.AcquiredConns())
			t.idle += int64(st.IdleConns())
			t.constructing += int64(st.ConstructingConns())
			t.maxConns += int64(st.MaxConns())
			t.add(st)
		}
	}
}

// poolCollector sums the cluster pools of every PgxPool in the process. It
// reports nothing until a PgxPool is created, so binaries that only link the
// package do not expose empty pool metrics.
//
// The descriptors are fields, not package variables: the collector is
// registered during package initialization, and Describe, called through an
// interface, is invisible to Go's initialization order.
type poolCollector struct {
	mu    sync.Mutex
	repos []*PgxPool

	pools, conns, maxConns, emptyAcquires, emptyWait *prometheus.Desc
}

func registerPoolCollector(reg prometheus.Registerer) *poolCollector {
	c := &poolCollector{ //nolint:exhaustruct
		pools: prometheus.NewDesc("dasha_cluster_pools",
			"Connection pools to the fleet: one per host and database.", nil, nil),
		conns: prometheus.NewDesc("dasha_cluster_pool_connections",
			"Connections of all cluster pools by state.", []string{"state"}, nil),
		maxConns: prometheus.NewDesc("dasha_cluster_pool_max_connections",
			"Sum of MaxConns over the cluster pools.", nil, nil),
		emptyAcquires: prometheus.NewDesc("dasha_cluster_pool_empty_acquires_total",
			"Acquires from a cluster pool that had to wait for a connection, closed pools included.", nil, nil),
		emptyWait: prometheus.NewDesc("dasha_cluster_pool_empty_acquire_wait_seconds_total",
			"Time spent in those acquires, closed pools included.", nil, nil),
	}
	reg.MustRegister(c)

	return c
}

func (c *poolCollector) add(p *PgxPool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.repos = append(c.repos, p)
}

func (c *poolCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.pools
	ch <- c.conns
	ch <- c.maxConns
	ch <- c.emptyAcquires
	ch <- c.emptyWait
}

func (c *poolCollector) Collect(ch chan<- prometheus.Metric) {
	c.mu.Lock()
	repos := slices.Clone(c.repos)
	c.mu.Unlock()

	if len(repos) == 0 {
		return
	}

	var t poolTotals
	for _, p := range repos {
		p.addPoolStats(&t)
	}

	gauge := func(d *prometheus.Desc, v int64, labels ...string) {
		ch <- prometheus.MustNewConstMetric(d, prometheus.GaugeValue, float64(v), labels...)
	}

	gauge(c.pools, t.pools)
	gauge(c.conns, t.acquired, "acquired")
	gauge(c.conns, t.idle, "idle")
	gauge(c.conns, t.constructing, "constructing")
	gauge(c.maxConns, t.maxConns)

	ch <- prometheus.MustNewConstMetric(c.emptyAcquires, prometheus.CounterValue, float64(t.emptyAcquires))
	ch <- prometheus.MustNewConstMetric(c.emptyWait, prometheus.CounterValue, t.emptyAcquireWait.Seconds())
}
