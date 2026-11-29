#!/bin/bash
set -e

# Set to an empty value to skip that host (the lite demo runs pg19-master only).
PG17_HOST="${PG17_HOST-pg17-master}"
STANDALONE_HOST="${STANDALONE_HOST-pg19-standalone}"
MASTERS="pg19-master${PG17_HOST:+ $PG17_HOST}"
# Dead rows and the query mix go to pg17 when it runs.
ALT_HOST="${PG17_HOST:-pg19-master}"
REPLICA_HOST="${REPLICA_HOST-pg19-replica}"

for host in $MASTERS $STANDALONE_HOST; do
  echo "Waiting for $host..."
  until pg_isready -h "$host" -p 5432 -U demo -d demo; do sleep 2; done
done

# --- Log insights fixtures: a table large enough for plans worth reading and a
#     function whose statement auto_explain logs as a nested one ---
for host in $MASTERS; do
  psql -h "$host" -U demo -d demo <<'SQL'
CREATE TABLE IF NOT EXISTS plan_demo AS
  SELECT g AS id, g % 1000 AS k, md5(g::text) AS payload
  FROM generate_series(1, 300000) g;
ANALYZE plan_demo;
CREATE OR REPLACE FUNCTION plan_demo_count(p int) RETURNS bigint
LANGUAGE plpgsql AS $$
BEGIN
  RETURN (SELECT count(*) FROM plan_demo WHERE k = p);
END
$$;
SQL
done

echo "=== Starting continuous pgbench load ==="
pgbench -h pg19-master -U demo -d demo -c 4 -j 2 -T 0 -P 60 &
if [ -n "$PG17_HOST" ]; then
  pgbench -h "$PG17_HOST" -U demo -d demo -c 2 -j 1 -T 0 -P 60 &
fi

# --- Continuous blocking loop (separate background process) ---
echo "=== Starting continuous lock generator ==="
(
  while true; do
    # Hold lock for 25 seconds, blocker waits
    psql -h pg19-master -U demo -d demo -c \
      "BEGIN; SELECT * FROM orders WHERE id = 1 FOR UPDATE; SELECT pg_sleep(25); COMMIT;" &
    LOCK_PID=$!
    sleep 2
    # Second connection tries same row — will block for ~23 seconds
    psql -h pg19-master -U demo -d demo -c \
      "SELECT * FROM orders WHERE id = 1 FOR UPDATE;" &
    wait $LOCK_PID 2>/dev/null || true
    wait 2>/dev/null || true
    sleep 3
  done
) &

# --- Exclusive table lock generator (separate background process) ---
# Holds ACCESS EXCLUSIVE on locked_table_demo for 40s, then releases it for 20s:
# during the locked window "Describe table" cannot even read the table size
# (pg_relation_size takes an ACCESS SHARE lock), so the API must answer 423
# "object is locked" — and the very same page must load normally in between.
# Set LOCK_TABLE_GENERATOR=off to keep the table always readable.
if [ "${LOCK_TABLE_GENERATOR:-on}" != "off" ]; then
  echo "=== Starting exclusive table lock generator ==="
  (
    while true; do
      psql -h pg19-master -U demo -d demo -c \
        "BEGIN; LOCK TABLE locked_table_demo IN ACCESS EXCLUSIVE MODE; SELECT pg_sleep(40); ROLLBACK;" 2>/dev/null
      sleep 20
    done
  ) &
else
  echo "=== Exclusive table lock generator disabled (LOCK_TABLE_GENERATOR=off) ==="
fi

# --- Continuous long-running queries (separate background process) ---
echo "=== Starting long-running query generator ==="
(
  while true; do
    psql -h pg19-master -U demo -d demo -c \
      "SELECT pg_sleep(20), count(*) FROM orders o1 CROSS JOIN generate_series(1, 100);" 2>/dev/null
    sleep 5
  done
) &

