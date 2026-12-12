package http

import (
	"net/http"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/dbulashev/dasha/internal/httpx"
)

func TestObserveRequestLabels(t *testing.T) {
	t.Parallel()

	route := "/test/observe/{id}"
	cases := []struct {
		route, method, code string
	}{
		{route, http.MethodGet, "2xx"},
		{route, methodOther, "5xx"},
	}
	before := make([]float64, len(cases))

	for i, tc := range cases {
		before[i] = testutil.ToFloat64(httpRequests.WithLabelValues(tc.route, tc.method, tc.code))
	}

	observeRequest(httpx.Observation{Pattern: route, Method: http.MethodGet, Status: 204, Duration: time.Second})
	observeRequest(httpx.Observation{Pattern: route, Method: "BREW", Status: 501, Duration: time.Second})

	for i, tc := range cases {
		if got := testutil.ToFloat64(httpRequests.WithLabelValues(tc.route, tc.method, tc.code)) - before[i]; got != 1 {
			t.Errorf("%s %s %s: %v requests, want 1", tc.route, tc.method, tc.code, got)
		}
	}

	unmatchedBefore := testutil.ToFloat64(httpRequests.WithLabelValues(routeUnmatched, methodOther, "4xx"))
	observeRequest(httpx.Observation{Pattern: "", Method: "PROPFIND", Status: 404, Duration: 0})

	if got := testutil.ToFloat64(httpRequests.WithLabelValues(routeUnmatched, methodOther, "4xx")) - unmatchedBefore; got != 1 {
		t.Errorf("unmatched: %v requests, want 1", got)
	}
}
