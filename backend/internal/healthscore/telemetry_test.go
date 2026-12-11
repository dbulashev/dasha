package healthscore

import (
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/dbulashev/dasha/internal/metrics"
)

func lastInstances(t *testing.T) map[string]float64 {
	t.Helper()

	run := fleetLast.snapshot()
	if !run.set {
		t.Fatal("no fleet pass recorded")
	}

	return map[string]float64{
		"total":        float64(run.total),
		"metrics":      float64(run.withMetrics),
		"sql_fallback": float64(run.sqlFallback),
		"uncomputed":   float64(run.uncomputed),
	}
}

func checkInstances(t *testing.T, want map[string]float64) {
	t.Helper()

	got := lastInstances(t)
	for state, w := range want {
		if got[state] != w {
			t.Errorf("last_run_instances{state=%q} = %v, want %v", state, got[state], w)
		}
	}
}

// The fleet metrics are process-wide, so these tests do not run in parallel.

func TestFleetTelemetry_DatasourceUnavailable(t *testing.T) {
	ms := &fakeFleetMetrics{errFor: func(metrics.TargetRef) error { return errors.New("connection refused") }}
	f := newFleet(fleetCfg(0), nil, &fakeFleetScorer{}, ms, fleetOf(6, 2), nil)

	before := testutil.ToFloat64(fleetRuns.WithLabelValues("complete"))

	res, err := f.Worst(t.Context(), FleetRequest{})
	if err != nil {
		t.Fatal(err)
	}

	if got := testutil.ToFloat64(fleetRuns.WithLabelValues("complete")) - before; got != 1 {
		t.Errorf("runs_total{result=complete} grew by %v, want 1", got)
	}

	checkInstances(t, map[string]float64{"total": 12, "metrics": 0, "sql_fallback": 12, "uncomputed": 0})

	if got := fleetLast.snapshot().duration; got != res.Duration.Seconds() {
		t.Errorf("last_run_duration_seconds = %v, want %v", got, res.Duration.Seconds())
	}

	end := res.ComputedAt.Add(res.Duration)
	if got := fleetLast.snapshot().timestamp; got < float64(end.Unix()) || got > float64(end.Unix()+1) {
		t.Errorf("last_run_timestamp_seconds = %v, want %v", got, end.Unix())
	}
}

func TestFleetTelemetry_UnmappedTarget(t *testing.T) {
	unmapped := metrics.TargetRef{Cluster: "c000", Instance: "h0"}
	ms := &fakeFleetMetrics{errFor: func(t metrics.TargetRef) error {
		if t == unmapped {
			return metrics.ErrTargetNotMapped
		}

		return nil
	}}
	f := newFleet(fleetCfg(0), nil, &fakeFleetScorer{}, ms, fleetOf(3, 1), nil)

	if _, err := f.Worst(t.Context(), FleetRequest{}); err != nil {
		t.Fatal(err)
	}

	checkInstances(t, map[string]float64{"total": 3, "metrics": 2, "sql_fallback": 1, "uncomputed": 0})
}

func TestFleetTelemetry_BudgetExceeded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := fleetCfg(0)
		cfg.SnapshotConcurrency = 1
		cfg.Budget = 10 * time.Second
		cfg.InstanceTimeout = 5 * time.Second

		f := newFleet(cfg, nil, &fakeFleetScorer{delay: 3 * time.Second}, nil, fleetOf(10, 1), nil)

		before := testutil.ToFloat64(fleetRuns.WithLabelValues("incomplete"))

		if _, err := f.Worst(t.Context(), FleetRequest{}); err != nil {
			t.Fatal(err)
		}

		if got := testutil.ToFloat64(fleetRuns.WithLabelValues("incomplete")) - before; got != 1 {
			t.Errorf("runs_total{result=incomplete} grew by %v, want 1", got)
		}

		checkInstances(t, map[string]float64{"total": 10, "metrics": 0, "sql_fallback": 10, "uncomputed": 7})
	})
}

func TestFleetSplit(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name                     string
		plan                     fleetPlan
		wantMetrics, wantSQLOnly int
	}{
		{"healthy", fleetPlan{withMetrics: 10}, 10, 0},
		{"unmapped", fleetPlan{withMetrics: 9, sqlOnly: make([]metrics.TargetRef, 1)}, 9, 1},
		{"partial failure", fleetPlan{withMetrics: 9, sqlOnly: make([]metrics.TargetRef, 1), failed: 2}, 7, 3},
		{"unavailable", fleetPlan{sqlOnly: make([]metrics.TargetRef, 10), failed: 10, unavailable: true}, 0, 10},
	} {
		gotMetrics, gotSQLOnly := fleetSplit(tc.plan)
		if gotMetrics != tc.wantMetrics || gotSQLOnly != tc.wantSQLOnly {
			t.Errorf("%s: fleetSplit = %d, %d; want %d, %d", tc.name, gotMetrics, gotSQLOnly, tc.wantMetrics, tc.wantSQLOnly)
		}
	}
}
