package auth

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.uber.org/zap"

	"github.com/dbulashev/dasha/internal/config"
	"github.com/dbulashev/dasha/internal/httpx"
)

// runMW passes r through mw to h and returns the chain's error.
func runMW(mw httpx.Middleware, r *http.Request, h httpx.HandlerFunc) error {
	return mw(h)(httptest.NewRecorder(), r)
}

func okHandler(called *bool) httpx.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) error {
		*called = true
		w.WriteHeader(http.StatusOK)

		return nil
	}
}

func assertStatus(t *testing.T, err error, want int) {
	t.Helper()

	he, ok := errors.AsType[*httpx.Error](err)
	if !ok {
		t.Fatalf("expected *httpx.Error, got %T (%v)", err, err)
	}

	if he.Code != want {
		t.Errorf("expected %d, got %d", want, he.Code)
	}
}

var testTokenCfg = config.AuthConfig{
	Mode: config.AuthModeToken,
	Tokens: []config.AuthToken{
		{Name: "test", Token: "test-token-123", Role: "viewer"},
	},
}

func TestNoopMiddleware(t *testing.T) {
	for _, cfg := range []config.AuthConfig{{Mode: config.AuthModeNone}, {}} {
		mw := NewAuthMiddleware(cfg, nil, nil, nil, zap.NewNop())

		called := false
		if err := runMW(mw, httptest.NewRequest(http.MethodGet, "/api/clusters", nil), okHandler(&called)); err != nil {
			t.Fatalf("mode %q: unexpected error: %v", cfg.Mode, err)
		}

		if !called {
			t.Fatalf("mode %q: handler was not called", cfg.Mode)
		}
	}
}

