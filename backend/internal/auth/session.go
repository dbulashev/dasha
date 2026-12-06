package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/gorilla/securecookie"
	"go.uber.org/zap"
	"golang.org/x/oauth2"

	"github.com/dbulashev/dasha/internal/config"
)

const (
	cookieName      = "dasha_session"
	defaultMaxAge   = 86400 // 24 hours
	cookieKeyLen    = 32
	minSecretLen    = 32
	stateCookieName = "oauth_state"
	stateMaxAge     = 300 // 5 minutes
	stateLen        = 32
)

type SessionData struct {
	RefreshToken string `json:"rt"`
	IDToken      string `json:"idt"`
	ExpiresAt    int64  `json:"exp"`
	UserName     string `json:"name"`
	UserEmail    string `json:"email"`
	UserRole     string `json:"role"`
}

type jsonSerializer struct{}

func (j jsonSerializer) Serialize(src any) ([]byte, error) {
	return json.Marshal(src) //nolint:wrapcheck
}

func (j jsonSerializer) Deserialize(src []byte, dst any) error {
	return json.Unmarshal(src, dst) //nolint:wrapcheck
}

type SessionManager struct {
	basePath string
	sc       *securecookie.SecureCookie
	maxAge   int
	logger   *zap.Logger
}

func NewSessionManager(cfg config.AuthConfig, basePath string, logger *zap.Logger) *SessionManager {
	maxAge := cfg.CookieMaxAge
	if maxAge == 0 {
		maxAge = defaultMaxAge
	}

	var hashKey, blockKey []byte

	if len(cfg.CookieSecret) >= minSecretLen {
		h1 := sha256.Sum256([]byte("hash:" + cfg.CookieSecret))
		h2 := sha256.Sum256([]byte("block:" + cfg.CookieSecret))
		hashKey = h1[:]
		blockKey = h2[:]
	} else {
		hashKey = securecookie.GenerateRandomKey(cookieKeyLen)
		blockKey = securecookie.GenerateRandomKey(cookieKeyLen)
	}

	sc := securecookie.New(hashKey, blockKey)
	sc.MaxAge(maxAge)
	sc.MaxLength(0) // disable internal limit; we handle size check in SetSession
	sc.SetSerializer(jsonSerializer{})

	return &SessionManager{sc: sc, maxAge: maxAge, logger: logger, basePath: basePath}
}

const maxCookieSize = 4000 // browsers silently drop cookies > 4096 bytes

func (sm *SessionManager) SetSession(w http.ResponseWriter, r *http.Request, data *SessionData) error {
	encoded, err := sm.sc.Encode(cookieName, data)
	if err != nil {
		return fmt.Errorf("encode session | %w", err)
	}

	if len(encoded) > maxCookieSize && data.IDToken != "" {
		data.IDToken = ""

		encoded, err = sm.sc.Encode(cookieName, data)
		if err != nil {
			return fmt.Errorf("encode session without id_token | %w", err)
		}
	}

	// G124: Secure is set dynamically via isSecureRequest
	http.SetCookie(w, &http.Cookie{ //gosec:disable G124, nolint:exhaustruct
		Name:     cookieName,
		Value:    encoded,
		Path:     sm.basePath + "/",
		MaxAge:   sm.maxAge,
		HttpOnly: true,
		Secure:   isSecureRequest(r),
		SameSite: http.SameSiteLaxMode,
	})

	return nil
}

func (sm *SessionManager) GetSession(r *http.Request) (*SessionData, error) {
	cookie, err := r.Cookie(cookieName)
	if err != nil {
		return nil, fmt.Errorf("read session cookie | %w", err)
	}

	var data SessionData

	err = sm.sc.Decode(cookieName, cookie.Value, &data)
	if err != nil {
		return nil, fmt.Errorf("decode session | %w", err)
	}

	return &data, nil
}

// G124: Secure is set dynamically via isSecureRequest
func (sm *SessionManager) ClearSession(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{ //gosec:disable G124, nolint:exhaustruct
		Name:     cookieName,
		Value:    "",
		Path:     sm.basePath + "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   isSecureRequest(r),
		SameSite: http.SameSiteLaxMode,
	})
}

