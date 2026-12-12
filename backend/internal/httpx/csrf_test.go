package httpx

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestCrossOriginAndRequireJSON(t *testing.T) {
	t.Parallel()

	mux := http.NewServeMux()
	mux.Handle("POST /api/auth/tokens", Route(func(w http.ResponseWriter, _ *http.Request) error {
		w.WriteHeader(http.StatusCreated)

		return nil
	}))
	mux.Handle("GET /api/clusters", Route(func(w http.ResponseWriter, _ *http.Request) error {
		w.WriteHeader(http.StatusOK)

		return nil
	}))

	h := NewHandler(mux, WriteError, nil, CrossOrigin(), RequireJSON)

	for _, tc := range []struct {
		name, method, path, contentType, body string
		headers                               map[string]string
		code                                  int
	}{
		{
			name: "same-origin json", method: http.MethodPost, path: "/api/auth/tokens",
			contentType: "application/json; charset=utf-8", body: `{"name":"x"}`,
			headers: map[string]string{"Sec-Fetch-Site": "same-origin"}, code: http.StatusCreated,
		},
		{
			name: "pat client without fetch metadata", method: http.MethodPost, path: "/api/auth/tokens",
			contentType: "application/json", body: `{"name":"x"}`, code: http.StatusCreated,
		},
		{
			name: "text/plain form from sibling subdomain", method: http.MethodPost, path: "/api/auth/tokens",
			contentType: "text/plain", body: `{"name":"x","pad":"="}`,
			headers: map[string]string{"Sec-Fetch-Site": "same-site"}, code: http.StatusForbidden,
		},
		{
			name: "cross-site", method: http.MethodPost, path: "/api/auth/tokens",
			contentType: "application/json", body: `{}`,
			headers: map[string]string{"Sec-Fetch-Site": "cross-site"}, code: http.StatusForbidden,
		},
		{
			name: "foreign origin without fetch metadata", method: http.MethodPost, path: "/api/auth/tokens",
			contentType: "application/json", body: `{}`,
			headers: map[string]string{"Origin": "https://evil.example.com"}, code: http.StatusForbidden,
		},
		{
			name: "text/plain body", method: http.MethodPost, path: "/api/auth/tokens",
			contentType: "text/plain", body: `{"name":"x"}`, code: http.StatusUnsupportedMediaType,
		},
		{
			name: "no content type", method: http.MethodPost, path: "/api/auth/tokens",
			body: `{"name":"x"}`, code: http.StatusUnsupportedMediaType,
		},
		{
			name: "cross-site get", method: http.MethodGet, path: "/api/clusters",
			headers: map[string]string{"Sec-Fetch-Site": "cross-site"}, code: http.StatusOK,
		},
	} {
		var req *http.Request
		if tc.body == "" {
			req = httptest.NewRequest(tc.method, tc.path, nil)
		} else {
			req = httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		}

		if tc.contentType != "" {
			req.Header.Set("Content-Type", tc.contentType)
		}

		for k, v := range tc.headers {
			req.Header.Set(k, v)
		}

		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		assert.Equal(t, tc.code, rec.Code, tc.name)
	}
}
