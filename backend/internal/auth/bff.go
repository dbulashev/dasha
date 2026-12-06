package auth

import (
	"context"
	_ "embed"
	"html/template"
	"net/http"
	"time"

	"go.uber.org/zap"

	"github.com/dbulashev/dasha/internal/httpx"
)

//go:embed oidc_unavailable.html
var oidcUnavailableHTMLRaw string

var oidcUnavailableTmpl = template.Must(template.New("oidc_unavailable").Parse(oidcUnavailableHTMLRaw))

const defaultOIDCUnavailableMessage = "Single Sign-On is misconfigured. Please contact your administrator."

// loginRecordTimeout bounds the sign-in audit write. The session is already
// established when it runs, so a stalled storage backend (exhausted pool, hung
// connection) must not hold up the user's redirect for an audit row we are
// willing to lose anyway.
const loginRecordTimeout = 2 * time.Second

// RegisterBFFRoutes registers the routes on mux; their errors are answered by
// the error handler of httpx.NewHandler around it.
func RegisterBFFRoutes(mux *http.ServeMux, provider *OIDCProvider, sm *SessionManager, rec LoginRecorder, logger *zap.Logger) {
	basePath := ""
	if sm != nil {
		basePath = sm.basePath
	}
	mux.Handle("GET /auth/login", httpx.Route(loginHandler(provider, sm, logger, basePath)))
	mux.Handle("GET /auth/callback", httpx.Route(callbackHandler(provider, sm, rec, logger, basePath)))
	mux.Handle("POST /auth/logout", httpx.Route(logoutHandler(sm, provider, logger)))
	mux.Handle("GET /auth/me", httpx.Route(meHandler(sm, provider)))
}

const contentTypeHTML = "text/html; charset=UTF-8"

// renderOIDCUnavailable renders the apology page with an optional retry link.
func renderOIDCUnavailable(w http.ResponseWriter, basePath string, status int, message string, showRetry bool) error {
	if message == "" {
		message = defaultOIDCUnavailableMessage
	}

	w.Header().Set("Content-Type", contentTypeHTML)
	w.WriteHeader(status)

	return oidcUnavailableTmpl.Execute(w, map[string]any{
		"Title":     "Authentication is unavailable",
		"Message":   message,
		"ShowRetry": showRetry,
		"LogoURL":   basePath + "/dasha-appology.png",
		"LoginURL":  basePath + "/auth/login",
	})
}

func renderAccessDenied(w http.ResponseWriter, basePath string) error {
	w.Header().Set("Content-Type", contentTypeHTML)
	w.WriteHeader(http.StatusForbidden)

	return oidcUnavailableTmpl.Execute(w, map[string]any{
		"Title":     "Access denied",
		"Message":   "Your account is not in any group that grants access to Dasha. Please contact your administrator.",
		"ShowRetry": false,
		"LogoURL":   basePath + "/dasha-appology.png",
	})
}

func loginHandler(provider *OIDCProvider, sm *SessionManager, logger *zap.Logger, basePath string) httpx.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) error {
		if sm == nil || provider == nil || !provider.Ready() {
			logger.Warn("SSO login requested but OIDC provider is not ready (discovery pending or failed)")
			return renderOIDCUnavailable(w, basePath, http.StatusServiceUnavailable, "Single Sign-On is starting up or the identity provider is unreachable. Please try again shortly.", true)
		}

		state, err := sm.SetStateCookie(w, r)
		if err != nil {
			logger.Error("failed to generate state", zap.Error(err))
			return renderOIDCUnavailable(w, basePath, http.StatusInternalServerError, "Failed to start login: state cookie could not be generated.", true)
		}

		return httpx.Redirect(w, http.StatusFound, provider.AuthCodeURL(state))
	}
}

