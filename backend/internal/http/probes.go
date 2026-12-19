package http

import (
	"net/http"

	"github.com/dbulashev/dasha/internal/httpx"
)

const (
	livezPath  = "/livez"
	readyzPath = "/readyz"
)

type Readiness interface {
	Done() <-chan struct{}
	Pending() []string
}

func WithReadiness(r Readiness) ServeOptFunc {
	return func(opt *serveOptions) {
		opt.readiness = r
	}
}

type probeBody struct {
	Status  string   `json:"status"`
	Pending []string `json:"pending,omitempty"`
}

// Before httpx.NewHandler: kubelet has no credentials and speaks plain HTTP.
// base_path is already stripped.
func probes(r Readiness, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case livezPath:
			writeProbe(w, http.StatusOK, probeBody{Status: "ok", Pending: nil})
		case readyzPath:
			if pending := notReady(r); len(pending) > 0 {
				writeProbe(w, http.StatusServiceUnavailable, probeBody{Status: "starting", Pending: pending})

				return
			}

			writeProbe(w, http.StatusOK, probeBody{Status: "ready", Pending: nil})
		default:
			next.ServeHTTP(w, req)
		}
	})
}

// Pending may be empty while Done is still open: the last entry finished
// between the two calls.
func notReady(r Readiness) []string {
	if r == nil {
		return nil
	}

	select {
	case <-r.Done():
		return nil
	default:
		return r.Pending()
	}
}

func writeProbe(w http.ResponseWriter, code int, body probeBody) {
	w.Header().Set("Cache-Control", "no-store")
	// The prober has gone if the write fails; nothing to report.
	_ = httpx.WriteJSON(w, code, body)
}
