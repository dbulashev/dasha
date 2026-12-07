package auth

import (
	"errors"
	"net/http"
	"strings"

	"go.uber.org/zap"

	"github.com/dbulashev/dasha/internal/config"
	"github.com/dbulashev/dasha/internal/httpx"
	"github.com/dbulashev/dasha/internal/pkg/sanitize"
)

const PIICatalogPathPrefix = "/api/pii-catalog/"

// Query values are client-controlled; the log keeps a bounded prefix.
const piiAuditMaxValue = 256

// The operationIds of doc/swagger.yaml, which the audit log documents. The
// embedded spec of gen/serverhttp is no source: oapi-codegen rewrites them
// into Go names. TestPIIOperationsMatchSpec keeps this in sync.
var piiOperations = map[string]string{
	"/api/pii-catalog/status":  "getPiiCatalogStatus",
	"/api/pii-catalog/columns": "getPiiCatalogColumns",
}

type piiGateError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// PIICatalogGate admits to /api/pii-catalog/* only static tokens
// (auth.tokens) whose name is in the allowed list, and logs every access with
// audit=true. Role is not consulted: PATs and sessions are refused even for
// admin. With the feature disabled everyone is refused, whatever the list says.
type PIICatalogGate struct {
	enabled bool
	allowed map[string]struct{}
	logger  *zap.Logger
}

func NewPIICatalogGate(cfg config.PIICatalogConfig, logger *zap.Logger) *PIICatalogGate {
	set := make(map[string]struct{}, len(cfg.AllowedTokens))
	for _, name := range cfg.AllowedTokens {
		// "" is what piiTokenName returns for every non-token caller.
		if name != "" {
			set[name] = struct{}{}
		}
	}

	return &PIICatalogGate{enabled: cfg.Enabled, allowed: set, logger: logger}
}

// Middleware runs after authentication. In auth.mode none no user is ever set
// and everything is refused.
func (g *PIICatalogGate) Middleware(next httpx.HandlerFunc) httpx.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) error {
		if !isPIICatalogRequest(r) {
			return next(w, r)
		}

		w.Header().Set("Cache-Control", "no-store")

		user := GetUser(r)

		if !g.enabled {
			g.log(r, user, false)
			countRejection(reasonPIIGate)

			return httpx.WriteJSON(w, http.StatusForbidden, piiGateError{
				Code:    "forbidden",
				Message: "the PII catalog is disabled (pii_catalog.enabled is false)",
			})
		}

		if _, listed := g.allowed[piiTokenName(user)]; !listed {
			g.log(r, user, false)
			countRejection(reasonPIIGate)

			return httpx.WriteJSON(w, http.StatusForbidden, piiGateError{
				Code:    "forbidden",
				Message: "the PII catalog is open only to static tokens listed in pii_catalog.allowed_tokens",
			})
		}

		g.log(r, user, true)

		return next(w, r)
	}
}

// WrapAuth logs, as anonymous denials, the requests to the catalog that the
// authentication middleware itself rejects (no key, unknown key): those never
// reach Middleware.
func (g *PIICatalogGate) WrapAuth(authMW httpx.Middleware) httpx.Middleware {
	return g.auditRejections(authMW, func(err error) bool {
		he, ok := errors.AsType[*httpx.Error](err)

		return ok && he.Code == http.StatusUnauthorized
	})
}

// WrapCheck does the same for a check that runs before authentication
// (cross-origin, content type): any error it returns is a denial.
func (g *PIICatalogGate) WrapCheck(check httpx.Middleware) httpx.Middleware {
	return g.auditRejections(check, func(err error) bool { return err != nil })
}

func (g *PIICatalogGate) auditRejections(mw httpx.Middleware, denied func(error) bool) httpx.Middleware {
	return func(next httpx.HandlerFunc) httpx.HandlerFunc {
		wrapped := mw(next)

		return func(w http.ResponseWriter, r *http.Request) error {
			if !isPIICatalogRequest(r) {
				return wrapped(w, r)
			}

			passed := false
			err := mw(func(w http.ResponseWriter, r *http.Request) error {
				passed = true

				return next(w, r)
			})(w, r)

			if !passed && denied(err) {
				w.Header().Set("Cache-Control", "no-store")
				g.log(r, nil, false)
			}

			return err
		}
	}
}

// Both the route template and the raw path: an unmatched path under the prefix
// has no template but must still be refused and logged like the rest.
func isPIICatalogRequest(r *http.Request) bool {
	return strings.HasPrefix(httpx.Pattern(r), PIICatalogPathPrefix) ||
		strings.HasPrefix(r.URL.Path, PIICatalogPathPrefix)
}

// Empty unless the caller is a static config token: a PAT or an OIDC subject
// could share a name with an allowed token.
func piiTokenName(user *UserContext) string {
	if user == nil || user.AuthMethod != MethodToken || user.Name == "" {
		return ""
	}

	return user.Name
}

func (g *PIICatalogGate) log(r *http.Request, user *UserContext, allowed bool) {
	operation := piiOperations[httpx.Pattern(r)]
	if operation == "" {
		operation = auditText(r.URL.Path)
	}

	query := r.URL.Query()

	principal, method := "", "none"
	if user != nil {
		principal, method = user.Name, string(user.AuthMethod)
	}

	decision, write := "denied", g.logger.Warn
	if allowed {
		decision, write = "allowed", g.logger.Info
	}

	write("pii_catalog access",
		zap.Bool("audit", true),
		zap.String("decision", decision),
		zap.String("principal", principal),
		zap.String("auth_method", method),
		zap.String("operation", operation),
		zap.String("cluster_name", auditText(query.Get("cluster_name"))),
		zap.String("database", auditText(query.Get("database"))),
		zap.String("remote_ip", httpx.ClientIP(r)),
	)
}

func auditText(s string) string {
	return sanitize.TruncateUTF8(s, piiAuditMaxValue)
}
