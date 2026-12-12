// Package main provides a routing fixture for container smoke tests.
package main

import (
	"io"
	"log"
	"net/http"
	"os"
	"time"

	"go.uber.org/zap"

	"github.com/dbulashev/dasha/internal/auth"
	"github.com/dbulashev/dasha/internal/config"
	dashahttp "github.com/dbulashev/dasha/internal/http"
	"github.com/dbulashev/dasha/internal/httpx"
)

func main() {
	prefix, err := config.NormalizeBasePath(os.Getenv("DASHA_BASE_PATH"))
	if err != nil {
		log.Fatal(err)
	}
	cfg := config.AuthConfig{Mode: config.AuthModeToken, Tokens: []config.AuthToken{ //nolint:exhaustruct
		{Name: "viewer", Token: "local-test-viewer", Role: config.RoleViewer},
		{Name: "admin", Token: "local-test-admin", Role: config.RoleAdmin},
	}}
	enforcer, err := auth.NewCasbinEnforcer()
	if err != nil {
		log.Fatal(err)
	}
	public := func(mw httpx.Middleware) httpx.Middleware {
		return auth.SkipAuth(auth.SkipAuthPrefix(mw, "/auth/"), "/api/auth/info")
	}
	response := httpx.Route(func(w http.ResponseWriter, r *http.Request) error {
		body, err := io.ReadAll(io.LimitReader(r.Body, 4096))
		if err != nil {
			return err
		}
		return httpx.WriteJSON(w, http.StatusOK, map[string]string{
			"path": r.URL.Path, "query": r.URL.RawQuery,
			"uri":    r.RequestURI,
			"method": r.Method, "body": string(body),
			"proto": r.Header.Get("X-Forwarded-Proto"),
		})
	})
	mux := http.NewServeMux()
	mux.Handle("GET /api/auth/info", response)
	mux.Handle("GET /api/private", response)
	mux.Handle("POST /api/private", response)
	mux.Handle("POST /api/activity/profile", response)
	mux.Handle("GET /auth/login", httpx.Route(func(w http.ResponseWriter, r *http.Request) error {
		return httpx.Redirect(w, http.StatusFound, prefix+"/auth/callback?"+r.URL.RawQuery)
	}))
	handler := dashahttp.StripBasePath(prefix, httpx.NewHandler(mux, httpx.WriteError, nil,
		public(auth.NewAuthMiddleware(cfg, nil, nil, nil, zap.NewNop())),
		public(auth.NewCasbinMiddleware(cfg, enforcer, zap.NewNop())),
	))
	server := &http.Server{ //nolint:exhaustruct
		Addr: ":8000", Handler: handler, ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second, IdleTimeout: 30 * time.Second,
	}
	log.Fatal(server.ListenAndServe())
}
