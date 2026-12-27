package http

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/prometheus/client_golang/prometheus"
	clientmodel "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/dbulashev/dasha/gen/serverhttp"
	"github.com/dbulashev/dasha/internal/auth"
	"github.com/dbulashev/dasha/internal/config"
	"github.com/dbulashev/dasha/internal/httpx"
)

const (
	viewerKey     = "viewer-secret"
	adminKey      = "admin-secret"
	classifierKey = "classifier-secret"
)

// The PII catalog goes to the real handlers.
type routerStub struct {
	*Handlers
	clustersErr error
}

func (s routerStub) GetClusters(
	context.Context, serverhttp.GetClustersRequestObject,
) (serverhttp.GetClustersResponseObject, error) {
	if s.clustersErr != nil {
		return nil, s.clustersErr
	}

	return serverhttp.GetClusters200JSONResponse{}, nil
}

func (routerStub) GetAuthInfo(
	context.Context, serverhttp.GetAuthInfoRequestObject,
) (serverhttp.GetAuthInfoResponseObject, error) {
	return serverhttp.GetAuthInfo200JSONResponse{}, nil //nolint:exhaustruct
}

type routerOpts struct {
	mode                               config.AuthMode
	basePath                           string
	rateLimit, logsLimit, compareLimit *config.RateLimitConfig
	clustersErr                        error
	pii                                *fakePIIStore
	requireHTTPS                       bool
	readiness                          Readiness
}

type router struct {
	h     http.Handler
	audit *observer.ObservedLogs
}

// Wires New the way cmd/main.go does.
func newRouter(t *testing.T, o routerOpts) router {
	t.Helper()

	if o.mode == "" {
		o.mode = config.AuthModeToken
	}

	if o.pii == nil {
		o.pii = &fakePIIStore{} //nolint:exhaustruct
	}

	cfg := config.AuthConfig{ //nolint:exhaustruct
		Mode: o.mode,
		Tokens: []config.AuthToken{
			{Name: "viewer", Token: viewerKey, Role: config.RoleViewer},
			{Name: "admin", Token: adminKey, Role: config.RoleAdmin},
			{Name: "classifier", Token: classifierKey, Role: config.RoleViewer},
		},
		RateLimit:    o.rateLimit,
		RequireHTTPS: o.requireHTTPS,
	}

	mws, err := auth.NewMiddlewares(t.Context(), cfg, o.basePath, nil, zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(mws.Stop)

	logsRL := auth.NewPathRateLimiter(auth.LimiterLogs,
		[]string{
			"/api/logs", "/api/logs/check", "/api/logs/insights", "/api/logs/background",
			"/api/logs/plans", "/api/logs/plans/compare",
		},
		auth.RateLimitGroup{User: o.logsLimit, Admin: nil}, nil, nil, zap.NewNop())
	t.Cleanup(logsRL.Stop)

	compareRL := auth.NewPathRateLimiter(auth.LimiterLogsCompare, []string{"/api/logs/plans/compare"},
		auth.RateLimitGroup{User: o.compareLimit, Admin: nil}, nil, nil, zap.NewNop())
	t.Cleanup(compareRL.Stop)

	core, logs := observer.New(zap.InfoLevel)
	logger := zap.New(core)

	gate := auth.NewPIICatalogGate(config.PIICatalogConfig{ //nolint:exhaustruct
		Enabled: true, AllowedTokens: []string{"classifier"},
	}, logger)

	stub := routerStub{Handlers: newPIIHandlers(o.pii), clustersErr: o.clustersErr}
	api := New(stub, mws.RequireHTTPS, mws.RateLimit,
		func(next httpx.HandlerFunc) httpx.HandlerFunc { return logsRL.Middleware(compareRL.Middleware(next)) },
		mws.Auth, mws.Casbin, gate, logger, WithReadiness(o.readiness))
	api.WithBasePath(o.basePath)

	return router{h: api, audit: logs}
}

func (rt router) do(method, path, key string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	if key != "" {
		req.Header.Set("X-API-Key", key)
	}

	rec := httptest.NewRecorder()
	rt.h.ServeHTTP(rec, req)

	return rec
}

func (rt router) auditOps() []string {
	var ops []string

	for _, e := range rt.audit.FilterMessage("pii_catalog access").All() {
		ops = append(ops, fmt.Sprintf("%s %s", e.ContextMap()["decision"], e.ContextMap()["operation"]))
	}

	return ops
}

func assertMessage(t *testing.T, rec *httptest.ResponseRecorder, code int) {
	t.Helper()

	require.Equal(t, code, rec.Code, rec.Body.String())
	assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))

	var body map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body), rec.Body.String())
	assert.NotEmpty(t, body["message"], rec.Body.String())
	assert.NotContains(t, body, "code", "the generic body is {message} only")
}

