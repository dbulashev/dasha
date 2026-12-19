package http

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"time"

	"go.uber.org/zap"

	"github.com/dbulashev/dasha/gen/serverhttp"
	"github.com/dbulashev/dasha/internal/auth"
	"github.com/dbulashev/dasha/internal/config"
	httplogger "github.com/dbulashev/dasha/internal/http/logger"
	"github.com/dbulashev/dasha/internal/httpx"
	"github.com/dbulashev/dasha/internal/repository"
)

type API struct {
	// Mux takes routes registered after New (the BFF ones); the middleware
	// chain of New covers them too.
	Mux    *http.ServeMux
	Logger *zap.Logger

	handler http.Handler
	server  *http.Server
	port    int
}

type serveOptions struct {
	port                                                      int
	readTimeout, readHeaderTimeout, writeTimeout, idleTimeout time.Duration
	readiness                                                 Readiness
}

type ServeOptFunc func(opt *serveOptions)

func WithPort(port int) ServeOptFunc {
	return func(opt *serveOptions) {
		opt.port = port
	}
}

func WithTimeouts(c config.HTTPServerConfig) ServeOptFunc {
	return func(opt *serveOptions) {
		opt.readTimeout = c.ReadTimeout
		opt.readHeaderTimeout = c.ReadHeaderTimeout
		opt.writeTimeout = c.WriteTimeout
		opt.idleTimeout = c.IdleTimeout
	}
}

const defaultPort = config.APIPort

func New(
	si serverhttp.StrictServerInterface,
	requireHTTPSMW httpx.Middleware,
	rateLimitMW httpx.Middleware,
	logsRateLimitMW httpx.Middleware,
	authMW httpx.Middleware,
	casbinMW httpx.Middleware,
	piiGate *auth.PIICatalogGate,
	logger *zap.Logger,
	optionalFn ...ServeOptFunc,
) *API {
	// Route errors go up the middleware chain to errorHandler rather than
	// being written on the spot: PIICatalogGate.WrapAuth inspects them.
	ssi := serverhttp.NewStrictHandlerWithOptions(si, nil, serverhttp.StrictHTTPServerOptions{
		RequestErrorHandlerFunc:  badRequest,
		ResponseErrorHandlerFunc: httpx.Fail,
	})

	mux := http.NewServeMux()
	serverhttp.HandlerWithOptions(ssi, serverhttp.StdHTTPServerOptions{ //nolint:exhaustruct
		BaseRouter:       mux,
		ErrorHandlerFunc: badRequest,
	})

	skipPublic := func(mw httpx.Middleware) httpx.Middleware {
		return auth.SkipAuth(
			auth.SkipAuthPrefix(mw, "/auth/"),
			"/api/auth/info",
		)
	}

	opts := serveOptions{
		port:              defaultPort,
		readTimeout:       config.DefaultHTTPServerReadTimeout,
		readHeaderTimeout: config.DefaultHTTPServerReadHeaderTimeout,
		writeTimeout:      config.DefaultHTTPServerWriteTimeout,
		idleTimeout:       config.DefaultHTTPServerIdleTimeout,
		readiness:         nil,
	}

	for _, f := range optionalFn {
		f(&opts)
	}

	handler := probes(opts.readiness, countInFlight(httpx.NewHandler(mux, errorHandler(logger), observeRequest,
		piiGate.WrapCheck(httpx.CrossOrigin()),
		piiGate.WrapCheck(httpx.RequireJSON),
		extendDeadlines(activityProfilePath, profileWriteTimeout, logger),
		requireHTTPSMW,
		skipPublic(piiGate.WrapAuth(authMW)),
		// Before the rate limiters and casbin: their early exits (429, 403) are
		// still audited and answered with no-store.
		piiGate.Middleware,
		rateLimitMW,
		logsRateLimitMW,
		skipPublic(casbinMW),
	)))

	api := &API{Mux: mux, Logger: logger, handler: handler, server: nil, port: opts.port}

	api.server = &http.Server{ //nolint:exhaustruct
		Addr:              fmt.Sprintf(":%d", opts.port),
		Handler:           api,
		ReadTimeout:       opts.readTimeout,
		ReadHeaderTimeout: opts.readHeaderTimeout,
		WriteTimeout:      opts.writeTimeout,
		IdleTimeout:       opts.idleTimeout,
		ErrorLog:          log.New(httplogger.NewZap(logger), "", 0),
	}

	return api
}

func (api *API) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	api.handler.ServeHTTP(w, r)
}

func (api *API) Serve() error {
	api.Logger.Info("starting HTTP server", zap.Int("port", api.port))

	if err := api.server.ListenAndServe(); err != nil {
		return fmt.Errorf("error while start HTTP server | %w", err)
	}

	return nil
}

func (api *API) Shutdown(ctx context.Context) error {
	if err := api.server.Shutdown(ctx); err != nil {
		return fmt.Errorf("shutdown HTTP server | %w", err)
	}

	return nil
}

func (api *API) Close() error {
	if err := api.server.Close(); err != nil {
		return fmt.Errorf("close HTTP server | %w", err)
	}

	return nil
}

