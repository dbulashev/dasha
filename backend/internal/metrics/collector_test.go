package metrics

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

// sigUncatalogued has no catalog template under any provider.
const sigUncatalogued SignalKind = "test_uncatalogued"

type valueClient struct{ v float64 }

func (c valueClient) QueryInstant(_ context.Context, expr string, _ time.Time) ([]Sample, error) {
	var out []Sample

	for _, t := range splitGlued(expr) {
		out = append(out, Sample{Value: c.v, Labels: t.labels()})
	}

	return out, nil
}

func (c valueClient) QueryRange(_ context.Context, expr string, _ Range) ([]Series, error) {
	var out []Series

	for _, t := range splitGlued(expr) {
		out = append(out, Series{Labels: t.labels(), Points: []SeriesPoint{{Time: time.Unix(100, 0), Value: c.v}}})
	}

	return out, nil
}

func newTestCollector(t *testing.T, v float64) *Collector {
	t.Helper()

	m, err := NewMatcher(testConfig(), nil)
	if err != nil {
		t.Fatalf("NewMatcher: %v", err)
	}

	return NewCollector(m, NewQueryCatalog(), valueClient{v: v}, "5m", "", BatchLimits{}, nil)
}

func TestCollector_InstantCollectsCataloguedSignals(t *testing.T) {
	co := newTestCollector(t, 42)

	sig, err := co.Instant(context.Background(), "prod-mdb", "rc1a-abc.mdb.yandexcloud.net", time.Now(),
		SigXactsLeftWrap, sigUncatalogued)
	if err != nil {
		t.Fatalf("Instant: %v", err)
	}

	// xacts_left is catalogued for pgscv (core) -> present.
	if v, ok := sig.Get(SigXactsLeftWrap); !ok || v != 42 {
		t.Errorf("SigXactsLeftWrap: want present/42, got v=%v ok=%v", v, ok)
	}

	if _, ok := sig.Get(sigUncatalogued); ok {
		t.Errorf("uncatalogued signal should be absent, got present")
	}
}

func TestCollector_RangeAlignsByTimestamp(t *testing.T) {
	co := newTestCollector(t, 7)

	out, err := co.Range(context.Background(), "prod-mdb", "rc1a-abc.mdb.yandexcloud.net", Range{
		Start: time.Unix(100, 0), End: time.Unix(100, 0), Step: time.Minute,
	}, SigXactsLeftWrap)
	if err != nil {
		t.Fatalf("Range: %v", err)
	}

	if len(out) != 1 {
		t.Fatalf("expected 1 aligned point, got %d", len(out))
	}

	if v, ok := out[0].Get(SigXactsLeftWrap); !ok || v != 7 {
		t.Errorf("aligned signal: want 7, got v=%v ok=%v", v, ok)
	}
}

func TestCollector_UnmappedTarget(t *testing.T) {
	co := newTestCollector(t, 1)

	if _, err := co.Instant(context.Background(), "nope", "nope", time.Now()); err == nil {
		t.Fatal("expected error for unmapped target")
	}
}

type concurrencyClient struct {
	valueClient

	mu        sync.Mutex
	inFlight  int
	maxFlight int
	calls     int
	failOn    int // 1-based call number that fails; 0: none
}

func (c *concurrencyClient) QueryRange(ctx context.Context, expr string, r Range) ([]Series, error) {
	c.mu.Lock()
	c.calls++
	call := c.calls
	c.inFlight++
	c.maxFlight = max(c.maxFlight, c.inFlight)
	c.mu.Unlock()

	defer func() {
		c.mu.Lock()
		c.inFlight--
		c.mu.Unlock()
	}()

	select {
	case <-time.After(20 * time.Millisecond):
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	if call == c.failOn {
		return nil, errors.New("vm down")
	}

	return c.valueClient.QueryRange(ctx, expr, r)
}

func newConcurrencyCollector(t *testing.T, client *concurrencyClient, limit int) *Collector {
	t.Helper()

	m, err := NewMatcher(testConfig(), nil)
	if err != nil {
		t.Fatalf("NewMatcher: %v", err)
	}

	return NewCollector(m, NewQueryCatalog(), client, "5m", "", BatchLimits{MaxConcurrency: limit}, nil)
}

var rangeTestSignals = []SignalKind{SigXactsLeftWrap, SigTotalConns, SigMaxConns, SigIdleInTx, SigCacheHitRatio}

func TestCollector_RangeQueriesSignalsInParallelWithinLimit(t *testing.T) {
	client := &concurrencyClient{valueClient: valueClient{v: 3}}
	co := newConcurrencyCollector(t, client, 2)

	out, err := co.Range(context.Background(), "prod-mdb", "rc1a-abc.mdb.yandexcloud.net", Range{
		Start: time.Unix(100, 0), End: time.Unix(100, 0), Step: time.Minute,
	}, rangeTestSignals...)
	if err != nil {
		t.Fatalf("Range: %v", err)
	}

	if client.calls < 3 {
		t.Fatalf("want at least 3 catalogued signals to exercise the limit, got %d", client.calls)
	}

	if client.maxFlight != 2 {
		t.Errorf("max concurrent queries: want 2, got %d", client.maxFlight)
	}

	if len(out) != 1 {
		t.Fatalf("expected 1 aligned point, got %d", len(out))
	}

	if v, ok := out[0].Get(SigXactsLeftWrap); !ok || v != 3 {
		t.Errorf("aligned signal: want 3, got v=%v ok=%v", v, ok)
	}
}

func TestCollector_RangeFailsOnAnySignalError(t *testing.T) {
	client := &concurrencyClient{valueClient: valueClient{v: 3}, failOn: 2}
	co := newConcurrencyCollector(t, client, 2)

	_, err := co.Range(context.Background(), "prod-mdb", "rc1a-abc.mdb.yandexcloud.net", Range{
		Start: time.Unix(100, 0), End: time.Unix(100, 0), Step: time.Minute,
	}, rangeTestSignals...)
	if err == nil || err.Error() != "vm down" {
		t.Fatalf("want the signal error, got %v", err)
	}
}
