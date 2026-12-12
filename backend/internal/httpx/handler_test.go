package httpx

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func serve(h http.Handler, method, path string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, path, nil))

	return rec
}

func TestNewHandler_ErrorsAreJSON(t *testing.T) {
	t.Parallel()

	mux := http.NewServeMux()
	mux.Handle("POST /items", Route(func(w http.ResponseWriter, _ *http.Request) error {
		w.WriteHeader(http.StatusNoContent)

		return nil
	}))
	mux.Handle("GET /items/{id}", Route(func(_ http.ResponseWriter, _ *http.Request) error {
		return NewError(http.StatusConflict, "busy")
	}))

	h := NewHandler(mux, WriteError, nil)

	for _, tc := range []struct {
		method, path string
		code         int
		body         string
	}{
		{http.MethodGet, "/nowhere", http.StatusNotFound, `{"message":"Not Found"}`},
		{http.MethodGet, "/items", http.StatusMethodNotAllowed, `{"message":"Method Not Allowed"}`},
		{http.MethodGet, "/items/1", http.StatusConflict, `{"message":"busy"}`},
		{http.MethodPost, "/items", http.StatusNoContent, ""},
	} {
		rec := serve(h, tc.method, tc.path)

		assert.Equal(t, tc.code, rec.Code, tc.path)

		if tc.body == "" {
			assert.Empty(t, rec.Body.String(), tc.path)

			continue
		}

		assert.Equal(t, "application/json", rec.Header().Get("Content-Type"), tc.path)
		assert.JSONEq(t, tc.body, rec.Body.String(), tc.path)
	}

	rec := serve(h, http.MethodGet, "/items")
	assert.Equal(t, "POST", rec.Header().Get("Allow"))

	rec = serve(h, http.MethodHead, "/nowhere")
	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Empty(t, rec.Body.String(), "HEAD has no body")
}

func TestNewHandler_MiddlewareSeesRouteErrorAndPattern(t *testing.T) {
	t.Parallel()

	errRoute := errors.New("route failed")

	mux := http.NewServeMux()
	mux.Handle("GET /scans/{id}/groups", Route(func(_ http.ResponseWriter, _ *http.Request) error {
		return errRoute
	}))

	var order []string

	var (
		seenErr     error
		seenPattern string
	)

	mw := func(name string) Middleware {
		return func(next HandlerFunc) HandlerFunc {
			return func(w http.ResponseWriter, r *http.Request) error {
				order = append(order, name)
				seenPattern = Pattern(r)
				err := next(w, r)
				seenErr = err

				return err
			}
		}
	}

	var handled error

	h := NewHandler(mux, func(w http.ResponseWriter, r *http.Request, err error) {
		handled = err
		WriteError(w, r, err)
	}, nil, mw("outer"), mw("inner"))

	rec := serve(h, http.MethodGet, "/scans/7/groups")

	assert.Equal(t, []string{"outer", "inner"}, order)
	assert.Equal(t, "/scans/{id}/groups", seenPattern)
	require.ErrorIs(t, seenErr, errRoute)
	require.ErrorIs(t, handled, errRoute)
	assert.Equal(t, http.StatusInternalServerError, rec.Code)
	assert.JSONEq(t, `{"message":"Internal Server Error"}`, rec.Body.String())

	serve(h, http.MethodGet, "/unknown")
	assert.Empty(t, seenPattern)
}

func TestNewHandler_CommittedResponseIsKept(t *testing.T) {
	t.Parallel()

	mux := http.NewServeMux()
	mux.Handle("GET /partial", Route(func(w http.ResponseWriter, _ *http.Request) error {
		_, _ = w.Write([]byte("partial"))

		return errors.New("broken after the first byte")
	}))

	var committed bool

	h := NewHandler(mux, func(w http.ResponseWriter, r *http.Request, err error) {
		committed = Committed(w)
		WriteError(w, r, err)
	}, nil)

	rec := serve(h, http.MethodGet, "/partial")

	assert.True(t, committed)
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "partial", rec.Body.String())
}

