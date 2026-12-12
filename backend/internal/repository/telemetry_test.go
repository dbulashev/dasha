package repository

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	clientmodel "github.com/prometheus/client_model/go"
	"go.uber.org/zap"

	"github.com/dbulashev/dasha/internal/config"
)

// unreachableDSN points at a closed port: connecting fails at once, and a pool
// built on it stays lazy.
const unreachableDSN = "postgres://dasha@127.0.0.1:1/postgres?sslmode=disable&connect_timeout=1"

func pgErr(code string) error {
	return fmt.Errorf("query | %w", &pgconn.PgError{Code: code}) //nolint:exhaustruct
}

func TestErrorKind(t *testing.T) {
	t.Parallel()

	_, connErr := pgconn.Connect(context.Background(), unreachableDSN)
	if connErr == nil {
		t.Fatal("connect to a closed port: no error")
	}

	canceled, cancel := context.WithCancel(context.Background())
	cancel()

	for _, tc := range []struct {
		err  error
		want string
	}{
		{fmt.Errorf("acquire | %w", ErrPoolBusy), kindPoolBusy},
		{fmt.Errorf("q | %w", context.Canceled), kindCanceled},
		{fmt.Errorf("q | %w", canceled.Err()), kindCanceled},
		{fmt.Errorf("pool | %w", connErr), kindConnect},
		{pgErr(cannotConnectNowCode), kindConnect},
		{pgErr(tooManyConnectionsCode), kindConnect},
		{pgErr(invalidPasswordCode), kindConnect},
		{pgErr(invalidAuthorizationSpecCode), kindConnect},
		{fmt.Errorf("q | %w", context.DeadlineExceeded), kindTimeout},
		{pgErr(queryCanceledCode), kindTimeout},
		{pgErr(lockNotAvailableCode), kindLockTimeout},
		{pgErr(insufficientPrivilegeCode), kindPermissionDenied},
		{pgErr(undefinedFunctionCode), kindMissingExtension},
		{pgErr(undefinedTableCode), kindMissingExtension},
		{pgErr(invalidSchemaNameCode), kindMissingExtension},
		{pgErr(objectNotInPrerequisiteStateCode), kindMissingExtension},
		{pgErr("23505"), kindOther},
		{pgx.ErrTxClosed, kindOther},
		{errors.New("boom"), kindOther},
	} {
		if got := ErrorKind(tc.err); got != tc.want {
			t.Errorf("ErrorKind(%v) = %q, want %q", tc.err, got, tc.want)
		}
	}
}

func TestPoolTracer(t *testing.T) {
	t.Parallel()

	errs := prometheus.NewCounterVec(prometheus.CounterOpts{Name: "errs"}, []string{"kind"}) //nolint:exhaustruct
	hist := prometheus.NewHistogram(prometheus.HistogramOpts{Name: "dur"})                   //nolint:exhaustruct
	tr := &PoolTracer{errors: errs, duration: hist}
	ctx := context.Background()

	tr.TraceQueryEnd(tr.TraceQueryStart(ctx, nil, pgx.TraceQueryStartData{}), nil, pgx.TraceQueryEndData{}) //nolint:exhaustruct
	tr.TraceQueryEnd(tr.TraceQueryStart(ctx, nil, pgx.TraceQueryStartData{}), nil,                          //nolint:exhaustruct
		pgx.TraceQueryEndData{Err: pgErr(insufficientPrivilegeCode)}) //nolint:exhaustruct
	// A batch that fails while being sent ends twice: in SendBatch and in Close.
	batchCtx := tr.TraceBatchStart(ctx, nil, pgx.TraceBatchStartData{}) //nolint:exhaustruct
	tr.TraceBatchEnd(batchCtx, nil, pgx.TraceBatchEndData{Err: context.DeadlineExceeded})
	tr.TraceBatchEnd(batchCtx, nil, pgx.TraceBatchEndData{Err: context.DeadlineExceeded})
	tr.TraceCopyFromEnd(tr.TraceCopyFromStart(ctx, nil, pgx.TraceCopyFromStartData{}), nil, //nolint:exhaustruct
		pgx.TraceCopyFromEndData{}) //nolint:exhaustruct
	tr.TraceConnectEnd(tr.TraceConnectStart(ctx, pgx.TraceConnectStartData{}), //nolint:exhaustruct
		pgx.TraceConnectEndData{Err: pgErr(tooManyConnectionsCode)}) //nolint:exhaustruct

	for kind, want := range map[string]float64{
		kindPermissionDenied: 1, kindTimeout: 1, kindConnect: 1,
	} {
		if got := testutil.ToFloat64(errs.WithLabelValues(kind)); got != want {
			t.Errorf("errors{kind=%q} = %v, want %v", kind, got, want)
		}
	}

	if n := testutil.CollectAndCount(errs); n != 3 {
		t.Errorf("error series: %d, want 3", n)
	}

	// Query, batch and copy are timed; a connect is not.
	if got := histCount(t, hist); got != 4 {
		t.Errorf("timed queries: %d, want 4", got)
	}
}

