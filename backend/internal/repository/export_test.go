//go:build integration

package repository

import (
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"
)

// Injects a pre-connected pool, bypassing ensurePool/config.Clusters.
func NewTestPgxPool(pool *pgxpool.Pool, logger *zap.Logger) *PgxPool {
	return &PgxPool{
		pools:  PgxPools{},
		logger: logger,
	}
}
