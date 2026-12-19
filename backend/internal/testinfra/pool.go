//go:build integration

package testinfra

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
)

// Set by TestMain in each test package.
var tc *TestContainer

func SetTestContainer(c *TestContainer) {
	tc = c
}

// Per-test copy of the fixture database, dropped on cleanup; safe for parallel tests.
func IsolatePool(t *testing.T) *pgxpool.Pool {
	t.Helper()

	return isolate(t, fixtureDBName)
}

// Required for tests that create the application schema: the fixture owns the
// users table, and CREATE TABLE IF NOT EXISTS would silently keep it.
func IsolateEmptyPool(t *testing.T) *pgxpool.Pool {
	t.Helper()

	return isolate(t, "template1")
}

func isolate(t *testing.T, template string) *pgxpool.Pool {
	t.Helper()
	require.NotNil(t, tc, "TestContainer not initialized — call SetTestContainer in TestMain")

	dbName := sanitizeDBName(t.Name())

	ctx := t.Context()

	_, err := tc.Admin.Exec(ctx, fmt.Sprintf(
		"CREATE DATABASE %s TEMPLATE %s", dbName, template))
	require.NoError(t, err, "create test database")

	dsn := strings.ReplaceAll(tc.AdminDSN, "/postgres?", fmt.Sprintf("/%s?", dbName))
	pool, err := poolConnect(ctx, dsn)
	require.NoError(t, err, "connect to test database")

	t.Cleanup(func() {
		pool.Close()

		cleanCtx := context.Background()

		_, _ = tc.Admin.Exec(cleanCtx, fmt.Sprintf(
			`SELECT pg_terminate_backend(pid) FROM pg_stat_activity
			 WHERE datname = '%s' AND pid <> pg_backend_pid()`, dbName))

		_, err := tc.Admin.Exec(cleanCtx, fmt.Sprintf("DROP DATABASE IF EXISTS %s", dbName))
		if err != nil {
			t.Logf("WARNING: failed to drop test database %s: %v", dbName, err)
		}
	})

	return pool
}

func sanitizeDBName(testName string) string {
	var b strings.Builder
	b.WriteString("test_")
	for _, r := range strings.ToLower(testName) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteRune('_')
		}
	}

	name := b.String()
	// PostgreSQL identifier limit is 63 bytes
	if len(name) > 63 {
		name = name[:63]
	}
	return name
}
