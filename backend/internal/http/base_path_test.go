package http

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.uber.org/zap"

	"github.com/dbulashev/dasha/internal/auth"
	"github.com/dbulashev/dasha/internal/config"
	"github.com/dbulashev/dasha/internal/httpx"
)

func noContent(w http.ResponseWriter, _ *http.Request) error {
	w.WriteHeader(http.StatusOK)

	return nil
}

func TestBasePathKeepsAuthentication(t *testing.T) {
	for _, prefix := range []string{"", "/dasha", "/tools/dasha", "/apiary", "/authentication", "/mcp-tools", "/tools/api"} {
		t.Run(prefix, func(t *testing.T) {
			cfg := config.AuthConfig{Mode: config.AuthModeToken, Tokens: []config.AuthToken{{Name: "test", Token: "local-test-token", Role: config.RoleViewer}}} //nolint:exhaustruct
			enforcer, err := auth.NewCasbinEnforcer()
			if err != nil {
				t.Fatal(err)
			}
			mux := http.NewServeMux()
			mux.Handle("GET /api/private", httpx.Route(func(w http.ResponseWriter, r *http.Request) error {
				if r.URL.Path != "/api/private" || r.URL.Query().Get("q") != "a/b" {
					t.Errorf("prefix changed the route or query: %s", r.URL)
				}
				return noContent(w, r)
			}))
			mux.Handle("POST /api/private", httpx.Route(noContent))
			h := StripBasePath(prefix, httpx.NewHandler(mux, httpx.WriteError, nil,
				auth.NewAuthMiddleware(cfg, nil, nil, nil, zap.NewNop()),
				auth.NewCasbinMiddleware(cfg, enforcer, zap.NewNop()),
			))
			for _, path := range []string{prefix + "/api/private", "/api/private"} {
				for _, key := range []string{"", "local-test-token"} {
					req := httptest.NewRequest(http.MethodGet, path+"?q=a%2Fb", nil)
					req.Header.Set("X-API-Key", key)
					rec := httptest.NewRecorder()
					h.ServeHTTP(rec, req)
					want := http.StatusOK
					if key == "" {
						want = http.StatusUnauthorized
					}
					if rec.Code != want {
						t.Fatalf("status = %d, want %d", rec.Code, want)
					}
				}
			}
			req := httptest.NewRequest(http.MethodPost, prefix+"/api/private", nil)
			req.Header.Set("X-API-Key", "local-test-token")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden {
				t.Fatal("prefix allowed a viewer to bypass RBAC")
			}
		})
	}
}

func TestBasePathPreservesInternalRoutes(t *testing.T) {
	for _, prefix := range []string{"/dasha", "/tools/dasha", "/tools/api"} {
		t.Run(prefix, func(t *testing.T) {
			echoPath := httpx.Route(func(w http.ResponseWriter, r *http.Request) error {
				_, err := io.WriteString(w, r.URL.Path+"?"+r.URL.RawQuery)
				return err
			})
			mux := http.NewServeMux()
			for _, pattern := range []string{"GET /api/auth/info", "GET /auth/login", "GET /api/private/{id}"} {
				mux.Handle(pattern, echoPath)
			}
			mux.Handle("POST /auth/logout", httpx.Route(noContent))
			h := StripBasePath(prefix, httpx.NewHandler(mux, httpx.WriteError, nil))
			for _, canonical := range []string{"/api/auth/info", "/auth/login", "/api/private/123"} {
				for _, path := range []string{canonical, prefix + canonical} {
					rec := httptest.NewRecorder()
					h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path+"?q=a%2Fb", nil))
					if rec.Code != http.StatusOK || rec.Body.String() != canonical+"?q=a%2Fb" {
						t.Errorf("%s → %d %q", path, rec.Code, rec.Body.String())
					}
				}
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/auth/logout", nil))
			if rec.Code != http.StatusMethodNotAllowed {
				t.Errorf("internal route status changed: %d", rec.Code)
			}
		})
	}
}
