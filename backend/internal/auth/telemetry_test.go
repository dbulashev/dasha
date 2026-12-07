package auth

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"go.uber.org/zap"

	"github.com/dbulashev/dasha/internal/config"
	"github.com/dbulashev/dasha/internal/httpx"
)

// Not parallel: the counters are global and other tests reject requests too.
// Parallel tests start only after the sequential ones are done.
func TestRejectionsAreCounted(t *testing.T) {
	enforcer, err := NewCasbinEnforcer()
	if err != nil {
		t.Fatal(err)
	}

	limit := &config.RateLimitConfig{RequestsPerSecond: 0.001, Burst: 1}

	apiRL := NewRateLimiter(config.AuthConfig{Mode: config.AuthModeNone, RateLimit: limit}, zap.NewNop())
	defer apiRL.Stop()

	compareRL := NewPathRateLimiter(LimiterLogsCompare, []string{"/api/logs/plans/compare"},
		RateLimitGroup{User: limit, Admin: limit}, nil, nil, zap.NewNop())
	defer compareRL.Stop()

	casbinMW := NewCasbinMiddleware(config.AuthConfig{Mode: config.AuthModeToken}, enforcer, zap.NewNop())
	gate := NewPIICatalogGate(config.PIICatalogConfig{Enabled: false}, zap.NewNop()) //nolint:exhaustruct

	compareMux := http.NewServeMux()
	compareMux.Handle("GET /api/logs/plans/compare", httpx.Route(pass))
	compare := httpx.NewHandler(compareMux, httpx.WriteError, nil, compareRL.Middleware)

	for _, tc := range []struct {
		name    string
		counter func() float64
		reject  func()
	}{
		{
			name:    "api limiter",
			counter: func() float64 { return testutil.ToFloat64(rateLimited.WithLabelValues(LimiterAPI)) },
			reject: func() {
				_ = runMW(apiRL.Middleware, requestFrom("10.9.9.1:1"), pass)
				_ = runMW(apiRL.Middleware, requestFrom("10.9.9.1:1"), pass)
			},
		},
		{
			name:    "path limiter",
			counter: func() float64 { return testutil.ToFloat64(rateLimited.WithLabelValues(LimiterLogsCompare)) },
			reject: func() {
				for range 2 {
					compare.ServeHTTP(httptest.NewRecorder(),
						httptest.NewRequest(http.MethodGet, "/api/logs/plans/compare", nil))
				}
			},
		},
		{
			name:    "no API key",
			counter: rejections(reasonUnauthenticated),
			reject: func() {
				_ = runMW(tokenMiddleware(testTokenCfg.Tokens, nil, zap.NewNop()), requestFrom("10.9.9.2:1"), pass)
			},
		},
		{
			name:    "casbin without user",
			counter: rejections(reasonUnauthenticated),
			reject:  func() { _ = runMW(casbinMW, asUser(http.MethodGet, "/api/clusters", ""), pass) },
		},
		{
			name:    "casbin deny",
			counter: rejections(reasonCasbin),
			reject:  func() { _ = runMW(casbinMW, asUser(http.MethodPost, "/api/clusters", "viewer"), pass) },
		},
		{
			name:    "pii gate",
			counter: rejections(reasonPIIGate),
			reject: func() {
				_ = runMW(gate.Middleware, asUser(http.MethodGet, PIICatalogPathPrefix+"status", "admin"), pass)
			},
		},
		{
			name:    "plain HTTP",
			counter: rejections(reasonHTTPSRequired),
			reject:  func() { _ = runMW(requireHTTPSMiddleware(true), requestFrom("10.9.9.3:1"), pass) },
		},
	} {
		before := tc.counter()
		tc.reject()

		if got := tc.counter() - before; got != 1 {
			t.Errorf("%s: counter grew by %v, want 1", tc.name, got)
		}
	}
}

func rejections(reason string) func() float64 {
	return func() float64 { return testutil.ToFloat64(authRejections.WithLabelValues(reason)) }
}