# --- Activity spike generator for auto-snapshot demo ---
# Fires ~every 2 minutes: opens ~20 short concurrent busy queries on pg19-master
# so that GetActiveConnectionCount crosses the threshold over baseline for
# spike_duration, which autosnapshot detects and snapshots.
# Set SPIKE_GENERATOR=off to disable it (keeps the steady baseline) for a clean
# controlled test via demo/scripts/spike-test.sh.
if [ "${SPIKE_GENERATOR:-on}" != "off" ]; then
  echo "=== Starting activity spike generator ==="
  (
    sleep 90
    while true; do
      echo "[$(date)] firing activity spike on pg19-master"
      for i in $(seq 1 20); do
        psql -h pg19-master -U demo -d demo -c \
          "SELECT pg_sleep(25), count(*) FROM generate_series(1, 1000000);" 2>/dev/null &
      done
      wait
      sleep 120
    done
  ) &
else
  echo "=== Activity spike generator disabled (SPIKE_GENERATOR=off) ==="
fi

# --- Deadlock generator for Database Health demo ---
echo "=== Starting deadlock generator ==="
(
  while true; do
    # Two transactions updating rows in opposite order → guaranteed deadlock
    psql -h pg19-master -U demo -d demo -c \
      "BEGIN; UPDATE orders SET amount = amount + 0.01 WHERE id = 2; SELECT pg_sleep(2); UPDATE orders SET amount = amount - 0.01 WHERE id = 3; COMMIT;" 2>/dev/null &
    PID_A=$!
    sleep 0.5
    psql -h pg19-master -U demo -d demo -c \
      "BEGIN; UPDATE orders SET amount = amount + 0.01 WHERE id = 3; SELECT pg_sleep(2); UPDATE orders SET amount = amount - 0.01 WHERE id = 2; COMMIT;" 2>/dev/null &
    PID_B=$!
    wait $PID_A 2>/dev/null || true
    wait $PID_B 2>/dev/null || true
    sleep 30
  done
) &

# --- COPY progress generator (Operation progress page, pg_stat_progress_copy) ---
# COPY_DEMO_ROWS sets the load size (default 300000, ~40 s per load); COPY_GENERATOR=off disables it.
if [ "${COPY_GENERATOR:-on}" != "off" ]; then
  echo "=== Starting COPY progress generator ==="
  copy_rows="${COPY_DEMO_ROWS:-300000}"
  psql -h pg19-master -U demo -d demo <<SQL
CREATE TABLE IF NOT EXISTS copy_demo (id integer, payload text);
-- One 10 ms sleep per ~100 rows rather than 0.1 ms per row: on some hosts a
-- sub-millisecond pg_sleep lasts a few ms, and a load took minutes instead of
-- ~40 s, holding an xid that stalls REPACK (CONCURRENTLY) and logical slots.
CREATE OR REPLACE FUNCTION copy_demo_throttle() RETURNS trigger
LANGUAGE plpgsql AS \$\$
BEGIN
  IF random() < 0.01 THEN
    PERFORM pg_sleep(0.01);
  END IF;
  RETURN NEW;
END
\$\$;
CREATE OR REPLACE TRIGGER copy_demo_throttle BEFORE INSERT ON copy_demo
  FOR EACH ROW EXECUTE FUNCTION copy_demo_throttle();
COPY (SELECT g, md5(g::text) FROM generate_series(1, $copy_rows) g)
  TO '/tmp/copy_demo.csv' WITH (FORMAT csv);
SQL
  (
    sleep 30
    while true; do
      echo "[$(date)] COPY FROM file into copy_demo"
      psql -h pg19-master -U demo -d demo \
        -c "TRUNCATE copy_demo" \
        -c "COPY copy_demo FROM '/tmp/copy_demo.csv' WITH (FORMAT csv)" \
        -c "ANALYZE copy_demo" \
        >/dev/null 2>&1 || true
      sleep 10

      echo "[$(date)] COPY copy_demo TO PROGRAM (throttled reader)"
      psql -h pg19-master -U demo -d demo -c \
        "COPY copy_demo TO PROGRAM 'while [ \"\$(head -c 65536 | wc -c)\" -gt 0 ]; do sleep 0.2; done' WITH (FORMAT csv);" \
        >/dev/null 2>&1 || true
      sleep 10

      echo "[$(date)] COPY FROM STDIN into copy_demo"
      seq 1 $((copy_rows / 3)) | psql -h pg19-master -U demo -d demo -c \
        "COPY copy_demo (id) FROM STDIN;" >/dev/null 2>&1 || true
      sleep 60
    done
  ) &
