package auth

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"go.uber.org/zap"

	"github.com/dbulashev/dasha/internal/config"
)

func TestCasbinEnforcer_Policies(t *testing.T) {
	enforcer, err := NewCasbinEnforcer()
	if err != nil {
		t.Fatalf("NewCasbinEnforcer: %v", err)
	}

	tests := []struct {
		role, path, method string
		want               bool
	}{
		{"admin", "/api/clusters", "GET", true},
		{"admin", "/api/clusters", "POST", true},
		{"admin", "/api/clusters", "DELETE", true},
		{"viewer", "/api/clusters", "GET", true},
		{"viewer", "/api/clusters", "POST", false},
		{"viewer", "/api/clusters", "DELETE", false},
		{"viewer", "/api/settings/analyze", "GET", true},
		{"unknown", "/api/clusters", "GET", false},

		// A viewer may manage its own tokens but must not reach the administration
		// endpoints, even though it holds a blanket GET on /api/*.
		{"viewer", "/api/auth/tokens", "GET", true},
		{"viewer", "/api/auth/tokens", "POST", true},
		{"viewer", "/api/auth/tokens/abc", "DELETE", true},
		{"viewer", "/api/auth/admin/tokens", "GET", false},
		{"viewer", "/api/auth/admin/tokens/abc", "DELETE", false},
		{"viewer", "/api/auth/admin/users", "GET", false},
		{"admin", "/api/auth/admin/tokens", "GET", true},
		{"admin", "/api/auth/admin/tokens/abc", "DELETE", true},
		{"admin", "/api/auth/admin/users", "GET", true},

		// The log source check exposes index names and a sample record.
		{"viewer", "/api/logs", "GET", true},
		{"viewer", "/api/logs/check", "GET", false},
		{"viewer", "/api/logs/insights", "GET", true},
		{"viewer", "/api/logs/plans", "GET", true},
		{"viewer", "/api/logs/plans/compare", "GET", true},
		{"viewer", "/api/logs/scans/6f1c0b9e-0f8e-4a1d-9a7e-2f0e7c0f1a2b/groups", "GET", true},
		{"admin", "/api/logs/check", "GET", true},
	}

	for _, tt := range tests {
		t.Run(tt.role+"_"+tt.method+"_"+tt.path, func(t *testing.T) {
			got, err := enforcer.Enforce(tt.role, tt.path, tt.method)
			if err != nil {
				t.Fatalf("Enforce error: %v", err)
			}
			if got != tt.want {
				t.Errorf("Enforce(%q, %q, %q) = %v, want %v", tt.role, tt.path, tt.method, got, tt.want)
			}
		})
	}
}

func asUser(method, path, role string) *http.Request {
	req := httptest.NewRequest(method, path, nil)
	if role == "" {
		return req
	}

	return SetUser(req, &UserContext{Name: "test-" + role, Role: role, AuthMethod: MethodToken})
}

func TestCasbinMiddleware_Noop(t *testing.T) {
	mw := NewCasbinMiddleware(config.AuthConfig{Mode: config.AuthModeNone}, nil, zap.NewNop())

	called := false
	if err := runMW(mw, asUser(http.MethodGet, "/api/clusters", ""), okHandler(&called)); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !called {
		t.Fatal("handler not called")
	}
}

func TestCasbinMiddleware_Allowed(t *testing.T) {
	enforcer, _ := NewCasbinEnforcer()
	mw := NewCasbinMiddleware(config.AuthConfig{Mode: config.AuthModeToken}, enforcer, zap.NewNop())

	for _, req := range []*http.Request{
		asUser(http.MethodGet, "/api/clusters", "viewer"),
		asUser(http.MethodHead, "/api/clusters", "viewer"),
		asUser(http.MethodHead, "/api/clusters", "admin"),
		asUser(http.MethodPost, "/api/clusters", "admin"),
	} {
		called := false
		if err := runMW(mw, req, okHandler(&called)); err != nil {
			t.Fatalf("%s %s: unexpected error: %v", req.Method, req.URL.Path, err)
		}

		if !called {
			t.Fatalf("%s %s: handler not called", req.Method, req.URL.Path)
		}
	}
}

func TestCasbinMiddleware_ViewerDeniedPOST(t *testing.T) {
	enforcer, _ := NewCasbinEnforcer()
	mw := NewCasbinMiddleware(config.AuthConfig{Mode: config.AuthModeToken}, enforcer, zap.NewNop())

	assertStatus(t, runMW(mw, asUser(http.MethodPost, "/api/clusters", "viewer"), pass), http.StatusForbidden)
}

func TestCasbinMiddleware_NoUser(t *testing.T) {
	enforcer, _ := NewCasbinEnforcer()
	mw := NewCasbinMiddleware(config.AuthConfig{Mode: config.AuthModeToken}, enforcer, zap.NewNop())

	assertStatus(t, runMW(mw, asUser(http.MethodGet, "/api/clusters", ""), pass), http.StatusUnauthorized)
}
