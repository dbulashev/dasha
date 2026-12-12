package auth

import (
	"crypto/subtle"
	"net/http"
	"slices"
	"strings"

	"go.uber.org/zap"

	"github.com/dbulashev/dasha/internal/config"
	"github.com/dbulashev/dasha/internal/httpx"
)

func NewAuthMiddleware(
	cfg config.AuthConfig,
	provider *OIDCProvider,
	sm *SessionManager,
	resolver PATResolver,
	logger *zap.Logger,
) httpx.Middleware {
	switch cfg.Mode {
	case config.AuthModeToken:
		return tokenMiddleware(cfg.Tokens, resolver, logger)
	case config.AuthModeOIDC:
		return oidcMiddleware(cfg.Tokens, provider, sm, resolver, logger)
	default:
		return noopMiddleware()
	}
}

// resolveAPIKey authenticates the X-API-Key header: static config tokens first
// (constant-time), then a personal access token via the resolver. Returns nil
// when the header is absent or matches nothing.
func resolveAPIKey(r *http.Request, tokens []config.AuthToken, resolver PATResolver, logger *zap.Logger) *UserContext {
	apiKey := r.Header.Get("X-API-Key")
	if apiKey == "" {
		return nil
	}

	if user := validateToken(tokens, apiKey); user != nil {
		logger.Debug("authenticated via API key", zap.String("token_name", user.Name))

		return user
	}

	if resolver != nil {
		if user, ok := resolver.ResolveToken(r.Context(), apiKey); ok {
			logger.Debug("authenticated via personal access token", zap.String("subject", user.Name))

			return user
		}
	}

	return nil
}

func noopMiddleware() httpx.Middleware {
	return func(next httpx.HandlerFunc) httpx.HandlerFunc {
		return next
	}
}

func requireHTTPSMiddleware(enabled bool) httpx.Middleware {
	if !enabled {
		return noopMiddleware()
	}

	return func(next httpx.HandlerFunc) httpx.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) error {
			if !isSecureRequest(r) {
				countRejection(reasonHTTPSRequired)

				return errHTTPSRequired
			}

			return next(w, r)
		}
	}
}

func tokenMiddleware(tokens []config.AuthToken, resolver PATResolver, logger *zap.Logger) httpx.Middleware {
	return func(next httpx.HandlerFunc) httpx.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) error {
			user := resolveAPIKey(r, tokens, resolver, logger)
			if user == nil {
				countRejection(reasonUnauthenticated)

				return errUnauthorized
			}

			return next(w, SetUser(r, user))
		}
	}
}

func oidcMiddleware(
	tokens []config.AuthToken,
	provider *OIDCProvider,
	sm *SessionManager,
	resolver PATResolver,
	logger *zap.Logger,
) httpx.Middleware {
	return func(next httpx.HandlerFunc) httpx.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) error {
			if r.Header.Get("X-API-Key") != "" {
				user := resolveAPIKey(r, tokens, resolver, logger)
				if user == nil {
					countRejection(reasonUnauthenticated)

					return errUnauthorized
				}

				return next(w, SetUser(r, user))
			}

			if provider == nil || sm == nil {
				return errOIDCUnavailable
			}

			user, err := sm.ValidateAndRefresh(w, r, provider)
			if err != nil {
				countRejection(reasonUnauthenticated)

				if isAPIRequest(r) {
					return errUnauthorized
				}

				return httpx.Redirect(w, http.StatusFound, sm.basePath+"/auth/login")
			}

			logger.Debug("authenticated via OIDC session", zap.String("user", user.Name))

			return next(w, SetUser(r, user))
		}
	}
}

func validateToken(tokens []config.AuthToken, apiKey string) *UserContext {
	for i := range tokens {
		if tokens[i].Token != "" && subtle.ConstantTimeCompare([]byte(apiKey), []byte(tokens[i].Token)) == 1 {
			return &UserContext{
				Name:       tokens[i].Name,
				Role:       tokens[i].Role,
				AuthMethod: MethodToken,
			}
		}
	}

	return nil
}

func isAPIRequest(r *http.Request) bool {
	return strings.HasPrefix(r.URL.Path, "/api/")
}

func SkipAuth(mw httpx.Middleware, paths ...string) httpx.Middleware {
	return func(next httpx.HandlerFunc) httpx.HandlerFunc {
		wrapped := mw(next)

		return func(w http.ResponseWriter, r *http.Request) error {
			if slices.Contains(paths, r.URL.Path) {
				return next(w, r)
			}

			return wrapped(w, r)
		}
	}
}

func SkipAuthPrefix(mw httpx.Middleware, prefixes ...string) httpx.Middleware {
	return func(next httpx.HandlerFunc) httpx.HandlerFunc {
		wrapped := mw(next)

		return func(w http.ResponseWriter, r *http.Request) error {
			path := r.URL.Path
			for _, prefix := range prefixes {
				if strings.HasPrefix(path, prefix) {
					return next(w, r)
				}
			}

			return wrapped(w, r)
		}
	}
}