else
  echo "=== COPY progress generator disabled (COPY_GENERATOR=off) ==="
fi

# --- VACUUM / ANALYZE progress generator (started_by, VACUUM mode) ---
# Autovacuum on the demo tables finishes in milliseconds and never shows up in
# pg_stat_progress_vacuum, so a manual VACUUM is throttled by cost delay to run
# for tens of seconds; every other run is VACUUM (FREEZE), mode "aggressive".
echo "=== Starting VACUUM progress generator ==="
psql -h pg19-master -U demo -d demo <<'SQL'
CREATE TABLE IF NOT EXISTS vacuum_demo (id integer PRIMARY KEY, n integer NOT NULL DEFAULT 0, payload text)
  WITH (autovacuum_enabled = false);
INSERT INTO vacuum_demo SELECT g, 0, md5(g::text) FROM generate_series(1, 100000) g
  ON CONFLICT DO NOTHING;
SQL
(
  sleep 45
  run=0
  while true; do
    run=$((run + 1))
    opts=""
    [ $((run % 2)) -eq 0 ] && opts="(FREEZE)"
    echo "[$(date)] VACUUM $opts vacuum_demo, then ANALYZE"
    psql -h pg19-master -U demo -d demo \
      -c "UPDATE vacuum_demo SET n = n + 1" \
      -c "SET vacuum_cost_delay = 10" \
      -c "SET vacuum_cost_limit = 20" \
      -c "VACUUM $opts vacuum_demo" \
      -c "SET vacuum_cost_limit = 1" \
      -c "ANALYZE vacuum_demo" \
      >/dev/null 2>&1 || true
    sleep 60
  done
) &

# --- REPACK progress generator (pg_stat_progress_repack) ---
# The expression index calls a function that sleeps, so rebuilding it takes
# ~20 s and the card stays on screen. Runs rotate REPACK (CONCURRENTLY) without
# ordering, CLUSTER by the primary key and VACUUM FULL; the updater keeps
# writing so REPACK CONCURRENTLY has changes to apply in its catch-up phase.
echo "=== Starting REPACK progress generator ==="
psql -h pg19-master -U demo -d demo <<'SQL'
CREATE TABLE IF NOT EXISTS repack_demo (id integer PRIMARY KEY, n integer NOT NULL DEFAULT 0, payload text)
  WITH (fillfactor = 90);
INSERT INTO repack_demo SELECT g, 0, md5(g::text) FROM generate_series(1, 60000) g
  ON CONFLICT DO NOTHING;
CREATE OR REPLACE FUNCTION repack_demo_slow(i integer) RETURNS integer
LANGUAGE plpgsql IMMUTABLE AS $$
BEGIN
  IF random() < 0.01 THEN
    PERFORM pg_sleep(0.03);
  END IF;
  RETURN i;
END
$$;
CREATE INDEX IF NOT EXISTS repack_demo_slow_idx ON repack_demo (repack_demo_slow(id));
SQL
(
  while true; do
    psql -h pg19-master -U demo -d demo -c \
      "UPDATE repack_demo SET n = n + 1 WHERE id IN (SELECT (random() * 60000)::int FROM generate_series(1, 300));" \
      >/dev/null 2>&1 || true
    sleep 1
  done
) &
(
  sleep 75
  run=0
  while true; do
    case $((run % 3)) in
      0) cmd="REPACK (CONCURRENTLY) repack_demo" ;;
      1) cmd="CLUSTER repack_demo USING repack_demo_pkey" ;;
      2) cmd="VACUUM FULL repack_demo" ;;
    esac
    run=$((run + 1))
    echo "[$(date)] $cmd"
    psql -h pg19-master -U demo -d demo -c "SET statement_timeout = '3min'" -c "$cmd" || true
    sleep 90
  done
) &

