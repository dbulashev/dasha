package http

import (
	"net/http"
	"strings"
)

// WithBasePath strips the external URL prefix before routing and authentication.
func (api *API) WithBasePath(basePath string) {
	api.handler = StripBasePath(basePath, api.handler)
}

// StripBasePath must wrap httpx.NewHandler from outside: the route pattern is
// looked up by the path without the prefix.
func StripBasePath(basePath string, next http.Handler) http.Handler {
	if basePath == "" {
		return next
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u := r.URL
		if strings.HasPrefix(u.Path, basePath+"/") {
			u.Path = strings.TrimPrefix(u.Path, basePath)
			if u.RawPath != "" {
				u.RawPath = strings.TrimPrefix(u.RawPath, basePath)
			}
		}

		next.ServeHTTP(w, r)
	})
}