func callbackHandler(provider *OIDCProvider, sm *SessionManager, rec LoginRecorder, logger *zap.Logger, basePath string) httpx.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) error {
		if sm == nil || provider == nil || !provider.Ready() {
			logger.Warn("OIDC callback received but provider is not ready")
			return renderOIDCUnavailable(w, basePath, http.StatusServiceUnavailable, "", false)
		}

		if err := sm.ValidateStateCookie(w, r); err != nil {
			logger.Warn("invalid OAuth state, redirecting to login", zap.Error(err))
			return httpx.Redirect(w, http.StatusFound, sm.basePath+"/auth/login")
		}

		oauth2Token, err := sm.ExchangeCode(r, provider)
		if err != nil {
			logger.Error("token exchange failed", zap.Error(err))
			return renderOIDCUnavailable(w, basePath, http.StatusBadGateway, "Token exchange with the identity provider failed. Please try logging in again.", true)
		}

		rawIDToken, ok := oauth2Token.Extra("id_token").(string)
		if !ok {
			logger.Error("OIDC token response did not include id_token")
			return renderOIDCUnavailable(w, basePath, http.StatusBadGateway, "Identity provider response did not include an id_token.", true)
		}

		idToken, err := provider.VerifyIDToken(r.Context(), rawIDToken)
		if err != nil {
			logger.Error("ID token verification failed", zap.Error(err))
			return renderOIDCUnavailable(w, basePath, http.StatusUnauthorized, "Identity provider returned an invalid id_token.", true)
		}

		var claims map[string]any
		if err := idToken.Claims(&claims); err != nil {
			logger.Error("failed to parse claims", zap.Error(err))
			return renderOIDCUnavailable(w, basePath, http.StatusInternalServerError, "Failed to parse identity claims from the id_token.", true)
		}

		name, _ := claims["preferred_username"].(string)
		email, _ := claims["email"].(string)
		role, ok := provider.ExtractRole(claims)
		if !ok {
			logger.Warn("OIDC login denied: no role_mapping entry matches the user's claims",
				zap.String("user", name),
				zap.String("email", email),
			)

			if err := provider.RevokeRefreshToken(r.Context(), oauth2Token.RefreshToken); err != nil {
				logger.Warn("failed to revoke refresh token", zap.Error(err))
			}

			return renderAccessDenied(w, basePath)
		}

		if err := sm.SetSession(w, r, &SessionData{
			RefreshToken: oauth2Token.RefreshToken,
			IDToken:      rawIDToken,
			ExpiresAt:    oauth2Token.Expiry.Unix(),
			UserName:     name,
			UserEmail:    email,
			UserRole:     role,
		}); err != nil {
			logger.Error("failed to set session", zap.Error(err))
			return renderOIDCUnavailable(w, basePath, http.StatusInternalServerError, "Failed to create session after successful authentication.", true)
		}

		recordLogin(r.Context(), rec, email, name, role, logger)

		logger.Info("user authenticated via OIDC",
			zap.String("user", name),
			zap.String("role", role),
		)

		return httpx.Redirect(w, http.StatusFound, sm.basePath+"/")
	}
}

// recordLogin stamps the sign-in in the user audit table. The session is already
// established at this point, so a storage failure — including the write running
// past loginRecordTimeout — is logged and swallowed rather than turned into a
// failed login. Email keys the row (it is what api_tokens.subject stores); an IdP
// that issues no email claim gets no audit row rather than a row under a
// non-unique key that could collide with another principal.
func recordLogin(ctx context.Context, rec LoginRecorder, email, name, role string, logger *zap.Logger) {
	if rec == nil || email == "" {
		return
	}

	ctx, cancel := context.WithTimeout(ctx, loginRecordTimeout)
	defer cancel()

	if err := rec.RecordLogin(ctx, email, name, role); err != nil {
		logger.Warn("failed to record login", zap.String("user", name), zap.Error(err))
	}
}

func logoutHandler(sm *SessionManager, provider *OIDCProvider, logger *zap.Logger) httpx.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) error {
		session, err := sm.GetSession(r)
		if err != nil {
			return errNoActiveSession
		}

		sm.ClearSession(w, r)

		var logoutURL string

		if provider != nil {
			if err := provider.RevokeRefreshToken(r.Context(), session.RefreshToken); err != nil {
				logger.Warn("failed to revoke refresh token", zap.Error(err))
			}

			logoutURL = provider.LogoutURL(session.IDToken)
		}

		return httpx.WriteJSON(w, http.StatusOK, map[string]string{
			"status":     "ok",
			"logout_url": logoutURL,
		})
	}
}

func meHandler(sm *SessionManager, provider *OIDCProvider) httpx.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) error {
		if provider == nil {
			return errUnauthorized
		}

		user, err := sm.ValidateAndRefresh(w, r, provider)
		if err != nil {
			return errUnauthorized
		}

		return httpx.WriteJSON(w, http.StatusOK, map[string]string{
			"name":  user.Name,
			"email": user.Email,
			"role":  user.Role,
		})
	}
}
