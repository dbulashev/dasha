//go:build integration

package testinfra

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
)

const fixtureDBName = "dasha_fixture"

// Call once in TestMain.
func (tc *TestContainer) Setup(ctx context.Context) error {
	_, err := tc.Admin.Exec(ctx, fmt.Sprintf("CREATE DATABASE %s", fixtureDBName))
	if err != nil {
		return fmt.Errorf("create fixture db: %w", err)
	}

	dsn := strings.ReplaceAll(tc.AdminDSN, "/postgres?", fmt.Sprintf("/%s?", fixtureDBName))
	pool, err := poolConnect(ctx, dsn)
	if err != nil {
		return fmt.Errorf("connect to fixture db: %w", err)
	}
	defer pool.Close()

	for i, stmt := range fixtureStatements() {
		_, err = pool.Exec(ctx, stmt)
		if err != nil {
			return fmt.Errorf("fixture statement %d: %w", i, err)
		}
	}

	if err := createInvalidIndex(ctx, pool); err != nil {
		// Non-fatal: may fail on some PG versions.
		fmt.Printf("WARNING: could not create invalid index: %v\n", err)
	}

	for _, table := range []string{"orders", "users", "events", "events_2025", "events_2026",
		"categories", "products", "shipments", "deadrows_test"} {
		_, err = pool.Exec(ctx, fmt.Sprintf("ANALYZE %s", table))
		if err != nil {
			return fmt.Errorf("analyze %s: %w", table, err)
		}
	}

	// So n_dead_tup is visible in maintenance/info.
	_, _ = pool.Exec(ctx, "VACUUM deadrows_test")

	if err := generateQueryStats(ctx, pool); err != nil {
		return fmt.Errorf("generate query stats: %w", err)
	}

	if err := warmupIOStats(ctx, pool); err != nil {
		return fmt.Errorf("warmup IO stats: %w", err)
	}

	// So pg_stat_user_tables has data.
	_, _ = pool.Exec(ctx, "SELECT pg_stat_force_next_flush()")

	return nil
}

func fixtureStatements() []string {
	return []string{
		`CREATE EXTENSION IF NOT EXISTS pg_stat_statements`,
		`CREATE EXTENSION IF NOT EXISTS pgstattuple`,

		// For FK tests.
		`CREATE TABLE users (
			id serial PRIMARY KEY,
			name text NOT NULL
		)`,
		`INSERT INTO users (name)
		 SELECT 'user_' || i FROM generate_series(1, 1000) i`,

		// Main table for index tests.
		`CREATE TABLE orders (
			id serial PRIMARY KEY,
			user_id integer NOT NULL REFERENCES users(id),
			status text NOT NULL DEFAULT 'new',
			tags integer[] DEFAULT '{}',
			amount numeric(10,2),
			created_at timestamptz DEFAULT now()
		)`,
		`INSERT INTO orders (user_id, status, tags, amount, created_at)
		 SELECT
			1 + (random()*999)::int,
			(ARRAY['new','processing','done','cancelled'])[1 + (random()*3)::int],
			ARRAY[(random()*100)::int, (random()*100)::int],
			(random()*10000)::numeric(10,2),
			now() - (random() * interval '365 days')
		 FROM generate_series(1, 20000)`,

		`CREATE INDEX idx_orders_user_id ON orders (user_id)`,
		`CREATE INDEX idx_orders_status ON orders (status)`,
		`CREATE INDEX idx_orders_created_at ON orders (created_at)`,
		`CREATE INDEX idx_orders_amount ON orders (amount)`,

		// For btree_on_array detection.
		`CREATE INDEX idx_orders_tags ON orders USING btree (tags)`,

		// For similar_1/2/3 detection.
		`CREATE UNIQUE INDEX idx_orders_user_id_unique ON orders (user_id, id)`,
		`CREATE INDEX idx_orders_user_id_status ON orders (user_id, status)`,

		// For tables/partitions tests.
		`CREATE TABLE events (
			id serial,
			event_date date NOT NULL,
			payload text
		) PARTITION BY RANGE (event_date)`,
		`CREATE TABLE events_2025 PARTITION OF events
			FOR VALUES FROM ('2025-01-01') TO ('2026-01-01')`,
		`CREATE TABLE events_2026 PARTITION OF events
			FOR VALUES FROM ('2026-01-01') TO ('2027-01-01')`,
		`INSERT INTO events (event_date, payload)
		 SELECT '2025-01-01'::date + (random()*700)::int, 'data_' || i
		 FROM generate_series(1, 5000) i`,

		// Seq and index scans for statistics.
		`SELECT count(*) FROM orders WHERE user_id = 1`,
		`SELECT count(*) FROM orders WHERE status = 'new'`,
		`SELECT count(*) FROM orders`,

		// bigint PK for the FK type mismatch test.
		`CREATE TABLE categories (
			id bigint PRIMARY KEY GENERATED ALWAYS AS IDENTITY,
			name text NOT NULL
		)`,
		`INSERT INTO categories (name) VALUES ('electronics'), ('books'), ('clothing')`,

		// Nullable FK for fks/possible_nulls, int → bigint FK for fks/type_mismatch.
		`CREATE TABLE products (
			id serial PRIMARY KEY,
			name text NOT NULL,
			category_id integer REFERENCES categories(id),
			created_by integer REFERENCES users(id)
		)`,
		`INSERT INTO products (name, category_id, created_by)
		 SELECT 'product_' || i, 1 + (i % 3), 1 + (i % 100)
		 FROM generate_series(1, 100) i`,

		// Identical FK columns for fks/possible_similar1.
		`CREATE TABLE shipments (
			id serial PRIMARY KEY,
			order_id integer NOT NULL,
			alt_order_id integer NOT NULL,
			shipped_at timestamptz DEFAULT now(),
			CONSTRAINT fk_shipments_order FOREIGN KEY (order_id) REFERENCES orders(id),
			CONSTRAINT fk_shipments_alt_order FOREIGN KEY (alt_order_id) REFERENCES orders(id)
		)`,
		`INSERT INTO shipments (order_id, alt_order_id)
		 SELECT 1 + (i % 1000), 1 + ((i+500) % 1000)
		 FROM generate_series(1, 100) i`,

		// Dead rows for maintenance/info tests.
		`CREATE TABLE deadrows_test (
			id serial PRIMARY KEY,
			data text
		)`,
		`INSERT INTO deadrows_test (data) SELECT 'row_' || i FROM generate_series(1, 500) i`,
		`DELETE FROM deadrows_test WHERE id <= 200`,

		// NOT VALID FK for constraints/invalid_constraints, which checks convalidated=false.
		`ALTER TABLE deadrows_test ADD COLUMN ref_user_id integer`,
		`ALTER TABLE deadrows_test ADD CONSTRAINT fk_deadrows_user
		 FOREIGN KEY (ref_user_id) REFERENCES users(id) NOT VALID`,
	}
}