func TestRouter_RoutesRegister(t *testing.T) {
	t.Parallel()

	pass := func(next httpx.HandlerFunc) httpx.HandlerFunc { return next }

	require.NotPanics(t, func() {
		api := New(routerStub{}, pass, pass, pass, pass, pass, //nolint:exhaustruct
			auth.NewPIICatalogGate(config.PIICatalogConfig{}, zap.NewNop()), zap.NewNop()) //nolint:exhaustruct
		auth.RegisterBFFRoutes(api.Mux, nil, nil, nil, zap.NewNop())
	})
}

func TestRouter_PublicPathsSkipAuth(t *testing.T) {
	t.Parallel()

	rt := newRouter(t, routerOpts{}) //nolint:exhaustruct

	assert.Equal(t, http.StatusOK, rt.do(http.MethodGet, "/api/auth/info", "").Code)
	// No BFF routes in token mode: a 404, not the 401 of auth or casbin.
	assertMessage(t, rt.do(http.MethodGet, "/auth/login", ""), http.StatusNotFound)
	assertMessage(t, rt.do(http.MethodGet, "/api/clusters", ""), http.StatusUnauthorized)
	assert.Equal(t, http.StatusOK, rt.do(http.MethodGet, "/api/clusters", viewerKey).Code)
}

func TestRouter_ErrorBodies(t *testing.T) {
	t.Parallel()

	rt := newRouter(t, routerOpts{ //nolint:exhaustruct
		rateLimit: &config.RateLimitConfig{RequestsPerSecond: 1000, Burst: 1000},
	})

	assertMessage(t, rt.do(http.MethodGet, "/api/clusters", "wrong"), http.StatusUnauthorized)
	assertMessage(t, rt.do(http.MethodPost, "/api/clusters", viewerKey), http.StatusForbidden)
	assertMessage(t, rt.do(http.MethodGet, "/api/nowhere", viewerKey), http.StatusNotFound)

	rec := rt.do(http.MethodDelete, "/api/clusters", adminKey)
	assertMessage(t, rec, http.StatusMethodNotAllowed)
	assert.Contains(t, rec.Header().Get("Allow"), http.MethodGet)

	rec = rt.do(http.MethodGet, "/api/autosnapshot/trigger-events?limit=abc", viewerKey)
	assertMessage(t, rec, http.StatusBadRequest)
	assert.Contains(t, rec.Body.String(), "limit")

	limited := newRouter(t, routerOpts{ //nolint:exhaustruct
		rateLimit: &config.RateLimitConfig{RequestsPerSecond: 0.001, Burst: 1},
	})
	assert.Equal(t, http.StatusOK, limited.do(http.MethodGet, "/api/clusters", viewerKey).Code)
	assertMessage(t, limited.do(http.MethodGet, "/api/clusters", viewerKey), http.StatusTooManyRequests)
}

func TestRouter_DatabaseErrors(t *testing.T) {
	t.Parallel()

	lock := &pgconn.PgError{Code: "55P03", Message: "canceled on lock timeout", Where: "SELECT secret_column"} //nolint:exhaustruct
	timeout := &pgconn.PgError{Code: "57014", Message: "canceling statement due to statement timeout"}         //nolint:exhaustruct

	for _, tc := range []struct {
		err  error
		code int
	}{
		{fmt.Errorf("GetClusters | %w", lock), http.StatusLocked},
		{fmt.Errorf("GetClusters | %w", timeout), http.StatusGatewayTimeout},
	} {
		rt := newRouter(t, routerOpts{mode: config.AuthModeNone, clustersErr: tc.err}) //nolint:exhaustruct

		rec := rt.do(http.MethodGet, "/api/clusters", "")
		assertMessage(t, rec, tc.code)
		assert.NotContains(t, rec.Body.String(), "secret_column")
		assert.NotContains(t, rec.Body.String(), "canceling statement")

		rec = rt.do(http.MethodHead, "/api/clusters", "")
		assert.Equal(t, tc.code, rec.Code)
		assert.Empty(t, rec.Body.String(), "HEAD has no body")
	}
}

