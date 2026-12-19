package http

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeReadiness struct {
	done    chan struct{}
	pending []string
}

func (f *fakeReadiness) Done() <-chan struct{} { return f.done }
func (f *fakeReadiness) Pending() []string     { return f.pending }

func serveProbe(h http.Handler, method, path string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, path, nil))

	return rec
}

func assertProbe(t *testing.T, rec *httptest.ResponseRecorder, code int, want probeBody) {
	t.Helper()

	require.Equal(t, code, rec.Code, rec.Body.String())
	assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))
	assert.Equal(t, "no-store", rec.Header().Get("Cache-Control"))

	var got probeBody
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got), rec.Body.String())
	assert.Equal(t, want, got)
}

func nextTeapot() (http.Handler, *int) {
	calls := 0

	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++

		w.WriteHeader(http.StatusTeapot)
	}), &calls
}

func TestProbes_NilReadinessIsReady(t *testing.T) {
	t.Parallel()

	next, calls := nextTeapot()
	h := probes(nil, next)

	assertProbe(t, serveProbe(h, http.MethodGet, "/readyz"), http.StatusOK, probeBody{Status: "ready", Pending: nil})
	assertProbe(t, serveProbe(h, http.MethodGet, "/livez"), http.StatusOK, probeBody{Status: "ok", Pending: nil})
	assert.Zero(t, *calls)
}

func TestProbes_Readyz(t *testing.T) {
	t.Parallel()

	next, calls := nextTeapot()
	r := &fakeReadiness{done: make(chan struct{}), pending: []string{"patroni-dc1", "yc-prod"}}
	h := probes(r, next)

	assertProbe(t, serveProbe(h, http.MethodGet, "/readyz"), http.StatusServiceUnavailable,
		probeBody{Status: "starting", Pending: []string{"patroni-dc1", "yc-prod"}})
	assertProbe(t, serveProbe(h, http.MethodGet, "/livez"), http.StatusOK, probeBody{Status: "ok", Pending: nil})

	rec := serveProbe(h, http.MethodHead, "/readyz")
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)

	close(r.done)

	assertProbe(t, serveProbe(h, http.MethodGet, "/readyz"), http.StatusOK, probeBody{Status: "ready", Pending: nil})
	assertProbe(t, serveProbe(h, http.MethodPost, "/readyz"), http.StatusOK, probeBody{Status: "ready", Pending: nil})
	assert.Zero(t, *calls)
}

// Done is still open, but the last entry finished before Pending was called.
func TestProbes_ReadyzEmptyPendingIsReady(t *testing.T) {
	t.Parallel()

	next, _ := nextTeapot()
	h := probes(&fakeReadiness{done: make(chan struct{}), pending: nil}, next)

	rec := serveProbe(h, http.MethodGet, "/readyz")
	assertProbe(t, rec, http.StatusOK, probeBody{Status: "ready", Pending: nil})
	assert.NotContains(t, rec.Body.String(), "pending")
}

func TestProbes_OtherPathsGoNext(t *testing.T) {
	t.Parallel()

	next, calls := nextTeapot()
	h := probes(&fakeReadiness{done: make(chan struct{}), pending: []string{"slow"}}, next)

	for _, path := range []string{"/", "/readyz/", "/livez/x", "/api/readyz", "/api/clusters"} {
		assert.Equal(t, http.StatusTeapot, serveProbe(h, http.MethodGet, path).Code, path)
	}

	assert.Equal(t, 5, *calls)
}
