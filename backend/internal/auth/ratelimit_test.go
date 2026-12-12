package auth

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"go.uber.org/zap"

	"github.com/dbulashev/dasha/internal/config"
	"github.com/dbulashev/dasha/internal/httpx"
)

func requestFrom(remote string) *http.Request {
	req := httptest.NewRequest(http.MethodGet, "/api/clusters", nil)
	req.RemoteAddr = remote

	return req
}

func pass(http.ResponseWriter, *http.Request) error { return nil }

func TestRateLimitMiddleware_Disabled(t *testing.T) {
	cfg := config.AuthConfig{Mode: config.AuthModeNone}
	rl := NewRateLimiter(cfg, zap.NewNop())
	defer rl.Stop()

	called := false
	if err := runMW(rl.Middleware, requestFrom("10.0.0.1:12345"), okHandler(&called)); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !called {
		t.Fatal("handler not called")
	}
}

func TestRateLimitMiddleware_AllowsBurst(t *testing.T) {
	cfg := config.AuthConfig{
		Mode: config.AuthModeNone,
		RateLimit: &config.RateLimitConfig{
			RequestsPerSecond: 100,
			Burst:             5,
		},
	}
	rl := NewRateLimiter(cfg, zap.NewNop())
	defer rl.Stop()

	// Should allow up to burst size.
	for i := range 5 {
		if err := runMW(rl.Middleware, requestFrom("10.0.0.1:12345"), pass); err != nil {
			t.Fatalf("request %d should be allowed: %v", i, err)
		}
	}
}

func TestRateLimitMiddleware_Rejects(t *testing.T) {
	cfg := config.AuthConfig{
		Mode: config.AuthModeNone,
		RateLimit: &config.RateLimitConfig{
			RequestsPerSecond: 1,
			Burst:             2,
		},
	}
	rl := NewRateLimiter(cfg, zap.NewNop())
	defer rl.Stop()

	// Exhaust burst.
	for range 2 {
		_ = runMW(rl.Middleware, requestFrom("10.0.0.1:12345"), pass)
	}

	assertStatus(t, runMW(rl.Middleware, requestFrom("10.0.0.1:12345"), pass), http.StatusTooManyRequests)
}

func TestRateLimitMiddleware_PerIdentity(t *testing.T) {
	cfg := config.AuthConfig{
		Mode: config.AuthModeNone,
		RateLimit: &config.RateLimitConfig{
			RequestsPerSecond: 1,
			Burst:             1,
		},
	}
	rl := NewRateLimiter(cfg, zap.NewNop())
	defer rl.Stop()

	// First IP exhausts burst.
	_ = runMW(rl.Middleware, requestFrom("10.0.0.1:12345"), pass)

	// Second IP should still be allowed.
	if err := runMW(rl.Middleware, requestFrom("10.0.0.2:12345"), pass); err != nil {
		t.Fatalf("different IP should be allowed: %v", err)
	}
}

func TestRateLimitMiddleware_ForgedForwardedFor(t *testing.T) {
	cfg := config.AuthConfig{
		Mode: config.AuthModeNone,
		RateLimit: &config.RateLimitConfig{
			RequestsPerSecond: 0.001,
			Burst:             1,
		},
	}
	rl := NewRateLimiter(cfg, zap.NewNop())
	defer rl.Stop()

	for i, xff := range []string{"", "198.51.100.1", "198.51.100.2"} {
		req := requestFrom("203.0.113.7:5000")
		if xff != "" {
			req.Header.Set("X-Forwarded-For", xff)
		}

		err := runMW(rl.Middleware, req, pass)
		if i == 0 {
			if err != nil {
				t.Fatalf("first request: %v", err)
			}

			continue
		}

		assertStatus(t, err, http.StatusTooManyRequests)
	}
}

func TestRateLimitKey_User(t *testing.T) {
	req := SetUser(httptest.NewRequest(http.MethodGet, "/", nil),
		&UserContext{Name: "alice", Role: "admin", AuthMethod: MethodOIDC})

	if key := rateLimitKey(req); key != "user:alice" {
		t.Errorf("expected user:alice, got %q", key)
	}
}

func TestRateLimitKey_IP(t *testing.T) {
	if key := rateLimitKey(requestFrom("192.168.1.1:9999")); key != "ip:192.168.1.1" {
		t.Errorf("expected ip:192.168.1.1, got %q", key)
	}
}

func TestPathRateLimiter_ByRoutePattern(t *testing.T) {
	limit := &config.RateLimitConfig{RequestsPerSecond: 0.001, Burst: 1}
	p := NewPathRateLimiter(LimiterLogs, []string{"/api/logs/scans/{scan_id}"},
		RateLimitGroup{User: limit, Admin: nil}, nil, nil, zap.NewNop())
	defer p.Stop()

	mux := http.NewServeMux()
	mux.Handle("GET /api/logs/scans/{scan_id}", httpx.Route(pass))
	mux.Handle("GET /api/clusters", httpx.Route(pass))

	h := httpx.NewHandler(mux, httpx.WriteError, nil, p.Middleware)

	for i, tc := range []struct {
		path string
		want int
	}{
		{"/api/logs/scans/a", http.StatusOK},
		{"/api/logs/scans/b", http.StatusTooManyRequests},
		{"/api/clusters", http.StatusOK},
		{"/api/clusters", http.StatusOK},
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.path, nil))

		if rec.Code != tc.want {
			t.Fatalf("request %d %s: status = %d, want %d", i, tc.path, rec.Code, tc.want)
		}
	}
}