func TestRouter_LogsRateLimit(t *testing.T) {
	t.Parallel()

	tight := &config.RateLimitConfig{RequestsPerSecond: 0.001, Burst: 1}

	// The compare route takes required parameters: the first call is a 400,
	// still counted by the limiters in front of the handler.
	t.Run("source limit", func(t *testing.T) {
		t.Parallel()

		rt := newRouter(t, routerOpts{logsLimit: tight}) //nolint:exhaustruct

		assert.NotEqual(t, http.StatusTooManyRequests, rt.do(http.MethodGet, "/api/logs/plans/compare", viewerKey).Code)
		assertMessage(t, rt.do(http.MethodGet, "/api/logs/plans/compare", viewerKey), http.StatusTooManyRequests)
		assertMessage(t, rt.do(http.MethodGet, "/api/logs", viewerKey), http.StatusTooManyRequests)
		assertMessage(t, rt.do(http.MethodGet, "/api/logs/background", viewerKey), http.StatusTooManyRequests)
	})

	t.Run("compare limit", func(t *testing.T) {
		t.Parallel()

		rt := newRouter(t, routerOpts{compareLimit: tight}) //nolint:exhaustruct

		assert.NotEqual(t, http.StatusTooManyRequests, rt.do(http.MethodGet, "/api/logs/plans/compare", viewerKey).Code)
		assertMessage(t, rt.do(http.MethodGet, "/api/logs/plans/compare", viewerKey), http.StatusTooManyRequests)
		assert.NotEqual(t, http.StatusTooManyRequests, rt.do(http.MethodGet, "/api/logs", viewerKey).Code)
	})
}

func TestRouter_PIICatalog(t *testing.T) {
	t.Parallel()

	t.Run("unauthenticated is audited", func(t *testing.T) {
		t.Parallel()

		rt := newRouter(t, routerOpts{}) //nolint:exhaustruct
		rec := rt.do(http.MethodGet, "/api/pii-catalog/status", "")

		assertMessage(t, rec, http.StatusUnauthorized)
		assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
		assert.Equal(t, []string{"denied getPiiCatalogStatus"}, rt.auditOps())
	})

	t.Run("allowed", func(t *testing.T) {
		t.Parallel()

		rt := newRouter(t, routerOpts{}) //nolint:exhaustruct
		rec := rt.do(http.MethodGet, "/api/pii-catalog/status", classifierKey)

		assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
		assert.Equal(t, []string{"allowed getPiiCatalogStatus"}, rt.auditOps())
	})

	t.Run("casbin refusal is audited", func(t *testing.T) {
		t.Parallel()

		rt := newRouter(t, routerOpts{}) //nolint:exhaustruct
		rec := rt.do(http.MethodPost, "/api/pii-catalog/status", classifierKey)

		assertMessage(t, rec, http.StatusForbidden)
		assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
		assert.Len(t, rt.auditOps(), 1)
	})

	t.Run("rate limit is audited", func(t *testing.T) {
		t.Parallel()

		rt := newRouter(t, routerOpts{ //nolint:exhaustruct
			rateLimit: &config.RateLimitConfig{RequestsPerSecond: 0.001, Burst: 1},
		})
		assert.Equal(t, http.StatusOK, rt.do(http.MethodGet, "/api/pii-catalog/status", classifierKey).Code)

		rec := rt.do(http.MethodGet, "/api/pii-catalog/status", classifierKey)
		assertMessage(t, rec, http.StatusTooManyRequests)
		assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
		assert.Len(t, rt.auditOps(), 2)
	})

	timeout := fmt.Errorf("ListPIIStatus | %w",
		&pgconn.PgError{Code: "57014", Message: "canceling statement due to statement timeout"}) //nolint:exhaustruct
	broken := fmt.Errorf("ListPIIStatus | %w",
		&pgconn.PgError{Code: "42P01", Message: `relation "pii_catalog_column" does not exist`}) //nolint:exhaustruct

	for _, tc := range []struct {
		name, path string
		storeErr   error
		status     int
		code       string
	}{
		{"missing parameter", "/api/pii-catalog/columns", nil, http.StatusBadRequest, "bad_request"},
		{"storage timeout", "/api/pii-catalog/status", timeout, http.StatusGatewayTimeout, "timeout"},
		{"storage failure", "/api/pii-catalog/status", broken, http.StatusInternalServerError, "internal"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			rt := newRouter(t, routerOpts{pii: &fakePIIStore{err: tc.storeErr}}) //nolint:exhaustruct
			rec := rt.do(http.MethodGet, tc.path, classifierKey)

			require.Equal(t, tc.status, rec.Code, rec.Body.String())

			var body serverhttp.PiiCatalogError
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
			assert.Equal(t, tc.code, string(body.Code))
			assert.NotContains(t, rec.Body.String(), "pii_catalog_column")
		})
	}
}

