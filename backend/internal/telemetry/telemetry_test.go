package telemetry

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"go.uber.org/zap"
)

func TestCodeClass(t *testing.T) {
	t.Parallel()

	for code, want := range map[int]string{
		0: "other", 99: "other", 101: "1xx", 200: "2xx", 204: "2xx", 304: "3xx",
		401: "4xx", 429: "4xx", 500: "5xx", 599: "5xx", 600: "other",
	} {
		if got := CodeClass(code); got != want {
			t.Errorf("CodeClass(%d) = %q, want %q", code, got, want)
		}
	}
}

func TestHandler(t *testing.T) {
	t.Parallel()

	reg := prometheus.NewRegistry()
	if err := registerProcess(reg, ModeAPI); err != nil {
		t.Fatal(err)
	}

	h := handler(reg, zap.NewNop())

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("GET /metrics: status %d", rec.Code)
	}

	body := rec.Body.String()
	for _, want := range []string{
		`dasha_build_info{build_date="BUILD_DATE",mode="api",version="dev"} 1`,
		"go_goroutines ",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("GET /metrics: no %q in\n%s", want, body)
		}
	}

	for _, req := range []*http.Request{
		httptest.NewRequest(http.MethodGet, "/", nil),
		httptest.NewRequest(http.MethodGet, "/metrics/", nil),
		httptest.NewRequest(http.MethodGet, "/debug/pprof/", nil),
		httptest.NewRequest(http.MethodPost, "/metrics", nil),
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusNotFound {
			t.Errorf("%s %s: status %d, want 404", req.Method, req.URL.Path, rec.Code)
		}
	}
}

func TestServeBusyPort(t *testing.T) {
	t.Parallel()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	if _, err := serve(prometheus.NewRegistry(), ln.Addr().String(), zap.NewNop()); err == nil {
		t.Fatal("serve on a busy port: no error")
	}
}

func TestServeStop(t *testing.T) {
	t.Parallel()

	stop, err := serve(prometheus.NewRegistry(), "127.0.0.1:0", zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}

	if err := stop(context.Background()); err != nil {
		t.Fatalf("stop: %v", err)
	}
}
