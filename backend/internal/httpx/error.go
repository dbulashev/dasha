// Package httpx adapts error-returning handlers and middleware to net/http.
package httpx

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
)

// Error is an error with an HTTP status. Message goes to the client as
// {"message": ...}; Internal only to the log.
type Error struct {
	Code     int
	Message  string
	Internal error
}

func NewError(code int, message string) *Error {
	return &Error{Code: code, Message: message, Internal: nil}
}

func (e *Error) Error() string {
	if e.Internal == nil {
		return fmt.Sprintf("code=%d, message=%s", e.Code, e.Message)
	}

	return fmt.Sprintf("code=%d, message=%s, internal=%v", e.Code, e.Message, e.Internal)
}

func (e *Error) Unwrap() error {
	return e.Internal
}

// WithInternal returns a copy: the package-level errors are shared.
func (e *Error) WithInternal(err error) *Error {
	return &Error{Code: e.Code, Message: e.Message, Internal: err}
}

// StatusOf returns the status and client message of err: those of an *Error
// in its chain, else 500.
func StatusOf(err error) (int, string) {
	if he, ok := errors.AsType[*Error](err); ok {
		return he.Code, he.Message
	}

	return http.StatusInternalServerError, http.StatusText(http.StatusInternalServerError)
}

func WriteJSON(w http.ResponseWriter, code int, v any) error {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)

	if err := json.NewEncoder(w).Encode(v); err != nil {
		return fmt.Errorf("write json response | %w", err)
	}

	return nil
}

type messageBody struct {
	Message string `json:"message"`
}

// WriteMessage answers {"message": msg}; a HEAD request gets the status only.
func WriteMessage(w http.ResponseWriter, r *http.Request, code int, msg string) error {
	if r.Method == http.MethodHead {
		w.WriteHeader(code)

		return nil
	}

	return WriteJSON(w, code, messageBody{Message: msg})
}

// WriteError is the plain ErrorHandler: no logging, nothing written over a
// response already started.
func WriteError(w http.ResponseWriter, r *http.Request, err error) {
	if Committed(w) {
		return
	}

	code, msg := StatusOf(err)
	_ = WriteMessage(w, r, code, msg)
}

// Redirect answers like echo did: Location and status, no body.
func Redirect(w http.ResponseWriter, code int, url string) error {
	w.Header().Set("Location", url)
	w.WriteHeader(code)

	return nil
}
