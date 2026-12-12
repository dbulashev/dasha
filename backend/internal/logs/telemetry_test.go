package logs

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/dbulashev/dasha/internal/logs/source"
)

func TestScanTelemetry(t *testing.T) {
	t.Parallel()

	canceled, cancel := context.WithCancel(context.Background())
	cancel()

	timedOut, stop := context.WithTimeout(context.Background(), 50*time.Millisecond)
	t.Cleanup(stop)

	for _, tc := range []struct {
		name   string
		p      *fakeProvider
		ctx    context.Context //nolint:containedctx
		result string
	}{
		{name: "tel-capped", p: &fakeProvider{records: records(10)}, ctx: context.Background(), result: "ok"},
		{name: "tel-error", p: &fakeProvider{err: errors.New("boom")}, ctx: context.Background(), result: "error"},
		{name: "tel-timeout", p: &fakeProvider{records: records(1), hang: true}, ctx: timedOut, result: "timeout"},
		{name: "tel-canceled", p: &fakeProvider{records: records(1), hang: true}, ctx: canceled, result: "canceled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			tc.p.fields = testFieldMap(t)
			svc := newScanService(t, tc.p)
			b := testBinding(tc.p)
			b.sourceName = tc.name

			results := []string{"ok", "error", "timeout", "canceled"}
			before := make(map[string]float64, len(results))

			for _, result := range results {
				before[result] = testutil.ToFloat64(logRequests.WithLabelValues(tc.name, result))
			}

			_, _ = svc.scan(tc.ctx, b, scanParams(),
				scanLimits{MaxRecords: 3, MaxBytes: 0},
				func(source.Record) bool { return true })

			for _, result := range results {
				want := 0.0
				if result == tc.result {
					want = 1
				}

				if got := testutil.ToFloat64(logRequests.WithLabelValues(tc.name, result)) - before[result]; got != want {
					t.Errorf("log_requests_total{result=%q} grew by %v, want %v", result, got, want)
				}
			}
		})
	}
}