// badRequest answers malformed parameters and bodies.
func badRequest(w http.ResponseWriter, r *http.Request, err error) {
	httpx.Fail(w, r, httpx.NewError(http.StatusBadRequest, err.Error()).WithInternal(err))
}

func errorHandler(logger *zap.Logger) httpx.ErrorHandler {
	return func(w http.ResponseWriter, r *http.Request, err error) {
		if writePIIError(w, r, err, logger) {
			return
		}

		if dbErr := mapDatabaseError(err); dbErr != nil {
			if httpx.Committed(w) {
				return
			}

			fields := []zap.Field{
				zap.Int("status", dbErr.code),
				zap.String("method", r.Method),
				zap.String("path", r.URL.Path),
				zap.Error(err),
			}
			if dbErr.reason != "" {
				fields = append(fields, zap.String("reason", string(dbErr.reason)))
			}

			logger.Warn("request did not complete", fields...)

			// The cause carries the failing SQL: it belongs in the log above,
			// not in the answer.
			if respErr := dbErr.write(w, r); respErr != nil {
				logger.Error("failed to write database error response", zap.Error(respErr))
			}

			return
		}

		// A cancelled request context means the client disconnected — nobody
		// will receive the response, so don't log it as a server error.
		if !httpx.Committed(w) && !errors.Is(err, context.Canceled) {
			if code, _ := httpx.StatusOf(err); code >= http.StatusInternalServerError {
				logger.Error("internal server error",
					zap.Int("status", code),
					zap.String("method", r.Method),
					zap.String("path", r.URL.Path),
					zap.String("route", httpx.Pattern(r)),
					zap.Error(err),
				)
			}
		}

		httpx.WriteError(w, r, err)
	}
}

const (
	// Every handler shares this one, and not all of them talk to PostgreSQL —
	// so it names no table and no lock. A wait on a lock is a 423.
	msgQueryTimeout = "the request timed out: the database, or another service " +
		"it queries, did not answer in time"
	msgObjectLocked = "another transaction holds a lock that blocks reading this table " +
		"(running ALTER TABLE, VACUUM FULL, REINDEX, or a transaction left open); " +
		"lock_timeout cancelled the query instead of waiting"

	msgInstanceStartingUp = "the instance is starting up, shutting down or recovering " +
		"and does not accept connections yet; retry later"
	msgInstanceNoConnections = "the instance has no free connection slots (max_connections); " +
		"check the load and the connection pooler"
	msgInstanceNotResponding = "the instance does not answer connection attempts; " +
		"check that it is running and reachable over the network"
)

type dbFailure struct {
	code    int
	message string
	reason  serverhttp.InstanceUnavailableReason // "" unless 503
}

func (f *dbFailure) write(w http.ResponseWriter, r *http.Request) error {
	switch {
	case f.reason == "":
		return httpx.WriteMessage(w, r, f.code, f.message)
	case r.Method == http.MethodHead:
		w.WriteHeader(f.code)

		return nil
	default:
		return httpx.WriteJSON(w, f.code, serverhttp.InstanceUnavailableError{Message: f.message, Reason: f.reason})
	}
}

// Unavailability goes before the timeout: a connect that ran out of
// poolConnectTimeout carries DeadlineExceeded too.
func mapDatabaseError(err error) *dbFailure {
	if repository.IsLockTimeout(err) {
		return &dbFailure{code: http.StatusLocked, message: msgObjectLocked, reason: ""}
	}

	if u, ok := repository.InstanceUnavailable(err); ok {
		return instanceUnavailable(u)
	}

	if repository.IsTimeout(err) {
		return &dbFailure{code: http.StatusGatewayTimeout, message: msgQueryTimeout, reason: ""}
	}

	return nil
}

func instanceUnavailable(u repository.Unavailability) *dbFailure {
	f := &dbFailure{code: http.StatusServiceUnavailable, message: "", reason: ""}

	switch u {
	case repository.UnavailableStartingUp:
		f.message, f.reason = msgInstanceStartingUp, serverhttp.InstanceUnavailableStartingUp
	case repository.UnavailableNoConnections:
		f.message, f.reason = msgInstanceNoConnections, serverhttp.InstanceUnavailableTooManyConnections
	default: // UnavailableNotResponding, and a reason added without its own text
		f.message, f.reason = msgInstanceNotResponding, serverhttp.InstanceUnavailableNotResponding
	}

	return f
}

// extendDeadlines lets one long-polling route outlive the server-wide timeouts.
// The read deadline matters too: when it passes, net/http cancels the request context.
func extendDeadlines(path string, d time.Duration, logger *zap.Logger) httpx.Middleware {
	return func(next httpx.HandlerFunc) httpx.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) error {
			if r.URL.Path == path {
				rc := http.NewResponseController(w)
				deadline := time.Now().Add(d)

				if err := rc.SetReadDeadline(deadline); err != nil {
					logger.Warn("cannot extend read deadline", zap.String("path", path), zap.Error(err))
				}

				if err := rc.SetWriteDeadline(deadline); err != nil {
					logger.Warn("cannot extend write deadline", zap.String("path", path), zap.Error(err))
				}
			}

			return next(w, r)
		}
	}
}
