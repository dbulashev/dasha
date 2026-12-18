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
	"github.com/dbulashev/dasha/internal/testinfra/pgfake"
	"github.com/dbulashev/dasha/internal/version"
)

func TestMapDatabaseError(t *testing.T) {
	t.Parallel()

	// The handler only ever sees errors wrapped by the repository.
	wrapped := func(err error) func(*testing.T) error {
		return func(*testing.T) error { return fmt.Errorf("GetTablesDescribe | scan | %w", err) }
	}
	pgErr := func(code string) func(*testing.T) error {
		return wrapped(&pgconn.PgError{Severity: "FATAL", Code: code, Message: code}) //nolint:exhaustruct
	}

	tests := []struct {
		name       string
		err        func(*testing.T) error
		wantCode   int // 0: not mapped
		wantReason serverhttp.InstanceUnavailableReason
	}{
		{name: "lock timeout is 423", err: pgErr("55P03"), wantCode: http.StatusLocked},
		{name: "deadline is 504", err: wrapped(context.DeadlineExceeded), wantCode: http.StatusGatewayTimeout},
		{name: "statement_timeout is 504", err: pgErr("57014"), wantCode: http.StatusGatewayTimeout},
		{
			name: "starting up is 503", err: pgErr("57P03"),
			wantCode: http.StatusServiceUnavailable, wantReason: serverhttp.InstanceUnavailableStartingUp,
		},
		{
			name: "shutdown at connect is 503",
			err: func(t *testing.T) error {
				return clusterConnectErr(t, pgfake.RejectStartup(t, "57P01").DSN("disable"))
			},
			wantCode: http.StatusServiceUnavailable, wantReason: serverhttp.InstanceUnavailableStartingUp,
		},
		// It may be storage's connection that was terminated.
		{name: "shutdown mid-query is not mapped", err: pgErr("57P01")},
		{name: "crash shutdown mid-query is not mapped", err: pgErr("57P02")},
		{
			name: "too many connections is 503", err: pgErr("53300"),
			wantCode: http.StatusServiceUnavailable, wantReason: serverhttp.InstanceUnavailableTooManyConnections,
		},
		{
			name: "connect refused is 503",
			err: func(t *testing.T) error {
				return clusterConnectErr(t, "postgres://dasha@"+pgfake.ClosedAddr(t)+"/postgres?sslmode=disable")
			},
			wantCode: http.StatusServiceUnavailable, wantReason: serverhttp.InstanceUnavailableNotResponding,
		},
		{
			name: "connect timeout is 503, not 504",
			err: func(t *testing.T) error {
				return clusterConnectErr(t, pgfake.Silent(t).DSN("disable"))
			},
			wantCode: http.StatusServiceUnavailable, wantReason: serverhttp.InstanceUnavailableNotResponding,
		},
		{
			name: "connect 28P01 is not mapped",
			err: func(t *testing.T) error {
				return clusterConnectErr(t, pgfake.RejectStartup(t, "28P01").DSN("disable"))
			},
		},
		{name: "28P01 is not mapped", err: pgErr("28P01")},
		{name: "28000 is not mapped", err: pgErr("28000")},
		{name: "3D000 is not mapped", err: pgErr("3D000")},
		{name: "client disconnect is not mapped", err: wrapped(context.Canceled)},
		{name: "other database error is not mapped", err: wrapped(errors.New("syntax error"))},
		{name: "unrelated SQLSTATE is not mapped", err: pgErr("42P01")},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := mapDatabaseError(tt.err(t))
			if tt.wantCode == 0 {
				assert.Nil(t, got)

				return
			}

			require.NotNil(t, got)
			assert.Equal(t, tt.wantCode, got.code)
			assert.Equal(t, tt.wantReason, got.reason)
			assert.NotEmpty(t, got.message)
		})
	}
}

// clusterConnectErr connects the way a cluster pool does: getPool stamps this
// application_name, and InstanceUnavailable tells cluster connects by it.
func clusterConnectErr(t *testing.T, dsn string) error {
	t.Helper()

	cfg, err := pgconn.ParseConfig(dsn)
	require.NoError(t, err)

	cfg.RuntimeParams["application_name"] = fmt.Sprintf("dasha %s %s", version.GetBuildNumber(), version.GetBuildDate())
	cfg.ConnectTimeout = 200 * time.Millisecond

	conn, err := pgconn.ConnectConfig(t.Context(), cfg)
	if err == nil {
		_ = conn.Close(t.Context())
	}

	require.Error(t, err)

	return err
}

