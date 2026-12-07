package http

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/dbulashev/dasha/gen/serverhttp"
	"github.com/dbulashev/dasha/internal/auth"
	"github.com/dbulashev/dasha/internal/config"
	"github.com/dbulashev/dasha/internal/httpx"
)

func TestMapDatabaseError(t *testing.T) {
	t.Parallel()

	// Both cases arrive wrapped in the repository's error chain, which is the
	// only form the error handler ever sees.
	lockErr := fmt.Errorf("GetTablesDescribe | scan | %w",
		&pgconn.PgError{Code: "55P03", Message: "canceled on lock timeout"}) //nolint:exhaustruct
	timeoutErr := fmt.Errorf("GetTablesDescribe | getTablesDescribeMetadata | scan | %w",
		context.DeadlineExceeded)
	statementTimeoutErr := fmt.Errorf("getQueriesReport | %w",
		&pgconn.PgError{Code: "57014", Message: "canceling statement due to statement timeout"}) //nolint:exhaustruct

	tests := []struct {
		name     string
		err      error
		wantCode int
	}{
		{name: "lock timeout is 423", err: lockErr, wantCode: http.StatusLocked},
		{name: "deadline is 504", err: timeoutErr, wantCode: http.StatusGatewayTimeout},
		{name: "statement_timeout is 504", err: statementTimeoutErr, wantCode: http.StatusGatewayTimeout},
		{name: "client disconnect is not mapped", err: context.Canceled, wantCode: 0},
		{name: "other database error is not mapped", err: errors.New("syntax error"), wantCode: 0},
		{
			name: "unrelated SQLSTATE is not mapped",
			err: fmt.Errorf("scan | %w",
				&pgconn.PgError{Code: "42P01", Message: "relation does not exist"}), //nolint:exhaustruct
			wantCode: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assertMapped(t, mapDatabaseError(tt.err), tt.wantCode, tt.err)
		})
	}
}

// assertMapped checks one mapping result: wantCode 0 means the error is none of
// the handler's business and must pass through unmapped.
func assertMapped(t *testing.T, got *httpx.Error, wantCode int, src error) {
	t.Helper()

	if wantCode == 0 {
		if got != nil {
			t.Fatalf("expected no mapping, got %d", got.Code)
		}

		return
	}

	if got == nil {
		t.Fatalf("expected %d, got no mapping", wantCode)
	}

	if got.Code != wantCode {
		t.Errorf("expected %d, got %d", wantCode, got.Code)
	}

	// The original error must stay reachable: the handler logs it.
	if !errors.Is(got, src) {
		t.Error("original error should stay reachable for the log")
	}
}

func TestExtendDeadlines(t *testing.T) {
	t.Parallel()

	slow := httpx.Route(func(w http.ResponseWriter, r *http.Request) error {
		body := "ok"

		select {
		case <-time.After(300 * time.Millisecond):
		case <-r.Context().Done():
			body = "cancelled"
		}

		_, err := io.WriteString(w, body)

		return err
	})

	mux := http.NewServeMux()
	mux.Handle("GET /slow", slow)
	mux.Handle("GET /other", slow)

	srv := httptest.NewUnstartedServer(httpx.NewHandler(mux, httpx.WriteError, nil,
		extendDeadlines("/slow", 5*time.Second, zap.NewNop())))
	srv.Config.ReadTimeout = 100 * time.Millisecond
	srv.Config.WriteTimeout = 100 * time.Millisecond
	srv.Start()
	t.Cleanup(srv.Close)

	resp, err := srv.Client().Get(srv.URL + "/slow")
	require.NoError(t, err)

	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	assert.Equal(t, "ok", string(body), "the read deadline must not cancel the request")

	resp, err = srv.Client().Get(srv.URL + "/other")
	if err == nil {
		_ = resp.Body.Close()
	}

	assert.Error(t, err, "other routes keep the server-wide WriteTimeout")
}

func TestWritePIIError(t *testing.T) {
	t.Parallel()

	bindErr := httpx.NewError(http.StatusBadRequest, "Invalid format for parameter database: bad")
	sqlErr := fmt.Errorf("GetPiiCatalogColumns | %w",
		&pgconn.PgError{Code: "42P01", Message: "relation \"pii_catalog_column\" does not exist"}) //nolint:exhaustruct
	timeoutErr := fmt.Errorf("GetPiiCatalogStatus | %w",
		&pgconn.PgError{Code: "57014", Message: "canceling statement due to statement timeout"}) //nolint:exhaustruct

	for _, tc := range []struct {
		name, path string
		err        error
		wantStatus int // 0: left to the default handler
		wantCode   string
	}{
		{"binding error", "/api/pii-catalog/columns", bindErr, http.StatusBadRequest, "bad_request"},
		{"storage timeout", "/api/pii-catalog/status", timeoutErr, http.StatusGatewayTimeout, "timeout"},
		{"internal error", "/api/pii-catalog/columns", sqlErr, http.StatusInternalServerError, "internal"},
		{"other path", "/api/clusters", bindErr, 0, ""},
		{"error before the handler", "/api/pii-catalog/columns", httpx.NewError(http.StatusNotFound, "Not Found"), 0, ""},
		{"client gone", "/api/pii-catalog/columns", fmt.Errorf("x | %w", context.Canceled), 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)

			require.Equal(t, tc.wantStatus != 0, writePIIError(rec, req, tc.err, zap.NewNop()))

			if tc.wantStatus == 0 {
				return
			}

			assert.Equal(t, tc.wantStatus, rec.Code)

			var body serverhttp.PiiCatalogError
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
			assert.Equal(t, tc.wantCode, string(body.Code))
			assert.NotContains(t, rec.Body.String(), "pii_catalog_column", "the cause must stay in the log")
		})
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/pii-catalog/columns", nil)
	require.True(t, writePIIError(rec, req, bindErr, zap.NewNop()))
	assert.JSONEq(t, `{"code":"bad_request","message":"Invalid format for parameter database: bad"}`, rec.Body.String())
}

func TestNew_PIICatalogRateLimitedIsAudited(t *testing.T) {
	t.Parallel()

	core, logs := observer.New(zap.InfoLevel)
	logger := zap.New(core)

	pass := func(next httpx.HandlerFunc) httpx.HandlerFunc { return next }
	tokenAuth := func(next httpx.HandlerFunc) httpx.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) error {
			return next(w, auth.SetUser(r, &auth.UserContext{Name: "classifier", AuthMethod: auth.MethodToken})) //nolint:exhaustruct
		}
	}

	rl := auth.NewRateLimiter(config.AuthConfig{ //nolint:exhaustruct
		RateLimit: &config.RateLimitConfig{RequestsPerSecond: 0.001, Burst: 1},
	}, zap.NewNop())
	t.Cleanup(rl.Stop)

	gate := auth.NewPIICatalogGate(config.PIICatalogConfig{ //nolint:exhaustruct
		Enabled: true, AllowedTokens: []string{"classifier"},
	}, logger)

	api := New(newPIIHandlers(&fakePIIStore{}), pass, rl.Middleware, pass, tokenAuth, pass, gate, logger) //nolint:exhaustruct

	for i, want := range []int{http.StatusOK, http.StatusTooManyRequests} {
		rec := httptest.NewRecorder()
		api.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/pii-catalog/status", nil))

		require.Equal(t, want, rec.Code, "request %d", i)
		assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"), "request %d", i)
	}

	assert.Equal(t, 2, logs.FilterMessage("pii_catalog access").FilterField(zap.Bool("audit", true)).Len())
}