func TestErrorTracerUntimed(t *testing.T) {
	t.Parallel()

	errs := prometheus.NewCounterVec(prometheus.CounterOpts{Name: "errs"}, []string{"kind"}) //nolint:exhaustruct
	tr := NewErrorTracer(errs)
	ctx := context.Background()

	if got := tr.TraceQueryStart(ctx, nil, pgx.TraceQueryStartData{}); got != ctx { //nolint:exhaustruct
		t.Error("untimed tracer stored a start time")
	}

	tr.TraceQueryEnd(ctx, nil, pgx.TraceQueryEndData{Err: errors.New("boom")}) //nolint:exhaustruct

	if got := testutil.ToFloat64(errs.WithLabelValues(kindOther)); got != 1 {
		t.Errorf("errors{kind=other} = %v, want 1", got)
	}
}

func TestPoolCollector(t *testing.T) {
	t.Parallel()

	reg := prometheus.NewRegistry()
	c := registerPoolCollector(reg)

	if n, err := testutil.GatherAndCount(reg); err != nil || n != 0 {
		t.Fatalf("no PgxPool yet: %d series, err %v", n, err)
	}

	p := &PgxPool{pools: PgxPools{}, logger: zap.NewNop()} //nolint:exhaustruct
	c.add(p)

	for _, db := range []config.Database{"a", "b"} {
		pool, err := p.getPool(context.Background(), "c1", unreachableDSN)
		if err != nil {
			t.Fatal(err)
		}

		t.Cleanup(pool.Close)

		p.pools["c1"] = append(p.pools["c1"], pgxPoolItem{Database: db, pool: pool}) //nolint:exhaustruct
	}

	// Lets the cumulative counters move before the pools are retired.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	if _, err := p.pools["c1"][0].pool.Acquire(ctx); err == nil {
		t.Fatal("acquire from an unreachable pool: no error")
	}

	before := gather(t, reg)
	if before["dasha_cluster_pools"] != 2 || before["dasha_cluster_pool_max_connections"] != 2*defaultPoolMaxConns {
		t.Errorf("live pools: %v", before)
	}

	p.mu.Lock()
	for _, it := range p.pools["c1"] {
		p.retire(it.pool)
	}

	delete(p.pools, "c1")
	p.mu.Unlock()

	after := gather(t, reg)
	if after["dasha_cluster_pools"] != 0 || after["dasha_cluster_pool_max_connections"] != 0 {
		t.Errorf("after close: %v", after)
	}

	for _, name := range []string{
		"dasha_cluster_pool_empty_acquires_total",
		"dasha_cluster_pool_empty_acquire_wait_seconds_total",
	} {
		if after[name] < before[name] {
			t.Errorf("%s went back: %v → %v", name, before[name], after[name])
		}
	}
}

// gather sums every metric family of reg over its label values.
func gather(t *testing.T, reg *prometheus.Registry) map[string]float64 {
	t.Helper()

	mfs, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}

	out := make(map[string]float64, len(mfs))

	for _, mf := range mfs {
		for _, m := range mf.GetMetric() {
			out[mf.GetName()] += m.GetGauge().GetValue() + m.GetCounter().GetValue()
		}
	}

	return out
}

func histCount(t *testing.T, h prometheus.Histogram) uint64 {
	t.Helper()

	ch := make(chan prometheus.Metric, 1)
	h.Collect(ch)

	var m clientmodel.Metric
	if err := (<-ch).Write(&m); err != nil {
		t.Fatal(err)
	}

	return m.GetHistogram().GetSampleCount()
}
