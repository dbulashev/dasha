package storage

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/dbulashev/dasha/internal/pat"
)

// ExpiresAt is nil for a token that never expires; callers use it to bound caching.
type APITokenIdentity struct {
	Subject   string
	Role      string
	ExpiresAt *time.Time
}

func (s *Storage) CreateAPIToken(
	ctx context.Context,
	hash []byte,
	prefix, name, subject, role string,
	expiresAt *time.Time,
) (string, error) {
	var id string

	err := s.pool.QueryRow(ctx, `
		INSERT INTO api_tokens (token_hash, token_prefix, name, subject, role, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6)
		RETURNING id::text`,
		hash, prefix, name, subject, role, expiresAt,
	).Scan(&id)
	if err != nil {
		return "", fmt.Errorf("storage: create api token: %w", err)
	}

	return id, nil
}

// Idleness is measured from last use, or from creation for a never-used token.
const IdleRevokeDays = 90

// The idle check is repeated here because the RevokeIdleAPITokens sweep is
// periodic: between passes an idle token would still authenticate.
func (s *Storage) ResolveAPIToken(ctx context.Context, hash []byte) (*APITokenIdentity, bool, error) {
	var idn APITokenIdentity

	err := s.pool.QueryRow(ctx, `
		SELECT subject, role, expires_at
		FROM api_tokens
		WHERE token_hash = $1
		  AND revoked_at IS NULL
		  AND (expires_at IS NULL OR expires_at > now())
		  AND coalesce(last_used_at, created_at) > now() - make_interval(days => $2)`,
		hash, IdleRevokeDays,
	).Scan(&idn.Subject, &idn.Role, &idn.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}

	if err != nil {
		return nil, false, fmt.Errorf("storage: resolve api token: %w", err)
	}

	return &idn, true, nil
}

// Best-effort: callers ignore the error, auth must not fail on an audit stamp.
func (s *Storage) TouchAPIToken(ctx context.Context, hash []byte) error {
	_, err := s.pool.Exec(ctx,
		`UPDATE api_tokens SET last_used_at = now() WHERE token_hash = $1`, hash)
	if err != nil {
		return fmt.Errorf("storage: touch api token: %w", err)
	}

	return nil
}

func (s *Storage) ListAPITokens(ctx context.Context, subject string, includeRevoked bool) ([]pat.Token, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id::text, token_prefix, name, role, created_at, last_used_at, expires_at, revoked_at
		FROM api_tokens
		WHERE subject = $1 AND ($2 OR revoked_at IS NULL)
		ORDER BY created_at DESC`,
		subject, includeRevoked,
	)
	if err != nil {
		return nil, fmt.Errorf("storage: list api tokens: %w", err)
	}
	defer rows.Close()

	out := make([]pat.Token, 0, 8)

	for rows.Next() {
		var t pat.Token
		if err := rows.Scan(
			&t.ID, &t.Prefix, &t.Name, &t.Role,
			&t.CreatedAt, &t.LastUsedAt, &t.ExpiresAt, &t.RevokedAt,
		); err != nil {
			return nil, fmt.Errorf("storage: scan api token: %w", err)
		}

		out = append(out, t)
	}

	return out, rows.Err()
}

// found=false when the subject has no matching active token.
func (s *Storage) RevokeAPIToken(ctx context.Context, subject, id string) (bool, error) {
	tag, err := s.pool.Exec(ctx, `
		UPDATE api_tokens SET revoked_at = now()
		WHERE id::text = $1 AND subject = $2 AND revoked_at IS NULL`,
		id, subject,
	)
	if err != nil {
		return false, fmt.Errorf("storage: revoke api token: %w", err)
	}

	return tag.RowsAffected() > 0, nil
}

// Callers must gate this on an admin role.
func (s *Storage) ListAllAPITokens(ctx context.Context, includeRevoked bool) ([]pat.AdminToken, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT id::text, token_prefix, name, role, created_at, last_used_at, expires_at, revoked_at, subject
		FROM api_tokens
		WHERE $1 OR revoked_at IS NULL
		ORDER BY created_at DESC`,
		includeRevoked,
	)
	if err != nil {
		return nil, fmt.Errorf("storage: list all api tokens: %w", err)
	}
	defer rows.Close()

	out := make([]pat.AdminToken, 0, 16)

	for rows.Next() {
		var t pat.AdminToken
		if err := rows.Scan(
			&t.ID, &t.Prefix, &t.Name, &t.Role,
			&t.CreatedAt, &t.LastUsedAt, &t.ExpiresAt, &t.RevokedAt, &t.Subject,
		); err != nil {
			return nil, fmt.Errorf("storage: scan admin api token: %w", err)
		}

		out = append(out, t)
	}

	return out, rows.Err()
}

// Idle tokens already fail to resolve; this records revoked_at so they stop
// looking live in lists. Safe to run from several replicas at once.
func (s *Storage) RevokeIdleAPITokens(ctx context.Context) (int64, error) {
	tag, err := s.pool.Exec(ctx, `
		UPDATE api_tokens SET revoked_at = now()
		WHERE revoked_at IS NULL
		  AND coalesce(last_used_at, created_at) <= now() - make_interval(days => $1)`,
		IdleRevokeDays,
	)
	if err != nil {
		return 0, fmt.Errorf("storage: revoke idle api tokens: %w", err)
	}

	return tag.RowsAffected(), nil
}

// No subject filter: callers must gate this on an admin role.
func (s *Storage) RevokeAPITokenByID(ctx context.Context, id string) (bool, error) {
	tag, err := s.pool.Exec(ctx, `
		UPDATE api_tokens SET revoked_at = now()
		WHERE id::text = $1 AND revoked_at IS NULL`,
		id,
	)
	if err != nil {
		return false, fmt.Errorf("storage: revoke api token by id: %w", err)
	}

	return tag.RowsAffected() > 0, nil
}