func (sm *SessionManager) ValidateAndRefresh(
	w http.ResponseWriter, r *http.Request, provider *OIDCProvider,
) (*UserContext, error) {
	session, err := sm.GetSession(r)
	if err != nil {
		return nil, err
	}

	if time.Now().Unix() > session.ExpiresAt && session.RefreshToken != "" {
		tokenSource := provider.TokenSource(r.Context(), session.RefreshToken)
		if tokenSource == nil {
			sm.logger.Warn("session token refresh skipped: OIDC provider not ready; logging user out",
				zap.String("user", session.UserName))
			sm.ClearSession(w, r)

			return nil, fmt.Errorf("OIDC provider not ready for token refresh") //nolint:goerr113
		}

		newToken, err := tokenSource.Token()
		if err != nil {
			// Likely culprits: IdP briefly unreachable at expiry time, or a refresh
			// token already consumed by a concurrent request under Keycloak refresh-
			// token rotation. The error text tells them apart (network/timeout vs
			// invalid_grant).
			sm.logger.Warn("session token refresh failed; logging user out",
				zap.String("user", session.UserName), zap.Error(err))
			sm.ClearSession(w, r)

			return nil, fmt.Errorf("token refresh failed | %w", err)
		}

		if newToken.RefreshToken != "" {
			session.RefreshToken = newToken.RefreshToken
		}

		session.ExpiresAt = newToken.Expiry.Unix()

		roleChecked := false

		if rawID, ok := newToken.Extra("id_token").(string); ok {
			session.IDToken = rawID

			if idToken, err := provider.VerifyIDToken(r.Context(), rawID); err == nil {
				var claims map[string]any
				if err := idToken.Claims(&claims); err == nil {
					role, ok := provider.ExtractRole(claims)
					if !ok {
						sm.logger.Warn("OIDC role mapping no longer matches; logging user out",
							zap.String("user", session.UserName))
						sm.ClearSession(w, r)

						return nil, fmt.Errorf("no role_mapping entry matches the user's claims") //nolint:goerr113
					}

					session.UserRole = role
					roleChecked = true
				}
			}
		}

		if !roleChecked && provider.DenyUnmapped() {
			sm.logger.Warn("OIDC role could not be re-verified on token refresh; logging user out",
				zap.String("user", session.UserName))
			sm.ClearSession(w, r)

			return nil, fmt.Errorf("role claims unavailable after token refresh") //nolint:goerr113
		}

		if err := sm.SetSession(w, r, session); err != nil {
			return nil, fmt.Errorf("update session after refresh | %w", err)
		}
	}

	return &UserContext{
		Name:       session.UserName,
		Email:      session.UserEmail,
		Role:       session.UserRole,
		AuthMethod: MethodOIDC,
	}, nil
}

func (sm *SessionManager) SetStateCookie(w http.ResponseWriter, r *http.Request) (string, error) {
	state, err := generateRandomString(stateLen)
	if err != nil {
		return "", fmt.Errorf("generate state | %w", err)
	}

	// G124: Secure is set dynamically via isSecureRequest
	http.SetCookie(w, &http.Cookie{ //gosec:disable G124, nolint:exhaustruct
		Name:     stateCookieName,
		Value:    state,
		Path:     sm.basePath + "/",
		MaxAge:   stateMaxAge,
		HttpOnly: true,
		Secure:   isSecureRequest(r),
		SameSite: http.SameSiteLaxMode,
	})

	return state, nil
}

func (sm *SessionManager) ValidateStateCookie(w http.ResponseWriter, r *http.Request) error {
	cookie, err := r.Cookie(stateCookieName)
	if err != nil {
		return fmt.Errorf("missing state cookie | %w", err)
	}

	queryState := r.URL.Query().Get("state")
	if cookie.Value == "" || subtle.ConstantTimeCompare([]byte(cookie.Value), []byte(queryState)) != 1 {
		return fmt.Errorf("state mismatch") //nolint:goerr113
	}

	// G124: Secure is set dynamically via isSecureRequest
	http.SetCookie(w, &http.Cookie{ //gosec:disable G124, nolint:exhaustruct
		Name:     stateCookieName,
		Value:    "",
		Path:     sm.basePath + "/",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   isSecureRequest(r),
		SameSite: http.SameSiteLaxMode,
	})

	return nil
}

func (sm *SessionManager) ExchangeCode(r *http.Request, provider *OIDCProvider) (*oauth2.Token, error) {
	code := r.URL.Query().Get("code")
	if code == "" {
		return nil, fmt.Errorf("missing authorization code") //nolint:goerr113
	}

	token, err := provider.Exchange(r.Context(), code)
	if err != nil {
		return nil, fmt.Errorf("token exchange | %w", err)
	}

	return token, nil
}

func isSecureRequest(r *http.Request) bool {
	return requestScheme(r) == "https"
}

// requestScheme trusts the proxy headers in the order echo.Context.Scheme did.
func requestScheme(r *http.Request) string {
	if r.TLS != nil {
		return "https"
	}

	for _, h := range []string{"X-Forwarded-Proto", "X-Forwarded-Protocol"} {
		if v := r.Header.Get(h); v != "" {
			return v
		}
	}

	if r.Header.Get("X-Forwarded-Ssl") == "on" {
		return "https"
	}

	if v := r.Header.Get("X-Url-Scheme"); v != "" {
		return v
	}

	return "http"
}

func generateRandomString(nBytes int) (string, error) {
	b := make([]byte, nBytes)

	_, err := rand.Read(b)
	if err != nil {
		return "", fmt.Errorf("rand.Read | %w", err)
	}

	return hex.EncodeToString(b), nil
}