func TestRouter_BasePath(t *testing.T) {
	t.Parallel()

	rt := newRouter(t, routerOpts{basePath: "/tools/dasha"}) //nolint:exhaustruct

	assert.Equal(t, http.StatusOK, rt.do(http.MethodGet, "/tools/dasha/api/clusters", viewerKey).Code)
	assert.Equal(t, http.StatusOK, rt.do(http.MethodGet, "/tools/dasha/api/auth/info", "").Code)
	assertMessage(t, rt.do(http.MethodGet, "/tools/dasha/api/clusters", ""), http.StatusUnauthorized)
	assertMessage(t, rt.do(http.MethodPost, "/tools/dasha/api/clusters", viewerKey), http.StatusForbidden)

	assert.Equal(t, http.StatusOK, rt.do(http.MethodGet, "/tools/dasha/api/pii-catalog/status", classifierKey).Code)
	assert.Equal(t, []string{"allowed getPiiCatalogStatus"}, rt.auditOps(), "the pattern is found without the prefix")
}

// Not parallel: the other tests here move dasha_http_requests_total too.
func TestRouter_ProbesBypassMiddleware(t *testing.T) { //nolint:paralleltest
	ready := &fakeReadiness{done: make(chan struct{}), pending: []string{"yc-prod"}}
	rt := newRouter(t, routerOpts{ //nolint:exhaustruct
		basePath:     "/dasha",
		requireHTTPS: true,
		rateLimit:    &config.RateLimitConfig{RequestsPerSecond: 0.001, Burst: 1},
		readiness:    ready,
	})

	before := httpRequestsTotal(t)

	for range 3 {
		for _, path := range []string{"/readyz", "/dasha/readyz"} {
			rec := rt.do(http.MethodGet, path, "")
			require.Equal(t, http.StatusServiceUnavailable, rec.Code, path)
			assert.JSONEq(t, `{"status":"starting","pending":["yc-prod"]}`, rec.Body.String(), path)
		}

		for _, path := range []string{"/livez", "/dasha/livez"} {
			rec := rt.do(http.MethodGet, path, "")
			require.Equal(t, http.StatusOK, rec.Code, path)
			assert.JSONEq(t, `{"status":"ok"}`, rec.Body.String(), path)
		}
	}

	close(ready.done)
	assert.Equal(t, http.StatusOK, rt.do(http.MethodGet, "/dasha/readyz", "").Code)
	assert.Equal(t, http.StatusOK, rt.do(http.MethodHead, "/readyz", "").Code)
	assert.InDelta(t, 0, httpRequestsTotal(t)-before, 0, "probes stay out of dasha_http_requests_total")

	// The chain is in place: an API call over plain HTTP is refused and counted.
	assertMessage(t, rt.do(http.MethodGet, "/dasha/api/clusters", viewerKey), http.StatusForbidden)
	assert.InDelta(t, 1, httpRequestsTotal(t)-before, 0)
}

func httpRequestsTotal(t *testing.T) float64 {
	t.Helper()

	ch := make(chan prometheus.Metric)

	go func() {
		httpRequests.Collect(ch)
		close(ch)
	}()

	var total float64

	for m := range ch {
		var pb clientmodel.Metric
		require.NoError(t, m.Write(&pb))

		total += pb.GetCounter().GetValue()
	}

	return total
}