func TestErrorHandler_InstanceUnavailable(t *testing.T) {
	t.Parallel()

	startingUp := fmt.Errorf("GetCommonSummary | %w",
		&pgconn.PgError{Severity: "FATAL", Code: "57P03", Message: "the database system is starting up"}) //nolint:exhaustruct

	t.Run("GET", func(t *testing.T) {
		t.Parallel()

		core, logs := observer.New(zap.DebugLevel)
		rec := httptest.NewRecorder()
		errorHandler(zap.New(core))(rec, httptest.NewRequest(http.MethodGet, "/api/common/summary", nil), startingUp)

		assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
		assert.JSONEq(t, `{"message":"`+msgInstanceStartingUp+`","reason":"starting_up"}`, rec.Body.String())
		assert.Empty(t, rec.Header().Get("Retry-After"))

		assert.Zero(t, logs.FilterLevelExact(zap.ErrorLevel).Len())

		warns := logs.FilterLevelExact(zap.WarnLevel).All()
		require.Len(t, warns, 1)
		fields := warns[0].ContextMap()
		assert.Equal(t, "starting_up", fields["reason"])
		assert.EqualValues(t, http.StatusServiceUnavailable, fields["status"])
		assert.Contains(t, fields["error"], "57P03")
	})

	t.Run("HEAD", func(t *testing.T) {
		t.Parallel()

		rec := httptest.NewRecorder()
		errorHandler(zap.NewNop())(rec, httptest.NewRequest(http.MethodHead, "/api/common/summary", nil), startingUp)

		assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
		assert.Empty(t, rec.Body.String())
	})

	t.Run("timeout keeps the plain body", func(t *testing.T) {
		t.Parallel()

		core, logs := observer.New(zap.DebugLevel)
		rec := httptest.NewRecorder()
		errorHandler(zap.New(core))(rec, httptest.NewRequest(http.MethodGet, "/api/common/summary", nil),
			fmt.Errorf("GetCommonSummary | %w", context.DeadlineExceeded))

		assert.Equal(t, http.StatusGatewayTimeout, rec.Code)
		assert.JSONEq(t, `{"message":"`+msgQueryTimeout+`"}`, rec.Body.String())

		warns := logs.FilterLevelExact(zap.WarnLevel).All()
		require.Len(t, warns, 1)
		assert.NotContains(t, warns[0].ContextMap(), "reason")
	})

	t.Run("bad credentials stay a 500 error", func(t *testing.T) {
		t.Parallel()

		core, logs := observer.New(zap.DebugLevel)
		rec := httptest.NewRecorder()
		errorHandler(zap.New(core))(rec, httptest.NewRequest(http.MethodGet, "/api/common/summary", nil),
			fmt.Errorf("GetCommonSummary | %w",
				&pgconn.PgError{Severity: "FATAL", Code: "28P01", Message: "password authentication failed"})) //nolint:exhaustruct

		assert.Equal(t, http.StatusInternalServerError, rec.Code)
		assert.Equal(t, 1, logs.FilterLevelExact(zap.ErrorLevel).Len())
		assert.Zero(t, logs.FilterLevelExact(zap.WarnLevel).Len())
	})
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
	shutdownErr := fmt.Errorf("GetPiiCatalogStatus | %w",
		&pgconn.PgError{Severity: "FATAL", Code: "57P01", Message: "terminating connection due to administrator command"}) //nolint:exhaustruct

	for _, tc := range []struct {
		name, path string
		err        error
		wantStatus int // 0: left to the default handler
		wantCode   string
	}{
		{"binding error", "/api/pii-catalog/columns", bindErr, http.StatusBadRequest, "bad_request"},
		{"storage timeout", "/api/pii-catalog/status", timeoutErr, http.StatusGatewayTimeout, "timeout"},
		{"internal error", "/api/pii-catalog/columns", sqlErr, http.StatusInternalServerError, "internal"},
		{"storage restart", "/api/pii-catalog/status", shutdownErr, http.StatusInternalServerError, "internal"},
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