// A predicate that raises while the build runs makes CREATE INDEX CONCURRENTLY
// fail and leave the index invalid.
func createInvalidIndex(ctx context.Context, pool *pgxpool.Pool) error {
	_, err := pool.Exec(ctx, `
		CREATE OR REPLACE FUNCTION fail_after_rows() RETURNS boolean AS $$
		DECLARE
			cnt integer;
		BEGIN
			SELECT count(*) INTO cnt FROM pg_stat_activity
			WHERE query LIKE '%idx_orders_invalid%' AND query LIKE '%CREATE%';
			IF cnt > 0 THEN
				RAISE EXCEPTION 'intentional failure for invalid index test';
			END IF;
			RETURN true;
		END;
		$$ LANGUAGE plpgsql`)
	if err != nil {
		return fmt.Errorf("create fail function: %w", err)
	}

	_, _ = pool.Exec(ctx,
		`CREATE INDEX CONCURRENTLY idx_orders_invalid ON orders (id) WHERE fail_after_rows()`)

	var exists bool
	err = pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM pg_index i
			JOIN pg_class c ON c.oid = i.indexrelid
			WHERE c.relname = 'idx_orders_invalid' AND NOT i.indisvalid
		)`).Scan(&exists)
	if err != nil {
		return fmt.Errorf("check invalid index: %w", err)
	}
	if !exists {
		// Fallback: build a valid index and mark it invalid by hand.
		_, err = pool.Exec(ctx, `CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_orders_invalid ON orders (id) WHERE id < 0`)
		if err != nil {
			return fmt.Errorf("create fallback index: %w", err)
		}
		_, err = pool.Exec(ctx, `UPDATE pg_index SET indisvalid = false WHERE indexrelid = 'idx_orders_invalid'::regclass`)
		if err != nil {
			return fmt.Errorf("invalidate index: %w", err)
		}
	}

	return nil
}

// So tables/caching, indexes/hit_rate and tables/hit_rate return non-empty results.
func warmupIOStats(ctx context.Context, pool *pgxpool.Pool) error {
	_, _ = pool.Exec(ctx, "SELECT pg_stat_reset()")

	// Seq scans: heap_blks_read/hit.
	stmts := []string{
		`SELECT count(*) FROM orders`,
		`SELECT count(*) FROM users`,
		`SELECT * FROM orders WHERE amount > 5000 LIMIT 100`,
		`SELECT * FROM users WHERE name LIKE 'user_1%'`,

		// Index scans: idx_blks_read/hit.
		`SELECT * FROM orders WHERE user_id = 1`,
		`SELECT * FROM orders WHERE user_id = 2`,
		`SELECT * FROM orders WHERE user_id = 3`,
		`SELECT * FROM orders WHERE status = 'new'`,
		`SELECT * FROM orders WHERE status = 'done'`,
		`SELECT * FROM orders WHERE created_at > now() - interval '30 days'`,
		`SELECT * FROM orders WHERE amount < 100`,

		// Second pass reads from shared buffers: cache hits.
		`SELECT count(*) FROM orders`,
		`SELECT * FROM orders WHERE user_id = 1`,
		`SELECT * FROM orders WHERE user_id = 2`,
		`SELECT * FROM orders WHERE status = 'new'`,
		`SELECT count(*) FROM users`,
	}

	for _, stmt := range stmts {
		_, _ = pool.Exec(ctx, stmt)
	}

	_, _ = pool.Exec(ctx, "SELECT pg_stat_force_next_flush()")

	return nil
}

func generateQueryStats(ctx context.Context, pool *pgxpool.Pool) error {
	queries := []string{
		`SELECT count(*) FROM orders WHERE user_id = $1`,
		`SELECT count(*) FROM orders WHERE status = $1`,
		`SELECT * FROM orders ORDER BY created_at DESC LIMIT $1`,
		`SELECT avg(amount) FROM orders WHERE status = $1`,
	}

	args := [][]any{
		{1}, {2}, {3}, {4}, {5},
	}

	for _, q := range queries {
		for _, a := range args {
			_, _ = pool.Exec(ctx, q, a...)
		}
	}

	return nil
}
