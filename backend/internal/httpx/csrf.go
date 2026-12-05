package httpx

import (
	"mime"
	"net/http"
)

// CrossOrigin rejects unsafe requests sent by a browser from another origin,
// including a sibling subdomain, which SameSite=Lax cookies do not stop.
// Requests without Sec-Fetch-Site and Origin (PAT clients, curl) pass.
func CrossOrigin() Middleware {
	cop := http.NewCrossOriginProtection()

	return func(next HandlerFunc) HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) error {
			if err := cop.Check(r); err != nil {
				return NewError(http.StatusForbidden, "Cross-origin request rejected").WithInternal(err)
			}

			return next(w, r)
		}
	}
}

// RequireJSON answers 415 to a request body that is not application/json.
// A browser sends JSON to another origin only after a CORS preflight, which
// this API never grants, while a text/plain form needs none.
func RequireJSON(next HandlerFunc) HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) error {
		if r.ContentLength != 0 {
			mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
			if err != nil || mt != "application/json" {
				return NewError(http.StatusUnsupportedMediaType, http.StatusText(http.StatusUnsupportedMediaType))
			}
		}

		return next(w, r)
	}
}
