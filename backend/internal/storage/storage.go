package storage

import (
	"context"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"github.com/dbulashev/dasha/internal/config"
)

const connectTimeout = 5 * time.Second

type Storage struct {
	pool *pgxpool.Pool
	// Used only for DDL (partition creation, migrations); aliases pool without a
	// dedicated migration role.
	ddlPool *pgxpool.Pool
	logger  *zap.Logger

	apiTokensReady atomic.Bool
}

// nil, nil when storage is not configured.
func New(ctx context.Context, cfg config.StorageConfig, logger *zap.Logger) (*Storage, error) {
	if !cfg.Enabled() {
		return nil, nil //nolint:nilnil
	}

	connCtx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()

	pool, err := connect(connCtx, cfg.DSN)
	if err != nil {
		return nil, fmt.Errorf("storage: connect: %w", err)
	}

	if err := pool.Ping(connCtx); err != nil {
		pool.Close()

		return nil, fmt.Errorf("storage: ping: %w", err)
	}

	ddlPool := pool

	if cfg.DSNMigration != "" {
		dp, err := connect(connCtx, cfg.DSNMigration)
		if err != nil {
			pool.Close()

			return nil, fmt.Errorf("storage: connect migration: %w", err)
		}

		if err := dp.Ping(connCtx); err != nil {
			dp.Close()
			pool.Close()

			return nil, fmt.Errorf("storage: ping migration: %w", err)
		}

		ddlPool = dp
	}

	storagePool.pool.Store(pool)

	logger.Info("snapshot storage connected")

	return &Storage{pool: pool, ddlPool: ddlPool, logger: logger}, nil
}

// Latches once true (the table is never dropped), so it hits the DB only while
// the table is missing; cheap enough for the per-page GetAuthInfo call.
func (s *Storage) APITokensReady(ctx context.Context) bool {
	ready, err := s.CheckAPITokens(ctx)
	if err != nil && s != nil && s.logger != nil {
		s.logger.Debug("api_tokens readiness check failed", zap.Error(err))
	}

	return ready
}

func (s *Storage) CheckAPITokens(ctx context.Context) (bool, error) {
	if s == nil {
		return false, nil
	}

	if s.apiTokensReady.Load() {
		return true, nil
	}

	var exists bool
	if err := s.pool.QueryRow(ctx, `SELECT to_regclass('api_tokens') IS NOT NULL`).Scan(&exists); err != nil {
		return false, fmt.Errorf("storage: check api_tokens: %w", err)
	}

	if exists {
		s.apiTokensReady.Store(true)
	}

	return exists, nil
}

func (s *Storage) Close() {
	if s == nil {
		return
	}

	if s.ddlPool != nil && s.ddlPool != s.pool {
		s.ddlPool.Close()
	}

	if s.pool != nil {
		storagePool.pool.CompareAndSwap(s.pool, nil)
		s.pool.Close()
	}
}