func TestTokenMiddleware_ValidToken(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/api/clusters", nil)
	req.Header.Set("X-API-Key", "test-token-123")

	mw := NewAuthMiddleware(testTokenCfg, nil, nil, nil, zap.NewNop())

	var gotUser *UserContext

	err := runMW(mw, req, func(_ http.ResponseWriter, r *http.Request) error {
		gotUser = GetUser(r)
		return nil
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if gotUser == nil {
		t.Fatal("user context not set")
	}

	if gotUser.Name != "test" {
		t.Errorf("expected name 'test', got %q", gotUser.Name)
	}

	if gotUser.Role != "viewer" {
		t.Errorf("expected role 'viewer', got %q", gotUser.Role)
	}

	if gotUser.AuthMethod != MethodToken {
		t.Errorf("expected auth method 'token', got %q", gotUser.AuthMethod)
	}
}

func TestTokenMiddleware_MissingOrInvalidToken(t *testing.T) {
	mw := NewAuthMiddleware(testTokenCfg, nil, nil, nil, zap.NewNop())

	for _, key := range []string{"", "wrong-token"} {
		req := httptest.NewRequest(http.MethodGet, "/api/clusters", nil)
		if key != "" {
			req.Header.Set("X-API-Key", key)
		}

		called := false
		assertStatus(t, runMW(mw, req, okHandler(&called)), http.StatusUnauthorized)

		if called {
			t.Fatalf("key %q reached the handler", key)
		}
	}
}

func TestSkipAuth(t *testing.T) {
	mw := SkipAuth(NewAuthMiddleware(testTokenCfg, nil, nil, nil, zap.NewNop()), "/api/auth/info")

	called := false
	if err := runMW(mw, httptest.NewRequest(http.MethodGet, "/api/auth/info", nil), okHandler(&called)); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !called {
		t.Fatal("handler should have been called (path skipped)")
	}

	assertStatus(t, runMW(mw, httptest.NewRequest(http.MethodGet, "/api/auth/info/x", nil), okHandler(&called)),
		http.StatusUnauthorized)
}

func TestSkipAuthPrefix(t *testing.T) {
	mw := SkipAuthPrefix(NewAuthMiddleware(testTokenCfg, nil, nil, nil, zap.NewNop()), "/auth/")

	called := false
	if err := runMW(mw, httptest.NewRequest(http.MethodGet, "/auth/login", nil), okHandler(&called)); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !called {
		t.Fatal("handler should have been called (prefix skipped)")
	}

	assertStatus(t, runMW(mw, httptest.NewRequest(http.MethodGet, "/api/auth/login", nil), okHandler(&called)),
		http.StatusUnauthorized)
}

func TestRequestScheme(t *testing.T) {
	for _, tc := range []struct {
		header, value, want string
	}{
		{"", "", "http"},
		{"X-Forwarded-Proto", "https", "https"},
		{"X-Forwarded-Protocol", "https", "https"},
		{"X-Forwarded-Ssl", "on", "https"},
		{"X-Forwarded-Ssl", "off", "http"},
		{"X-Url-Scheme", "https", "https"},
	} {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		if tc.header != "" {
			req.Header.Set(tc.header, tc.value)
		}

		if got := requestScheme(req); got != tc.want {
			t.Errorf("%s=%s: scheme = %q, want %q", tc.header, tc.value, got, tc.want)
		}
	}

	req := httptest.NewRequest(http.MethodGet, "https://example.test/", nil)
	req.Header.Set("X-Forwarded-Proto", "http")

	if !isSecureRequest(req) {
		t.Error("a TLS connection is secure whatever the proxy says")
	}
}

func TestExtractRoleFromClaims(t *testing.T) {
	tests := []struct {
		name        string
		claims      map[string]any
		claimPath   string
		roleMapping map[string]string
		want        string
		wantMapped  bool
	}{
		{
			name:      "keycloak admin",
			claims:    map[string]any{"realm_access": map[string]any{"roles": []any{"admin", "viewer"}}},
			claimPath: "realm_access.roles",
			want:      "admin",
		},
		{
			name:      "keycloak viewer",
			claims:    map[string]any{"realm_access": map[string]any{"roles": []any{"viewer"}}},
			claimPath: "realm_access.roles",
			want:      "viewer",
		},
		{
			name:      "missing claim",
			claims:    map[string]any{},
			claimPath: "realm_access.roles",
			want:      "viewer",
		},
		{
			name:      "no known role",
			claims:    map[string]any{"realm_access": map[string]any{"roles": []any{"unknown"}}},
			claimPath: "realm_access.roles",
			want:      "viewer",
		},
		{
			name:        "mapping: corporate group to admin",
			claims:      map[string]any{"groups": []any{"dba_team", "dev_team"}},
			claimPath:   "groups",
			roleMapping: map[string]string{"dba_team": "admin", "dev_team": "viewer"},
			want:        "admin",
			wantMapped:  true,
		},
		{
			name:        "mapping: corporate group to viewer",
			claims:      map[string]any{"groups": []any{"dev_team"}},
			claimPath:   "groups",
			roleMapping: map[string]string{"dba_team": "admin", "dev_team": "viewer"},
			want:        "viewer",
			wantMapped:  true,
		},
		{
			name:        "mapping: no matching group",
			claims:      map[string]any{"groups": []any{"sales"}},
			claimPath:   "groups",
			roleMapping: map[string]string{"dba_team": "admin", "dev_team": "viewer"},
			want:        "viewer",
		},
		{
			name:        "mapping: admin wins over viewer",
			claims:      map[string]any{"groups": []any{"dev_team", "dba_team"}},
			claimPath:   "groups",
			roleMapping: map[string]string{"dba_team": "admin", "dev_team": "viewer"},
			want:        "admin",
			wantMapped:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, mapped := extractRoleFromClaims(tt.claims, tt.claimPath, tt.roleMapping)
			if got != tt.want || mapped != tt.wantMapped {
				t.Errorf("extractRoleFromClaims() = %q, %v; want %q, %v", got, mapped, tt.want, tt.wantMapped)
			}
		})
	}
}

func TestExtractRoleDenyUnmapped(t *testing.T) {
	mapping := map[string]string{"dba_team": "admin", "dev_team": "viewer"}

	tests := []struct {
		name     string
		deny     bool
		claims   map[string]any
		wantRole string
		wantOK   bool
	}{
		{name: "deny off, unmapped user gets viewer", deny: false, claims: map[string]any{"groups": []any{"sales"}}, wantRole: "viewer", wantOK: true},
		{name: "deny on, unmapped user rejected", deny: true, claims: map[string]any{"groups": []any{"sales"}}, wantRole: "", wantOK: false},
		{name: "deny on, missing claim rejected", deny: true, claims: map[string]any{}, wantRole: "", wantOK: false},
		{name: "deny on, mapped viewer allowed", deny: true, claims: map[string]any{"groups": []any{"dev_team"}}, wantRole: "viewer", wantOK: true},
		{name: "deny on, mapped admin allowed", deny: true, claims: map[string]any{"groups": []any{"sales", "dba_team"}}, wantRole: "admin", wantOK: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &OIDCProvider{ //nolint:exhaustruct
				cfg:         config.OIDCConfig{RoleMapping: mapping, DenyUnmapped: tt.deny}, //nolint:exhaustruct
				roleClaim:   "groups",
				roleMapping: mapping,
				logger:      zap.NewNop(),
			}

			role, ok := p.ExtractRole(tt.claims)
			if role != tt.wantRole || ok != tt.wantOK {
				t.Errorf("ExtractRole() = %q, %v; want %q, %v", role, ok, tt.wantRole, tt.wantOK)
			}
		})
	}
}
