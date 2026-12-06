package httpx

import (
	"context"
	"net/http"
	"strings"
)

type HandlerFunc func(w http.ResponseWriter, r *http.Request) error

type Middleware func(HandlerFunc) HandlerFunc

type ErrorHandler func(w http.ResponseWriter, r *http.Request, err error)

// Chain wraps h so that mws[0] runs first.
func Chain(h HandlerFunc, mws ...Middleware) HandlerFunc {
	for i := len(mws) - 1; i >= 0; i-- {
		h = mws[i](h)
	}

	return h
}

type requestState struct {
	pattern string
	err     error
}

type stateKey struct{}

func state(r *http.Request) *requestState {
	st, _ := r.Context().Value(stateKey{}).(*requestState)

	return st
}

// NewHandler runs mws around mux. The route pattern is resolved before the
// chain, so middleware sees it through Pattern. An error returned by the
// chain, or reported by a route through Fail, reaches onErr once, after the
// chain unwinds, so middleware can inspect it as it propagates. Unmatched
// routes become *Error 404 and 405.
func NewHandler(mux *http.ServeMux, onErr ErrorHandler, mws ...Middleware) http.Handler {
	h := Chain(func(w http.ResponseWriter, r *http.Request) error {
		st := state(r)

		if st.pattern != "" {
			mux.ServeHTTP(w, r)

			return st.err
		}

		uw := &unmatchedWriter{ResponseWriter: w, code: 0}
		mux.ServeHTTP(uw, r)

		if uw.code != 0 {
			return NewError(uw.code, http.StatusText(uw.code))
		}

		return st.err
	}, mws...)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, pattern := mux.Handler(r)
		st := &requestState{pattern: stripMethod(pattern), err: nil}
		rw := &responseWriter{ResponseWriter: w, committed: false}
		r = r.WithContext(context.WithValue(r.Context(), stateKey{}, st))

		if err := h(rw, r); err != nil {
			onErr(rw, r, err)
		}
	})
}

// Route adapts h for registration on the mux behind NewHandler.
func Route(h HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := h(w, r); err != nil {
			Fail(w, r, err)
		}
	})
}

// Fail hands err of a route to the error handler of NewHandler. Outside
// NewHandler it is written with WriteError at once.
func Fail(w http.ResponseWriter, r *http.Request, err error) {
	if st := state(r); st != nil {
		st.err = err

		return
	}

	WriteError(w, r, err)
}

// Pattern is the route pattern matched by the request, without the method:
// "/api/logs/scans/{scan_id}". Empty for an unmatched route.
func Pattern(r *http.Request) string {
	if st := state(r); st != nil {
		return st.pattern
	}

	return stripMethod(r.Pattern)
}

func stripMethod(pattern string) string {
	if i := strings.IndexByte(pattern, ' '); i >= 0 {
		return pattern[i+1:]
	}

	return pattern
}

// Committed reports whether the response has started. Only writers created
// by NewHandler, or wrapping one, are tracked.
func Committed(w http.ResponseWriter) bool {
	for {
		switch t := w.(type) {
		case *responseWriter:
			return t.committed
		case interface{ Unwrap() http.ResponseWriter }:
			w = t.Unwrap()
		default:
			return false
		}
	}
}

type responseWriter struct {
	http.ResponseWriter
	committed bool
}

func (w *responseWriter) WriteHeader(code int) {
	if code >= http.StatusOK || code == http.StatusSwitchingProtocols {
		w.committed = true
	}

	w.ResponseWriter.WriteHeader(code)
}

func (w *responseWriter) Write(b []byte) (int, error) {
	w.committed = true

	return w.ResponseWriter.Write(b) //nolint:wrapcheck
}

func (w *responseWriter) Flush() {
	w.committed = true

	_ = http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *responseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

// unmatchedWriter swallows the text/plain 404 and 405 of ServeMux so that
// they are answered by the error handler like any other error. The headers
// ServeMux sets (Allow) stay.
type unmatchedWriter struct {
	http.ResponseWriter
	code int
}

func (w *unmatchedWriter) WriteHeader(code int) {
	if code == http.StatusNotFound || code == http.StatusMethodNotAllowed {
		w.code = code

		return
	}

	w.ResponseWriter.WriteHeader(code)
}

func (w *unmatchedWriter) Write(b []byte) (int, error) {
	if w.code != 0 {
		return len(b), nil
	}

	return w.ResponseWriter.Write(b) //nolint:wrapcheck
}

func (w *unmatchedWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}
