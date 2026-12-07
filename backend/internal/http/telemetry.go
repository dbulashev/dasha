package http

import (
	"net/http"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/dbulashev/dasha/internal/httpx"
	"github.com/dbulashev/dasha/internal/telemetry"
)

const (
	routeUnmatched = "unmatched"
	methodOther    = "other"
)

//nolint:gochecknoglobals
var (
	httpRequests = promauto.With(telemetry.Registry).NewCounterVec(prometheus.CounterOpts{ //nolint:exhaustruct
		Name: "dasha_http_requests_total",
		Help: "API requests by route template, method and status class.",
	}, []string{"route", "method", "code"})

	httpDuration = promauto.With(telemetry.Registry).NewHistogramVec(prometheus.HistogramOpts{ //nolint:exhaustruct
		Name:    "dasha_http_request_duration_seconds",
		Help:    "API request duration by route template and method.",
		Buckets: telemetry.HTTPBuckets,
	}, []string{"route", "method"})

	httpInFlight = promauto.With(telemetry.Registry).NewGauge(prometheus.GaugeOpts{ //nolint:exhaustruct
		Name: "dasha_http_requests_in_flight",
		Help: "API requests being served.",
	})

	knownMethods = map[string]struct{}{
		http.MethodGet: {}, http.MethodHead: {}, http.MethodPost: {}, http.MethodPut: {},
		http.MethodPatch: {}, http.MethodDelete: {}, http.MethodConnect: {},
		http.MethodOptions: {}, http.MethodTrace: {},
	}
)

func observeRequest(o httpx.Observation) {
	route := o.Pattern
	if route == "" {
		route = routeUnmatched
	}

	// The method of an unmatched request is whatever the client sent.
	method := o.Method
	if _, ok := knownMethods[method]; !ok {
		method = methodOther
	}

	httpRequests.WithLabelValues(route, method, telemetry.CodeClass(o.Status)).Inc()
	httpDuration.WithLabelValues(route, method).Observe(o.Duration.Seconds())
}

func countInFlight(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpInFlight.Inc()
		defer httpInFlight.Dec()

		next.ServeHTTP(w, r)
	})
}