func TestResponseWriterUnwraps(t *testing.T) {
	t.Parallel()

	rec := httptest.NewRecorder()
	w := &responseWriter{ResponseWriter: rec, committed: false, status: 0}

	require.NoError(t, http.NewResponseController(w).Flush())
	assert.True(t, rec.Flushed)
	assert.True(t, Committed(&unmatchedWriter{ResponseWriter: w, code: 0}))
}

func TestErrorWithInternal(t *testing.T) {
	t.Parallel()

	base := NewError(http.StatusLocked, "locked")
	cause := errors.New("sql")
	err := base.WithInternal(cause)

	require.ErrorIs(t, err, cause)
	assert.NoError(t, base.Internal, "the shared error stays untouched")

	code, msg := StatusOf(err)
	assert.Equal(t, http.StatusLocked, code)
	assert.Equal(t, "locked", msg)
}

func TestNewHandler_Observe(t *testing.T) {
	t.Parallel()

	mux := http.NewServeMux()
	mux.Handle("GET /ok/{id}", Route(func(w http.ResponseWriter, _ *http.Request) error {
		_, _ = w.Write([]byte("ok"))

		return nil
	}))
	mux.Handle("POST /fail", Route(func(_ http.ResponseWriter, _ *http.Request) error {
		return NewError(http.StatusConflict, "busy")
	}))
	mux.Handle("/any", Route(func(w http.ResponseWriter, _ *http.Request) error {
		w.WriteHeader(http.StatusAccepted)
		w.WriteHeader(http.StatusTeapot)

		return nil
	}))
	mux.Handle("GET /silent", Route(func(_ http.ResponseWriter, _ *http.Request) error {
		return nil
	}))

	denyPrivate := func(next HandlerFunc) HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) error {
			if r.Header.Get("X-Deny") != "" {
				return NewError(http.StatusUnauthorized, "unauthorized")
			}

			return next(w, r)
		}
	}

	var got Observation

	h := NewHandler(mux, WriteError, func(o Observation) { got = o }, denyPrivate)

	for _, tc := range []struct {
		name, method, path string
		deny               bool
		want               Observation
	}{
		{"write without WriteHeader", http.MethodGet, "/ok/1", false, obs("/ok/{id}", "GET", 200)},
		{"HEAD on a GET route", http.MethodHead, "/ok/1", false, obs("/ok/{id}", "GET", 200)},
		{"handler error", http.MethodPost, "/fail", false, obs("/fail", "POST", 409)},
		{"middleware 401", http.MethodGet, "/ok/1", true, obs("/ok/{id}", "GET", 401)},
		{"pattern without method", http.MethodPut, "/any", false, obs("/any", "PUT", 202)},
		{"nothing written", http.MethodGet, "/silent", false, obs("/silent", "GET", 200)},
		{"unmatched", "PROPFIND", "/nowhere", false, obs("", "PROPFIND", 404)},
		{"wrong method", http.MethodDelete, "/fail", false, obs("", "DELETE", 405)},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		if tc.deny {
			req.Header.Set("X-Deny", "1")
		}

		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		assert.Equal(t, tc.want.Status, rec.Code, tc.name)
		assert.Equal(t, tc.want.Pattern, got.Pattern, tc.name)
		assert.Equal(t, tc.want.Method, got.Method, tc.name)
		assert.Equal(t, tc.want.Status, got.Status, tc.name)
	}
}

func obs(pattern, method string, status int) Observation {
	return Observation{Pattern: pattern, Method: method, Status: status, Duration: 0}
}

func TestNewHandler_ObservePanic(t *testing.T) {
	t.Parallel()

	mux := http.NewServeMux()
	mux.Handle("GET /boom", Route(func(w http.ResponseWriter, _ *http.Request) error {
		_, _ = w.Write([]byte("partial"))

		panic("boom")
	}))

	var got Observation

	h := NewHandler(mux, WriteError, func(o Observation) { got = o })

	assert.PanicsWithValue(t, "boom", func() { serve(h, http.MethodGet, "/boom") })
	assert.Equal(t, obs("/boom", "GET", http.StatusInternalServerError), Observation{
		Pattern: got.Pattern, Method: got.Method, Status: got.Status, Duration: 0,
	})
}