# --- Fast-path lock overflow (pg_stat_lock.fastpath_exceeded) ---
# A scan of the parent locks all 200 partitions, more than the 128 fast-path
# slots a backend gets with the PG 19 default max_locks_per_transaction = 128;
# the main loop runs it. Recreated on start: a table left by an older run may
# have a different modulus.
psql -h pg19-master -U demo -d demo <<'SQL'
DROP TABLE IF EXISTS fastpath_demo;
CREATE TABLE fastpath_demo (id integer, k integer) PARTITION BY HASH (id);
DO $$
BEGIN
  FOR i IN 0..199 LOOP
    EXECUTE format('CREATE TABLE fastpath_demo_%s PARTITION OF fastpath_demo
                    FOR VALUES WITH (MODULUS 200, REMAINDER %s)', i, i);
  END LOOP;
END
$$;
SQL

# --- Recovery pause on the replica (pg_stat_recovery.pause_state) ---
# Every 2 minutes replay on pg19-replica is paused for 30 s. Replay is resumed
# first thing, even with the generator off, so a generator killed mid-pause does
# not leave the replica paused. RECOVERY_PAUSE_GENERATOR=off disables the pauses.
if [ -n "$REPLICA_HOST" ]; then
  (
    until pg_isready -h "$REPLICA_HOST" -p 5432 -U demo -d demo; do sleep 2; done
    psql -h "$REPLICA_HOST" -U demo -d demo -c "SELECT pg_wal_replay_resume();" >/dev/null 2>&1 || true
    if [ "${RECOVERY_PAUSE_GENERATOR:-on}" = "off" ]; then
      echo "=== Recovery pause generator disabled ==="
      exit 0
    fi
    echo "=== Starting recovery pause generator on $REPLICA_HOST ==="
    while true; do
      sleep 90
      echo "[$(date)] pausing WAL replay on $REPLICA_HOST for 30 s"
      psql -h "$REPLICA_HOST" -U demo -d demo -c "SELECT pg_wal_replay_pause();" >/dev/null 2>&1 || true
      sleep 30
      psql -h "$REPLICA_HOST" -U demo -d demo -c "SELECT pg_wal_replay_resume();" >/dev/null 2>&1 || true
    done
  ) &
fi

echo "=== Starting workload loop ==="

# Disable autovacuum on customer_profiles to accumulate dead tuples for demo
psql -h pg19-master -U demo -d demo -c \
  "ALTER TABLE customer_profiles SET (autovacuum_enabled = false);"
if [ -n "$PG17_HOST" ]; then
  psql -h "$PG17_HOST" -U demo -d demo -c \
    "ALTER TABLE customer_profiles SET (autovacuum_enabled = false);" 2>/dev/null || true
fi

cycle=0

while true; do
  cycle=$((cycle + 1))

  # 1. Dead rows generation (visible in Maintenance Info)
  psql -h "$ALT_HOST" -U demo -d demo -c "
    DELETE FROM deadrows_test WHERE id IN (SELECT id FROM deadrows_test ORDER BY random() LIMIT 50);
    INSERT INTO deadrows_test (data) SELECT 'new_' || i FROM generate_series(1, 50) i;
  "

  # 2. Index bloat generation (visible in Indexes Bloat)
  psql -h pg19-master -U demo -d demo -c \
    "UPDATE orders SET amount = amount + 0.01 WHERE id BETWEEN 1 AND 500;"

  # 3. Dead tuples in customer_profiles (visible in Vacuum Stats thresholds)
  psql -h pg19-master -U demo -d demo -c "
    UPDATE customer_profiles SET updated_at = now(), notes = 'updated_' || id
    WHERE id IN (SELECT id FROM customer_profiles ORDER BY random() LIMIT 100);
    DELETE FROM customer_profiles
    WHERE id IN (SELECT id FROM customer_profiles ORDER BY random() LIMIT 20);
    INSERT INTO customer_profiles (first_name, last_name, email, bio, preferences)
    SELECT 'New_' || i, 'User_' || i,
           'new' || i || '_' || extract(epoch from now())::int || '@example.com',
           repeat('Fresh data. ', 30),
           '{\"theme\": \"dark\"}'::jsonb
    FROM generate_series(1, 20) i;
  "

  # 4. HOT updates on hot_update_demo (visible in Row Estimate / fillfactor demo)
  psql -h pg19-master -U demo -d demo -c "
    UPDATE hot_update_demo SET counter = counter + 1, last_ping = now()
    WHERE id IN (SELECT id FROM hot_update_demo ORDER BY random() LIMIT 200);
  "

  # 4b. More locks than fast-path slots in one transaction, and draining the
  #     logical failover slot that pg19-replica synchronizes.
  psql -h pg19-master -U demo -d demo \
    -c "SELECT count(*) FROM fastpath_demo;" \
    -c "SELECT count(*) FROM pg_logical_slot_get_changes('demo_failover_slot', NULL, NULL);" \
    >/dev/null 2>&1 || true

  # 5. Diverse queries for pg_stat_statements variety (visible in Top10/Report)
  psql -h "$ALT_HOST" -U demo -d demo <<'SQL'
    SELECT count(*) FROM orders WHERE status = 'new';
    SELECT avg(amount), max(amount) FROM orders WHERE created_at > now() - interval '30 days';
    SELECT user_id, count(*) FROM orders GROUP BY user_id ORDER BY count(*) DESC LIMIT 10;
    SELECT * FROM products p JOIN categories c ON c.id = p.category_id LIMIT 5;
    SELECT * FROM events WHERE event_date > '2025-06-01' LIMIT 10;
    SELECT s.channel, count(*), avg(e.latency_ms) FROM sessions s
        JOIN session_events e ON e.session_id = s.id
        WHERE e.status = 'failed' GROUP BY s.channel;
SQL

  psql -h pg19-master -U demo -d demo <<'SQL'
    SELECT count(*) FROM orders WHERE user_id BETWEEN 1 AND 100;
    SELECT status, count(*), avg(amount) FROM orders GROUP BY status;
    SELECT * FROM orders WHERE amount > 9000 ORDER BY created_at DESC LIMIT 20;
    SELECT * FROM customer_profiles WHERE bio IS NOT NULL ORDER BY random() LIMIT 5;
    SELECT s.channel, count(*), avg(e.latency_ms) FROM sessions s
        JOIN session_events e ON e.session_id = s.id
        WHERE e.status = 'failed' GROUP BY s.channel;
    SELECT count(*) FROM session_events e
        JOIN sessions s ON s.id = e.session_id
        WHERE e.status = 'timeout' AND s.channel = 'web';
SQL

  # 5b. Queries on pg19-standalone, whose pg_stat_statements lives in schema
  #     "ext" — without them the custom-schema case would have nothing to show.
  if [ -n "$STANDALONE_HOST" ]; then
  psql -h "$STANDALONE_HOST" -U demo -d demo <<'SQL' 2>/dev/null
    SELECT count(*) FROM orders;
    SELECT status, count(*) FROM orders GROUP BY status;
    SELECT * FROM orders ORDER BY created_at DESC LIMIT 10;
SQL

  # 5c. Queries on the discovered databases of pg19-standalone — Dasha finds
  #     them itself, so they need traffic of their own to be worth opening.
  psql -h "$STANDALONE_HOST" -U demo -d analytics <<'SQL' 2>/dev/null
    SELECT event_type, count(*) FROM events GROUP BY event_type;
    SELECT * FROM events WHERE user_id = (random() * 5000)::int ORDER BY created_at DESC LIMIT 20;
SQL

  psql -h "$STANDALONE_HOST" -U demo -d billing <<'SQL' 2>/dev/null
    SELECT status, sum(amount) FROM invoices GROUP BY status;
    SELECT i.id, i.amount, p.paid_at FROM invoices i JOIN payments p ON p.invoice_id = i.id LIMIT 20;
SQL

  psql -h "$STANDALONE_HOST" -U demo -d archive <<'SQL' 2>/dev/null
    SELECT status, count(*) FROM orders_2024 GROUP BY status;
    SELECT count(*) FROM orders_2024 WHERE created_at > timestamptz '2024-06-01';
SQL
  fi

  # 6. Hash / range→hash partition load (hot-objects rollup demo)
  #    Reads + writes spread across every partition, so the hot-objects top must
  #    roll the leaves up into sensor_readings and metrics_2026_0N.
  psql -h pg19-master -U demo -d demo -c "
    INSERT INTO sensor_readings (sensor_id, reading)
      SELECT (random()*10000)::int, (random()*100)::numeric(10,2) FROM generate_series(1, 3000);
    SELECT count(*), avg(reading) FROM sensor_readings WHERE sensor_id BETWEEN 1 AND 4000;
    SELECT sensor_id, count(*) FROM sensor_readings GROUP BY sensor_id ORDER BY count(*) DESC LIMIT 10;
    INSERT INTO metrics (bucket, metric_date, value)
      SELECT (random()*1000)::int, '2026-01-01'::date + (random()*58)::int, random()*1000 FROM generate_series(1, 1500);
    SELECT metric_date, count(*), avg(value) FROM metrics GROUP BY metric_date;
    SELECT count(*) FROM metrics WHERE bucket BETWEEN 1 AND 300;
  "

  # 7. Materialized view report: filters on columns its unique index does not
  #    cover, so the advisor has a matview candidate to propose.
  for host in $MASTERS; do
    psql -h "$host" -U demo -d demo <<'SQL'
    SELECT session_id, event_count FROM mv_session_stats
      WHERE status = 'failed' AND event_count > 5
      ORDER BY event_count DESC LIMIT 20;
SQL
  done

  # Refreshed on its own rhythm — that is the cost an index on a matview carries.
  if [ $((cycle % 10)) -eq 0 ]; then
    for host in $MASTERS; do
      psql -h "$host" -U demo -d demo -c \
        "REFRESH MATERIALIZED VIEW CONCURRENTLY mv_session_stats;"
    done
  fi

  # 8. Log insights: plans that trip the plan rules (a filter discarding most
  #    rows, a row misestimate, a sort spilling to disk), one statement with a
  #    fresh literal each cycle, a nested statement, and events for the
  #    classifier (temp files, a statement timeout, an unknown role).
  k=$((RANDOM % 1000))
  for host in $MASTERS; do
    psql -h "$host" -U demo -d demo <<SQL 2>/dev/null
SET max_parallel_workers_per_gather = 0;
SELECT count(*) FROM plan_demo WHERE k = $k AND payload LIKE '%ab%';
SELECT count(*) FROM plan_demo WHERE k = $k AND id % 1000 = $k;
SELECT plan_demo_count($k);
SET work_mem = '64kB';
SELECT id FROM plan_demo ORDER BY payload OFFSET 290000 LIMIT 1;
RESET work_mem;
RESET max_parallel_workers_per_gather;
SELECT count(*) FROM plan_demo WHERE payload LIKE '%abc%';
SET statement_timeout = '50ms';
SELECT pg_sleep(1);
SQL
    psql -h "$host" -U ghost -d demo -c "SELECT 1" 2>/dev/null || true
  done

  # 8b. A plan record of ~350 KB: the IN list lands in the query text and in the
  #     filter, past the 256 KiB VictoriaLogs line limit by default.
  if [ $((cycle % 20)) -eq 1 ]; then
    ids="$(seq -s, 1 30000)"
    for host in $MASTERS; do
      psql -h "$host" -U demo -d demo >/dev/null 2>&1 <<SQL || true
SELECT count(*) FROM plan_demo WHERE id = ANY ('{$ids}'::int[]);
SQL
    done
  fi

  echo "[$(date)] Workload cycle completed"
  sleep 15
done
