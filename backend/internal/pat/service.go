// Package pat holds the policy for personal access tokens: who may mint them,
// with which role and for how long. Secret generation lives in internal/pkg/pat.
package pat

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/dbulashev/dasha/internal/config"
	patsecret "github.com/dbulashev/dasha/internal/pkg/pat"
)

// Matches the swagger max and keeps the day→duration conversion within int64.
const maxExpiresInDays = 3650

// The role is frozen on the token and survives the owner's demotion, so a bounded
// lifetime is the only thing that expires an admin token nobody revoked.
const maxAdminExpiresInDays = 30

// RevokedAt is set only when revoked tokens were asked for.
type Token struct {
	ID         string
	Name       string
	Prefix     string
	Role       string
	CreatedAt  time.Time
	LastUsedAt *time.Time
	ExpiresAt  *time.Time
	RevokedAt  *time.Time
}

type Store interface {
	CreateAPIToken(ctx context.Context, hash []byte, prefix, name, subject, role string, expiresAt *time.Time) (string, error)
	ListAPITokens(ctx context.Context, subject string, includeRevoked bool) ([]Token, error)
	RevokeAPIToken(ctx context.Context, subject, id string) (bool, error)
	// Whether the token table has been migrated.
	APITokensReady(ctx context.Context) bool
}

type Caller struct {
	OIDC  bool
	Email string
	Role  string
}

var (
	ErrForbidden = errors.New("pat: caller may not manage tokens")
	ErrInvalid   = errors.New("pat: invalid token request")
)

type MintRequest struct {
	Name          string
	Role          string // empty: viewer
	ExpiresInDays int    // 0: never expires
}

type Minted struct {
	Token

	Secret string
}

type Service struct {
	store   Store
	minRole string
	now     func() time.Time
}

// minRole is auth.pat_min_role. With a nil store nothing is listed or revoked
// and Mint fails.
func NewService(store Store, minRole string) *Service {
	return &Service{store: store, minRole: minRole, now: time.Now}
}

func (s *Service) Ready(ctx context.Context) bool {
	return s.store != nil && s.store.APITokensReady(ctx)
}

func (s *Service) Mint(ctx context.Context, c Caller, req MintRequest) (Minted, error) {
	subject, ok := c.subject()
	if !ok || !mintAllowed(s.minRole, c.Role) {
		return Minted{}, ErrForbidden
	}

	if req.Name == "" {
		return Minted{}, fmt.Errorf("%w: empty name", ErrInvalid)
	}

	role := req.Role
	if role == "" {
		role = config.RoleViewer
	}

	if !roleAllowed(c.Role, role) {
		return Minted{}, ErrForbidden
	}

	if req.ExpiresInDays < 0 || req.ExpiresInDays > maxExpiresInDays {
		return Minted{}, fmt.Errorf("%w: expires_in_days out of range", ErrInvalid)
	}

	if s.store == nil {
		return Minted{}, errors.New("pat: storage is not configured")
	}

	now := s.now().UTC()

	var expiresAt *time.Time
	if days := expiryDays(role, req.ExpiresInDays); days > 0 {
		t := now.Add(time.Duration(days) * 24 * time.Hour)
		expiresAt = &t
	}

	secret, hash, prefix, err := patsecret.Generate()
	if err != nil {
		return Minted{}, err
	}

	id, err := s.store.CreateAPIToken(ctx, hash, prefix, req.Name, subject, role, expiresAt)
	if err != nil {
		return Minted{}, err
	}

	return Minted{
		ID:        id,
		Name:      req.Name,
		Prefix:    prefix,
		Role:      role,
		CreatedAt: now,
		ExpiresAt: expiresAt,
		Secret:    secret,
	}, nil
}

// nil, nil for a caller that cannot own tokens.
func (s *Service) List(ctx context.Context, c Caller, includeRevoked bool) ([]Token, error) {
	subject, ok := c.subject()
	if !ok || s.store == nil {
		return nil, nil
	}

	return s.store.ListAPITokens(ctx, subject, includeRevoked)
}

// false, nil when the caller has no live token with this id or cannot own tokens.
func (s *Service) Revoke(ctx context.Context, c Caller, id string) (bool, error) {
	subject, ok := c.subject()
	if !ok || s.store == nil {
		return false, nil
	}

	return s.store.RevokeAPIToken(ctx, subject, id)
}

// ok=false for PATs and static config tokens: a leaked one must not mint tokens
// that outlive it. No fallback to the name: it is not unique.
func (c Caller) subject() (string, bool) {
	if !c.OIDC || c.Email == "" {
		return "", false
	}

	return c.Email, true
}

// An empty minRole (config not normalized) fails closed to admin-only.
func mintAllowed(minRole, callerRole string) bool {
	return minRole == config.RoleViewer || callerRole == config.RoleAdmin
}

// 0 means no expiry. Admin 0 is clamped too, otherwise omitting expires_in_days
// bypasses the cap.
func expiryDays(role string, requested int) int {
	if role != config.RoleAdmin {
		return requested
	}

	if requested == 0 || requested > maxAdminExpiresInDays {
		return maxAdminExpiresInDays
	}

	return requested
}

func roleAllowed(caller, requested string) bool {
	if requested != config.RoleViewer && requested != config.RoleAdmin {
		return false
	}

	if caller == config.RoleAdmin {
		return true
	}

	return requested == config.RoleViewer
}
