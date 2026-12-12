package metrics

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	clientmodel "github.com/prometheus/client_model/go"
)

func TestVMStatus(t *testing.T) {
	t.Parallel()

	slow := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		time.Sleep(200 * time.Millisecond)
	}))
	defer slow.Close()

	_, clientTimeout := NewVMClient(DatasourceConfig{URL: slow.URL, Timeout: 10 * time.Millisecond}, nil).
		QueryInstant(context.Background(), "up", time.Time{})
	if clientTimeout == nil {
		t.Fatal("query past the client timeout: no error")
	}

	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"ok", nil, "2xx"},
		{"400", &StatusError{Code: http.StatusBadRequest}, "4xx"},
		{"429", fmt.Errorf("wrapped: %w", &StatusError{Code: http.StatusTooManyRequests}), "429"},
		{"503", &StatusError{Code: http.StatusServiceUnavailable}, "503"},
		{"500", &StatusError{Code: http.StatusInternalServerError}, "5xx"},
		{"204", &StatusError{Code: http.StatusNoContent}, "2xx"},
		{"302", &StatusError{Code: http.StatusFound}, "error"},
		{"canceled", fmt.Errorf("metrics: request failed: %w", context.Canceled), "canceled"},
		{"deadline", fmt.Errorf("metrics: request failed: %w", context.DeadlineExceeded), "timeout"},
		{"client timeout", clientTimeout, "timeout"},
		{"decode", errors.New("metrics: decode response: unexpected EOF"), "error"},
	} {
		if got := vmStatus(tc.err); got != tc.want {
			t.Errorf("%s: vmStatus = %q, want %q", tc.name, got, tc.want)
		}
	}
}

type stubClient struct{ err error }

func (c stubClient) QueryInstant(context.Context, string, time.Time) ([]Sample, error) {
	return nil, c.err
}

func (c stubClient) QueryRange(context.Context, string, Range) ([]Series, error) {
	return nil, c.err
}

func TestInstrumentedClient(t *testing.T) {
	t.Parallel()

	const ds = "test-instrumented"

	// The series belong to this test; -count=N must start each run from zero.
	vmRequests.DeletePartialMatch(prometheus.Labels{"datasource": ds})
	vmDuration.DeletePartialMatch(prometheus.Labels{"datasource": ds})

	ok := newInstrumentedClient(stubClient{}, ds)
	bad := newInstrumentedClient(stubClient{err: &StatusError{Code: http.StatusBadGateway}}, ds)

	_, _ = ok.QueryInstant(context.Background(), "up", time.Time{})
	_, _ = ok.QueryInstant(context.Background(), "up", time.Time{})
	_, _ = bad.QueryInstant(context.Background(), "up", time.Time{})
	_, _ = ok.QueryRange(context.Background(), "up", Range{})

	for _, tc := range []struct {
		kind, status string
		want         float64
	}{
		{kindInstant, "2xx", 2},
		{kindInstant, "5xx", 1},
		{kindRange, "2xx", 1},
		{kindRange, "5xx", 0},
	} {
		if got := testutil.ToFloat64(vmRequests.WithLabelValues(ds, tc.kind, tc.status)); got != tc.want {
			t.Errorf("requests_total{kind=%q,status=%q} = %v, want %v", tc.kind, tc.status, got, tc.want)
		}
	}

	for kind, want := range map[string]uint64{kindInstant: 3, kindRange: 1} {
		h, ok := vmDuration.WithLabelValues(ds, kind).(prometheus.Histogram)
		if !ok {
			t.Fatalf("duration{kind=%q}: not a histogram", kind)
		}

		if got := histogramCount(t, h); got != want {
			t.Errorf("duration{kind=%q} count = %d, want %d", kind, got, want)
		}
	}
}

func histogramCount(t *testing.T, h prometheus.Histogram) uint64 {
	t.Helper()

	ch := make(chan prometheus.Metric, 1)
	h.Collect(ch)

	var m clientmodel.Metric
	if err := (<-ch).Write(&m); err != nil {
		t.Fatal(err)
	}

	return m.GetHistogram().GetSampleCount()
}

func TestBatcher_RejectionsCounted(t *testing.T) {
	t.Parallel()

	const ds = "test-rejected"

	vmRejected.DeleteLabelValues(ds)

	client := &exprClient{
		value: valueByPrefix,
		fail: func(q string) error {
			if strings.Contains(q, "m3_") {
				return &StatusError{Code: http.StatusUnprocessableEntity, Body: "bad"}
			}

			return nil
		},
	}
	b := newBatcher(client, 1<<16, 1)
	b.instrument(ds)

	b.instant(context.Background(), sizedItems(8, 50), time.Now())

	// 8 items split to 4, the failing 4 to 2, the failing 2 to 1; one item alone is not split.
	if got := testutil.ToFloat64(vmRejected.WithLabelValues(ds)); got != 3 {
		t.Errorf("rejected_total = %v, want 3", got)
	}
}

func TestBatcher_TransientFailureNotCountedAsRejection(t *testing.T) {
	t.Parallel()

	const ds = "test-transient"

	client := &exprClient{
		value: valueByPrefix,
		fail:  func(string) error { return &StatusError{Code: http.StatusServiceUnavailable} },
	}
	b := newBatcher(client, 1<<16, 1)
	b.instrument(ds)

	b.instant(context.Background(), sizedItems(8, 50), time.Now())

	if got := testutil.ToFloat64(vmRejected.WithLabelValues(ds)); got != 0 {
		t.Errorf("rejected_total = %v, want 0", got)
	}
}

func TestBatcherCollector(t *testing.T) {
	t.Parallel()

	reg := prometheus.NewRegistry()
	c := registerBatcherCollector(reg)

	b := newBatcher(stubClient{}, 1024, 4)
	b.sem <- struct{}{}
	c.set("main", b)

	want := `
# HELP dasha_vm_in_flight Batched requests to the datasource holding a max_concurrency slot now; Health Score history queries bypass the limit and are not counted.
# TYPE dasha_vm_in_flight gauge
dasha_vm_in_flight{datasource="main"} 1
# HELP dasha_vm_max_concurrency The datasource's max_concurrency: the limit on requests running at once.
# TYPE dasha_vm_max_concurrency gauge
dasha_vm_max_concurrency{datasource="main"} 4
`
	if err := testutil.GatherAndCompare(reg, strings.NewReader(want)); err != nil {
		t.Error(err)
	}
}
