package metrics

import (
	"context"
	"errors"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/dbulashev/dasha/internal/telemetry"
)

const (
	kindInstant = "instant"
	kindRange   = "range"

	statusOK       = "2xx"
	statusThrottle = "429"
	statusBusy     = "503"
	statusTimeout  = "timeout"
	statusCanceled = "canceled"
	statusError    = "error"
)

//nolint:gochecknoglobals
var (
	vmRequests = promauto.With(telemetry.Registry).NewCounterVec(prometheus.CounterOpts{ //nolint:exhaustruct
		Name: "dasha_vm_requests_total",
		Help: "Requests to the VictoriaMetrics datasources by query kind and outcome.",
	}, []string{"datasource", "kind", "status"})

	vmDuration = promauto.With(telemetry.Registry).NewHistogramVec(prometheus.HistogramOpts{ //nolint:exhaustruct
		Name:    "dasha_vm_request_duration_seconds",
		Help:    "Duration of requests to the VictoriaMetrics datasources.",
		Buckets: telemetry.UpstreamBuckets,
	}, []string{"datasource", "kind"})

	vmRejected = promauto.With(telemetry.Registry).NewCounterVec(prometheus.CounterOpts{ //nolint:exhaustruct
		Name: "dasha_vm_rejected_total",
		Help: "Glued requests the datasource rejected with 400 or 422 and Dasha split in two, usually over max_query_bytes.",
	}, []string{"datasource"})

	vmBatchers = registerBatcherCollector(telemetry.Registry)
)

// vmStatus reduces a datasource request outcome to a label. A non-200 answer
// keeps its class, except 429 and 503: the datasource pushing back on load.
// 1xx and 3xx never reach here, http.Client follows redirects.
func vmStatus(err error) string {
	if err == nil {
		return statusOK
	}

	if se, ok := errors.AsType[*StatusError](err); ok {
		switch se.Code {
		case http.StatusTooManyRequests:
			return statusThrottle
		case http.StatusServiceUnavailable:
			return statusBusy
		}

		switch class := telemetry.CodeClass(se.Code); class {
		case "2xx", "4xx", "5xx":
			return class
		default:
			return statusError
		}
	}

	if errors.Is(err, context.Canceled) {
		return statusCanceled
	}

	if errors.Is(err, context.DeadlineExceeded) {
		return statusTimeout
	}

	if ne, ok := errors.AsType[net.Error](err); ok && ne.Timeout() {
		return statusTimeout
	}

	return statusError
}

// instrumentedClient times every datasource request and counts its outcome.
type instrumentedClient struct {
	inner                  DatasourceClient
	instant, rng           prometheus.Observer
	instantReqs, rangeReqs *prometheus.CounterVec // labelled by status only
}

func newInstrumentedClient(inner DatasourceClient, datasource string) instrumentedClient {
	return instrumentedClient{
		inner:       inner,
		instant:     vmDuration.WithLabelValues(datasource, kindInstant),
		rng:         vmDuration.WithLabelValues(datasource, kindRange),
		instantReqs: vmRequests.MustCurryWith(prometheus.Labels{"datasource": datasource, "kind": kindInstant}),
		rangeReqs:   vmRequests.MustCurryWith(prometheus.Labels{"datasource": datasource, "kind": kindRange}),
	}
}

func (c instrumentedClient) QueryInstant(ctx context.Context, expr string, at time.Time) ([]Sample, error) {
	start := time.Now()
	out, err := c.inner.QueryInstant(ctx, expr, at)
	c.instant.Observe(time.Since(start).Seconds())
	c.instantReqs.WithLabelValues(vmStatus(err)).Inc()

	return out, err
}

func (c instrumentedClient) QueryRange(ctx context.Context, expr string, r Range) ([]Series, error) {
	start := time.Now()
	out, err := c.inner.QueryRange(ctx, expr, r)
	c.rng.Observe(time.Since(start).Seconds())
	c.rangeReqs.WithLabelValues(vmStatus(err)).Inc()

	return out, err
}

// instrument counts b's splits and exposes its semaphore under datasource.
func (b *batcher) instrument(datasource string) {
	b.rejects = vmRejected.WithLabelValues(datasource)
	vmBatchers.set(datasource, b)
}

// batcherCollector reports the occupancy of each datasource's semaphore. A
// newer Service replaces the batchers of the same datasource names.
//
// The descriptors are fields: see poolCollector in internal/repository.
type batcherCollector struct {
	mu       sync.Mutex
	batchers map[string]*batcher

	inFlight, maxConc *prometheus.Desc
}

func registerBatcherCollector(reg prometheus.Registerer) *batcherCollector {
	c := &batcherCollector{ //nolint:exhaustruct
		batchers: make(map[string]*batcher),
		inFlight: prometheus.NewDesc("dasha_vm_in_flight",
			"Batched requests to the datasource holding a max_concurrency slot now; Health Score history queries bypass the limit and are not counted.", []string{"datasource"}, nil),
		maxConc: prometheus.NewDesc("dasha_vm_max_concurrency",
			"The datasource's max_concurrency: the limit on requests running at once.", []string{"datasource"}, nil),
	}
	reg.MustRegister(c)

	return c
}

func (c *batcherCollector) set(datasource string, b *batcher) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.batchers[datasource] = b
}

func (c *batcherCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.inFlight
	ch <- c.maxConc
}

func (c *batcherCollector) Collect(ch chan<- prometheus.Metric) {
	c.mu.Lock()
	defer c.mu.Unlock()

	for name, b := range c.batchers {
		ch <- prometheus.MustNewConstMetric(c.inFlight, prometheus.GaugeValue, float64(len(b.sem)), name)
		ch <- prometheus.MustNewConstMetric(c.maxConc, prometheus.GaugeValue, float64(cap(b.sem)), name)
	}
}
