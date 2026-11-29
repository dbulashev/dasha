#!/usr/bin/env bash
# Phase 0 probe for plans/log-insights.md: what auto_explain actually writes,
# and whether Dasha can tie a logged plan back to pg_stat_statements.
# Raw logs are kept per version and double as the fixture corpus for the parser.
set -euo pipefail

VERSIONS="14 15 16 17 18 19"
OUT="$PWD/autoexplain-probe"
FIXTURES=""
KEEP=0

usage() {
	cat <<'USAGE'
usage: check-autoexplain.sh [--versions "16 17"] [--out DIR] [--fixtures DIR] [--keep]

  --versions  PostgreSQL major versions to probe (default: 14 15 16 17 18 19)
  --out       output directory (default: ./autoexplain-probe)
  --fixtures  where to write the extracted plan bodies (default: OUT/fixtures)
  --keep      leave the containers running after the probe
USAGE
}

while [ $# -gt 0 ]; do
	case "$1" in
	--versions) VERSIONS="$2"; shift 2 ;;
	--out) OUT="$2"; shift 2 ;;
	--fixtures) FIXTURES="$2"; shift 2 ;;
	--keep) KEEP=1; shift ;;
	-h | --help) usage; exit 0 ;;
	*) echo "unknown argument: $1" >&2; usage; exit 2 ;;
	esac
done

for bin in docker python3; do
	command -v "$bin" >/dev/null 2>&1 || { echo "$bin is required" >&2; exit 1; }
done

[ -n "$FIXTURES" ] || FIXTURES="$OUT/fixtures"

mkdir -p "$OUT"

probe_sql() {
	cat <<'SQL'
CREATE EXTENSION IF NOT EXISTS pg_stat_statements;

CREATE TABLE probe_t AS
SELECT g AS id, (g % 1000) AS k, md5(g::text) AS payload
FROM generate_series(1, 300000) g;
ANALYZE probe_t;

CREATE FUNCTION probe_f() RETURNS bigint LANGUAGE plpgsql AS $fn$
DECLARE n bigint;
BEGIN
	SELECT count(*) INTO n FROM probe_t WHERE k = 7;
	RETURN n;
END
$fn$;

SELECT pg_stat_statements_reset();

DO $$ BEGIN RAISE LOG 'PROBE text_verbose_off'; END $$;
SELECT count(*) FROM probe_t WHERE k = 42 AND payload LIKE '%abc%';

DO $$ BEGIN RAISE LOG 'PROBE text_verbose_on'; END $$;
SET auto_explain.log_verbose = on;
SELECT count(*) FROM probe_t WHERE k = 42 AND payload LIKE '%abc%';
SET auto_explain.log_verbose = off;

DO $$ BEGIN RAISE LOG 'PROBE json_verbose_off'; END $$;
SET auto_explain.log_format = json;
SELECT count(*) FROM probe_t WHERE k = 42 AND payload LIKE '%abc%';

DO $$ BEGIN RAISE LOG 'PROBE json_verbose_on'; END $$;
SET auto_explain.log_verbose = on;
SELECT count(*) FROM probe_t WHERE k = 42 AND payload LIKE '%abc%';
SET auto_explain.log_verbose = off;

DO $$ BEGIN RAISE LOG 'PROBE xml'; END $$;
SET auto_explain.log_format = xml;
SELECT count(*) FROM probe_t WHERE k = 42;

DO $$ BEGIN RAISE LOG 'PROBE yaml'; END $$;
SET auto_explain.log_format = yaml;
SELECT count(*) FROM probe_t WHERE k = 42;

SET auto_explain.log_format = text;

DO $$ BEGIN RAISE LOG 'PROBE analyze_off'; END $$;
SET auto_explain.log_analyze = off;
SELECT count(*) FROM probe_t WHERE k = 42 AND payload LIKE '%abc%';
SET auto_explain.log_analyze = on;

DO $$ BEGIN RAISE LOG 'PROBE sort_spill'; END $$;
SET work_mem = '64kB';
SELECT payload FROM probe_t ORDER BY payload LIMIT 10;
RESET work_mem;

DO $$ BEGIN RAISE LOG 'PROBE join'; END $$;
SELECT count(*) FROM probe_t a JOIN probe_t b ON b.id = a.k WHERE a.payload LIKE '%ff%';

DO $$ BEGIN RAISE LOG 'PROBE param_1'; END $$;
SELECT count(*) FROM probe_t WHERE id = 1;

DO $$ BEGIN RAISE LOG 'PROBE param_2'; END $$;
SELECT count(*) FROM probe_t WHERE id = 2;

DO $$ BEGIN RAISE LOG 'PROBE nested'; END $$;
SET auto_explain.log_nested_statements = on;
SELECT probe_f();
SET auto_explain.log_nested_statements = off;

DO $$ BEGIN RAISE LOG 'PROBE stmt_duration'; END $$;
SET log_min_duration_statement = 0;
SELECT count(*) FROM probe_t WHERE k = 5;
SET log_min_duration_statement = -1;

DO $$ BEGIN RAISE LOG 'PROBE done'; END $$;
SQL
}

# Each case runs twice, text then json: the corpus carries both formats of the
# same statement.
case_dual() {
	local tag="$1" sql
	sql="$(cat)"

	cat <<EOF

DO \$probe\$ BEGIN RAISE LOG 'PROBE $tag'; END \$probe\$;
$sql

DO \$probe\$ BEGIN RAISE LOG 'PROBE ${tag}_json'; END \$probe\$;
SET auto_explain.log_format = json;
$sql
SET auto_explain.log_format = text;
EOF
}

# One case per node type and per attribute line explain.c can print. What no
# statement here reaches carries a note in the python catalogue below.
shapes_sql() {
	local v="$1"

	cat <<'SQL'

DO $probe$ BEGIN RAISE LOG 'PROBE shapes_setup'; END $probe$;

CREATE TABLE probe_i AS
SELECT g AS id, (g % 1000) AS k, (g % 997) AS j, md5(g::text) AS payload
FROM generate_series(1, 300000) g;
CREATE INDEX probe_i_id ON probe_i (id);
CREATE INDEX probe_i_k ON probe_i (k);
CREATE INDEX probe_i_j ON probe_i (j);
CREATE INDEX probe_i_k3 ON probe_i ((k % 3));
ANALYZE probe_i;

CREATE TABLE probe_small AS
SELECT g AS id, (g % 20) AS k, md5(g::text) AS payload
FROM generate_series(1, 200) g;
CREATE UNIQUE INDEX probe_small_id ON probe_small (id);
ANALYZE probe_small;

CREATE TABLE probe_geo AS
SELECT point(g % 100, g / 100) AS p FROM generate_series(1, 10000) g;
CREATE INDEX probe_geo_p ON probe_geo USING gist (p);
ANALYZE probe_geo;

CREATE TABLE probe_part (id int, k int, payload text) PARTITION BY RANGE (id);
CREATE TABLE probe_part_1 PARTITION OF probe_part FOR VALUES FROM (1) TO (100000);
CREATE TABLE probe_part_2 PARTITION OF probe_part FOR VALUES FROM (100000) TO (200000);
CREATE TABLE probe_part_3 PARTITION OF probe_part FOR VALUES FROM (200000) TO (300001);
INSERT INTO probe_part SELECT id, k, payload FROM probe_i;
CREATE INDEX probe_part_id ON probe_part (id);
CREATE INDEX probe_part_k ON probe_part (k);
ANALYZE probe_part;

CREATE TABLE probe_dml (id int PRIMARY KEY, k int, payload text);
CREATE TABLE probe_audit (id int, k int);

CREATE FUNCTION probe_row_trg() RETURNS trigger LANGUAGE plpgsql AS $fn$
BEGIN
	INSERT INTO probe_audit VALUES (NEW.id, NEW.k);
	RETURN NEW;
END
$fn$;

CREATE FUNCTION probe_stmt_trg() RETURNS trigger LANGUAGE plpgsql AS $fn$
DECLARE n bigint;
BEGIN
	SELECT count(*) INTO n FROM probe_new_rows;
	RETURN NULL;
END
$fn$;

CREATE TRIGGER probe_after_row AFTER INSERT ON probe_dml
FOR EACH ROW EXECUTE FUNCTION probe_row_trg();

CREATE TRIGGER probe_after_stmt AFTER INSERT ON probe_dml
REFERENCING NEW TABLE AS probe_new_rows
FOR EACH STATEMENT EXECUTE FUNCTION probe_stmt_trg();

PREPARE probe_pp(int) AS SELECT count(*) FROM probe_part WHERE id = $1;

UPDATE probe_i SET k = k WHERE id < 1000;
SQL

	case_dual result_onetime <<'SQL'
SELECT count(*) FROM probe_t WHERE 1 = 0;
SQL

	case_dual project_set <<'SQL'
SELECT generate_series(1, 3);
SQL

	case_dual function_scan <<'SQL'
SET auto_explain.log_verbose = on;
SELECT count(*) FROM generate_series(1, 10000) AS g;
SET auto_explain.log_verbose = off;
SQL

	case_dual values_scan <<'SQL'
SELECT * FROM (VALUES (1, 'a'), (2, 'b')) AS v(x, y);
SQL

	case_dual table_function_scan <<'SQL'
SET auto_explain.log_verbose = on;
SELECT * FROM XMLTABLE('/r/i' PASSING XMLPARSE(DOCUMENT '<r><i>1</i><i>2</i></r>')
                       COLUMNS x int PATH '.');
SET auto_explain.log_verbose = off;
SQL

	case_dual cte_scan <<'SQL'
WITH c AS MATERIALIZED (SELECT k, count(*) AS n FROM probe_i GROUP BY k)
SELECT count(*) FROM c WHERE n > 100;
SQL

	case_dual recursive_cte <<'SQL'
WITH RECURSIVE r(n) AS (
	SELECT 1
	UNION ALL
	SELECT n + 1 FROM r WHERE n < 100
)
SELECT count(*) FROM r;
SQL

	case_dual window_agg <<'SQL'
SELECT count(*) FROM (
	SELECT id, row_number() OVER (ORDER BY id) AS rn FROM probe_i
) s WHERE rn < 10;
SQL

	case_dual group_node <<'SQL'
SET enable_hashagg = off;
SELECT k FROM probe_i GROUP BY k;
RESET enable_hashagg;
SQL

	case_dual group_aggregate <<'SQL'
SET enable_hashagg = off;
SELECT k, count(*) FROM probe_i GROUP BY k;
RESET enable_hashagg;
SQL

	case_dual grouping_sets <<'SQL'
SELECT k, id, count(*) FROM probe_small GROUP BY GROUPING SETS ((k), (id));
SQL

	case_dual hashagg_spill <<'SQL'
SET work_mem = '64kB';
SET enable_sort = off;
SET max_parallel_workers_per_gather = 0;
SELECT payload, count(*) FROM probe_i GROUP BY payload HAVING count(*) > 1;
RESET work_mem;
RESET enable_sort;
RESET max_parallel_workers_per_gather;
SQL

	case_dual setop_except <<'SQL'
SELECT k FROM probe_i EXCEPT SELECT id FROM probe_small;
SQL

	case_dual setop_sorted <<'SQL'
SET enable_hashagg = off;
SELECT k FROM probe_i EXCEPT SELECT id FROM probe_small;
RESET enable_hashagg;
SQL

	case_dual subquery_scan <<'SQL'
SELECT count(*) FROM (SELECT k FROM probe_small OFFSET 0) s WHERE s.k = 1;
SQL

	case_dual mixed_aggregate <<'SQL'
SELECT k, id, count(*) FROM probe_small GROUP BY CUBE (k, id);
SQL

	case_dual knn_order_by <<'SQL'
SET enable_seqscan = off;
SELECT p FROM probe_geo ORDER BY p <-> point '(0,0)' LIMIT 5;
RESET enable_seqscan;
SQL

	case_dual inner_unique <<'SQL'
SET auto_explain.log_verbose = on;
SELECT count(*) FROM probe_i t JOIN probe_small s ON s.id = t.id;
SET auto_explain.log_verbose = off;
SQL

	case_dual unique_node <<'SQL'
SET enable_hashagg = off;
SELECT DISTINCT k FROM probe_i ORDER BY k;
RESET enable_hashagg;
SQL

	case_dual memoize <<'SQL'
SET enable_hashjoin = off;
SET enable_mergejoin = off;
SET auto_explain.log_verbose = on;
SELECT count(*) FROM probe_small s JOIN probe_i t ON t.k = s.k;
SET auto_explain.log_verbose = off;
RESET enable_hashjoin;
RESET enable_mergejoin;
SQL

	case_dual materialize <<'SQL'
SET enable_hashjoin = off;
SET enable_mergejoin = off;
SET enable_memoize = off;
SELECT count(*) FROM probe_small a, probe_small b WHERE a.k = b.k;
RESET enable_hashjoin;
RESET enable_mergejoin;
RESET enable_memoize;
SQL

	case_dual merge_join <<'SQL'
SET enable_hashjoin = off;
SET enable_nestloop = off;
SELECT count(*) FROM probe_i a JOIN probe_i b ON b.id = a.id WHERE a.k < 5;
RESET enable_hashjoin;
RESET enable_nestloop;
SQL

	case_dual anti_join <<'SQL'
SELECT count(*) FROM probe_small s
WHERE NOT EXISTS (SELECT 1 FROM probe_i i WHERE i.id = s.id + 400000);
SQL

	case_dual incremental_sort <<'SQL'
SET enable_incremental_sort = on;
SET enable_seqscan = off;
SELECT id, payload FROM probe_i WHERE k < 50 ORDER BY k, payload LIMIT 100;
RESET enable_seqscan;
SQL

	case_dual incremental_sort_disk <<'SQL'
SET enable_incremental_sort = on;
SET enable_seqscan = off;
SET enable_sort = off;
SET work_mem = '64kB';
SELECT id FROM probe_i ORDER BY (k % 3), payload;
RESET enable_seqscan;
RESET enable_sort;
RESET work_mem;
SQL

	case_dual gather_merge <<'SQL'
SET parallel_setup_cost = 0;
SET parallel_tuple_cost = 0;
SET min_parallel_table_scan_size = 0;
SET max_parallel_workers_per_gather = 2;
SELECT payload FROM probe_t ORDER BY payload LIMIT 100;
RESET parallel_setup_cost;
RESET parallel_tuple_cost;
RESET min_parallel_table_scan_size;
RESET max_parallel_workers_per_gather;
SQL

	case_dual bitmap_and <<'SQL'
SET enable_seqscan = off;
SET enable_indexscan = off;
SELECT count(*) FROM probe_i WHERE k = 1 AND j = 1;
RESET enable_seqscan;
RESET enable_indexscan;
SQL

	case_dual bitmap_or <<'SQL'
SET enable_seqscan = off;
SET enable_indexscan = off;
SELECT count(*) FROM probe_i WHERE k = 1 OR id = 5;
RESET enable_seqscan;
RESET enable_indexscan;
SQL

	case_dual bitmap_lossy <<'SQL'
SET work_mem = '64kB';
SET enable_seqscan = off;
SET enable_indexscan = off;
SELECT count(*) FROM probe_i WHERE k < 900;
RESET work_mem;
RESET enable_seqscan;
RESET enable_indexscan;
SQL

	case_dual index_only_scan <<'SQL'
SET enable_seqscan = off;
SET enable_bitmapscan = off;
SELECT count(*) FROM probe_i WHERE id < 5000;
RESET enable_seqscan;
RESET enable_bitmapscan;
SQL

	case_dual append_partitions <<'SQL'
SELECT count(*) FROM probe_part WHERE id < 150000;
SQL

	case_dual merge_append <<'SQL'
SET enable_seqscan = off;
SELECT id FROM probe_part ORDER BY k LIMIT 10;
RESET enable_seqscan;
SQL

	case_dual partition_prune <<'SQL'
SET plan_cache_mode = force_generic_plan;
EXECUTE probe_pp(42);
RESET plan_cache_mode;
SQL

	case_dual tid_scan <<'SQL'
SELECT count(*) FROM probe_i WHERE ctid = '(0,1)';
SQL

	case_dual tid_range_scan <<'SQL'
SELECT count(*) FROM probe_i WHERE ctid > '(0,0)' AND ctid < '(10,0)';
SQL

	case_dual sample_scan <<'SQL'
SELECT count(*) FROM probe_i TABLESAMPLE SYSTEM (1) REPEATABLE (42);
SQL

	case_dual lock_rows <<'SQL'
SELECT id FROM probe_small ORDER BY id LIMIT 5 FOR UPDATE;
SQL

	case_dual subplan_never_executed <<'SQL'
SELECT s.id, (SELECT count(*) FROM probe_i i WHERE i.k = s.k)
FROM probe_small s
WHERE s.k > (SELECT max(k) FROM probe_i);
SQL

	case_dual disabled_node <<'SQL'
SET enable_seqscan = off;
SELECT count(*) FROM probe_t WHERE payload LIKE '%zz%';
RESET enable_seqscan;
SQL

	case_dual io_timings <<'SQL'
SET track_io_timing = on;
SET work_mem = '64kB';
SELECT payload FROM probe_i ORDER BY payload OFFSET 299990;
RESET work_mem;
RESET track_io_timing;
SQL

	case_dual jit <<'SQL'
SET jit = on;
SET jit_above_cost = 0;
SET jit_inline_above_cost = 0;
SET jit_optimize_above_cost = 0;
SELECT count(*) FROM probe_i WHERE payload LIKE '%zz%';
RESET jit;
RESET jit_above_cost;
RESET jit_inline_above_cost;
RESET jit_optimize_above_cost;
SQL

	if [ "$v" -ge 16 ]; then
		case_dual single_copy <<'SQL'
SET debug_parallel_query = on;
SELECT count(*) FROM probe_small;
RESET debug_parallel_query;
SQL
	else
		case_dual single_copy <<'SQL'
SET force_parallel_mode = on;
SELECT count(*) FROM probe_small;
RESET force_parallel_mode;
SQL
	fi

	cat <<'SQL'

DO $probe$ BEGIN RAISE LOG 'PROBE dml_setup'; END $probe$;
TRUNCATE probe_dml, probe_audit;
INSERT INTO probe_dml SELECT id, k, payload FROM probe_small;
SQL

	case_dual modify_insert <<'SQL'
INSERT INTO probe_dml SELECT id + 1000, k, payload FROM probe_small
ON CONFLICT DO NOTHING;
SQL

	case_dual modify_update <<'SQL'
SET auto_explain.log_min_duration = -1;
TRUNCATE probe_dml, probe_audit;
INSERT INTO probe_dml SELECT id, k, payload FROM probe_small;
SET auto_explain.log_min_duration = 0;
UPDATE probe_dml SET k = k + 1 WHERE id <= 100;
SQL

	case_dual modify_delete <<'SQL'
INSERT INTO probe_dml SELECT id + 2000, k, payload FROM probe_small
ON CONFLICT DO NOTHING;
DELETE FROM probe_dml WHERE id > 2000;
SQL

	case_dual on_conflict <<'SQL'
INSERT INTO probe_dml SELECT id, k, payload FROM probe_small
ON CONFLICT (id) DO UPDATE SET k = EXCLUDED.k + 1 WHERE probe_dml.k < 10;
SQL

	case_dual trigger_nested <<'SQL'
SET auto_explain.log_nested_statements = on;
INSERT INTO probe_dml SELECT id + 3000, k, payload FROM probe_small LIMIT 2
ON CONFLICT DO NOTHING;
SET auto_explain.log_nested_statements = off;
SQL

	if [ "$v" -ge 15 ]; then
		case_dual merge_stmt <<'SQL'
SET auto_explain.log_min_duration = -1;
TRUNCATE probe_dml, probe_audit;
INSERT INTO probe_dml SELECT id, k, payload FROM probe_small;
SET auto_explain.log_min_duration = 0;
MERGE INTO probe_dml d
USING probe_small s ON d.id = s.id + 5000
WHEN MATCHED THEN UPDATE SET k = s.k
WHEN NOT MATCHED THEN INSERT (id, k, payload) VALUES (s.id + 5000, s.k, s.payload);
SQL
	fi

	cat <<'SQL'

DO $probe$ BEGIN RAISE LOG 'PROBE shapes_done'; END $probe$;
SQL
}

# Runs apart from the strict probe: the extension may be missing from the image.
fdw_sql() {
	cat <<'SQL'
CREATE EXTENSION postgres_fdw;
CREATE SERVER probe_srv FOREIGN DATA WRAPPER postgres_fdw
	OPTIONS (host 'localhost', dbname 'postgres');
CREATE USER MAPPING FOR CURRENT_USER SERVER probe_srv
	OPTIONS (user 'postgres', password 'probe');
CREATE FOREIGN TABLE probe_fdw (id int, k int, payload text)
	SERVER probe_srv OPTIONS (schema_name 'public', table_name 'probe_i');

DO $probe$ BEGIN RAISE LOG 'PROBE foreign_scan'; END $probe$;
SET auto_explain.log_verbose = on;
SELECT count(*) FROM probe_fdw WHERE k = 7;
SET auto_explain.log_verbose = off;

DO $probe$ BEGIN RAISE LOG 'PROBE foreign_scan_json'; END $probe$;
SET auto_explain.log_format = json;
SET auto_explain.log_verbose = on;
SELECT count(*) FROM probe_fdw WHERE k = 7;
SET auto_explain.log_verbose = off;
SET auto_explain.log_format = text;

DO $probe$ BEGIN RAISE LOG 'PROBE foreign_modify'; END $probe$;
UPDATE probe_fdw SET k = k WHERE id = 1;
DELETE FROM probe_fdw WHERE id = -1;

DO $probe$ BEGIN RAISE LOG 'PROBE foreign_modify_json'; END $probe$;
SET auto_explain.log_format = json;
UPDATE probe_fdw SET k = k WHERE id = 2;
DELETE FROM probe_fdw WHERE id = -2;
SET auto_explain.log_format = text;

DO $probe$ BEGIN RAISE LOG 'PROBE fdw_done'; END $probe$;
SQL
}

for v in $VERSIONS; do
	name="ae-probe-$v"
	dir="$OUT/pg$v"

	echo "== PostgreSQL $v =="
	docker rm -f "$name" >/dev/null 2>&1 || true
	rm -rf "$dir" "$FIXTURES/pg$v"
	mkdir -p "$dir"

	dest="stderr,csvlog"
	[ "$v" -ge 15 ] && dest="stderr,csvlog,jsonlog"

	docker run -d --name "$name" -e POSTGRES_PASSWORD=probe "postgres:$v" \
		-c shared_preload_libraries=auto_explain,pg_stat_statements \
		-c compute_query_id=on \
		-c shared_buffers=16MB \
		-c logging_collector=on \
		-c log_destination="$dest" \
		-c log_directory=log \
		-c log_filename=postgresql.log \
		-c log_line_prefix='%m [%p] qid=%Q db=%d ' \
		-c log_min_duration_statement=-1 \
		-c auto_explain.log_min_duration=0 \
		-c auto_explain.log_analyze=on \
		-c auto_explain.log_buffers=on \
		-c auto_explain.log_timing=on \
		-c auto_explain.log_wal=on \
		-c auto_explain.log_triggers=on \
		-c auto_explain.log_settings=on \
		-c auto_explain.log_format=text \
		-c auto_explain.log_verbose=off >/dev/null

	for _ in $(seq 1 180); do
		if docker exec "$name" pg_isready -U postgres -q 2>/dev/null; then break; fi
		sleep 1
	done
	if ! docker exec "$name" pg_isready -U postgres -q 2>/dev/null; then
		echo "  postgres did not become ready; container state: $(docker inspect -f '{{.State.Status}} exit={{.State.ExitCode}}' "$name")" >&2
		echo "  container log:" >&2
		docker logs --tail 30 "$name" >&2
		# logging_collector hides server errors from docker logs; the file is in PGDATA.
		pgdata=$(docker inspect -f '{{range .Config.Env}}{{println .}}{{end}}' "$name" | sed -n 's/^PGDATA=//p')
		if docker cp "$name:${pgdata:-/var/lib/postgresql/data}/log/." "$dir/" >/dev/null 2>&1; then
			echo "  server log ($dir):" >&2
			tail -30 "$dir"/postgresql.log >&2 2>/dev/null || ls "$dir" >&2
		fi
		[ "$KEEP" = 1 ] || docker rm -f "$name" >/dev/null
		continue
	fi

	{ probe_sql; shapes_sql "$v"; } |
		docker exec -i "$name" psql -U postgres -q -v ON_ERROR_STOP=1 -f - >"$dir/psql.out" 2>&1 ||
		{ echo "  probe SQL failed, see $dir/psql.out" >&2; tail -5 "$dir/psql.out" >&2; }

	fdw_sql | docker exec -i "$name" psql -U postgres -q -f - >>"$dir/psql.out" 2>&1 || true

	docker exec "$name" psql -U postgres -At -F'|' \
		-c "SELECT queryid, regexp_replace(query, '\s+', ' ', 'g') FROM pg_stat_statements WHERE query NOT ILIKE '%pg_stat_statements%'" \
		>"$dir/pgss.txt" 2>/dev/null || true

	docker exec "$name" psql -U postgres -At \
		-c "SELECT name || '=' || setting FROM pg_settings WHERE name IN ('server_version','compute_query_id','log_destination','log_line_prefix')" \
		>"$dir/settings.txt" 2>/dev/null || true

	pgdata=$(docker exec "$name" psql -U postgres -At -c 'SHOW data_directory' 2>/dev/null || echo /var/lib/postgresql/data)
	docker stop "$name" >/dev/null
	docker cp "$name:$pgdata/log/." "$dir/" >/dev/null
	[ "$KEEP" = 1 ] || docker rm -f "$name" >/dev/null
	echo "  logs -> $dir"
done

python3 - "$OUT" "$FIXTURES" <<'PY'
import csv, io, json, os, re, sys

root = sys.argv[1]
fixdir = sys.argv[2]
mark = re.compile(r'^PROBE (\S+)')
prefix = re.compile(r'^\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}[.,]?\d* \S+ \[\d+\] qid=(-?\d+) db=')
plan_line = re.compile(r'^duration: ([0-9.]+) ms\s+plan:', re.S)
plan_head = re.compile(r'^duration: [0-9.]+ ms\s+plan:\s*\n')
node_line = re.compile(r'^(\s*)(->\s+)?(\S.*?)\s\s\((cost=|actual |never executed)')
attr_key = re.compile(r'(?:^|  )([A-Z][A-Za-z0-9 /_-]{1,30}?): ')
report, summary = [], []

# Everything ExplainNode can print as a node name, and everything the text
# format can print as an attribute line, read off src/backend/commands/explain.c
# of the master branch. A name missing from a version is not a defect: the note
# next to it says what it takes to reach it.
NODES = [
    'Result', 'ProjectSet', 'Insert', 'Update', 'Delete', 'Merge', 'Append',
    'Merge Append', 'Recursive Union', 'BitmapAnd', 'BitmapOr', 'Nested Loop',
    'Merge Join', 'Hash Join', 'Seq Scan', 'Sample Scan', 'Gather',
    'Gather Merge', 'Index Scan', 'Index Only Scan', 'Bitmap Index Scan',
    'Bitmap Heap Scan', 'Tid Scan', 'Tid Range Scan', 'Subquery Scan',
    'Function Scan', 'Table Function Scan', 'Values Scan', 'CTE Scan',
    'Named Tuplestore Scan', 'WorkTable Scan', 'Foreign Scan', 'Foreign Insert',
    'Foreign Update', 'Foreign Delete', 'Foreign Merge', 'Custom Scan',
    'Materialize', 'Memoize', 'Sort', 'Incremental Sort', 'Group', 'Aggregate',
    'GroupAggregate', 'HashAggregate', 'MixedAggregate', 'WindowAgg', 'Unique',
    'SetOp', 'HashSetOp', 'LockRows', 'Limit', 'Hash',
]

ATTRS = [
    'Output', 'Filter', 'One-Time Filter', 'Conflict Filter', 'Run Condition',
    'Index Cond', 'TID Cond', 'Recheck Cond', 'Hash Cond', 'Merge Cond',
    'Join Filter', 'Order By', 'Rows Removed by Filter',
    'Rows Removed by Join Filter', 'Rows Removed by Index Recheck',
    'Rows Removed by Conflict Filter', 'Sort Key', 'Group Key', 'Hash Key',
    'Presorted Key', 'Cache Key', 'Cache Mode', 'Function Call',
    'Table Function Call', 'Window', 'Sampling', 'Sort Method', 'Memory',
    'Disk', 'Full-sort Groups', 'Pre-sorted Groups', 'Average Memory',
    'Peak Memory', 'Average Disk', 'Peak Disk', 'Buckets', 'Batches',
    'Memory Usage', 'Disk Usage',
    'Planned Partitions', 'Estimates', 'Hits', 'Misses', 'Evictions',
    'Overflows', 'Storage', 'Maximum Storage', 'Heap Fetches', 'Heap Blocks',
    'Index Searches', 'Subplans Removed', 'Inner Unique', 'Single Copy',
    'Disabled', 'Workers Planned', 'Workers Launched',
    'Worker N', 'Conflict Resolution', 'Conflict Arbiter Indexes', 'Tuples',
    'Tuples Inserted', 'Conflicting Tuples', 'Buffers', 'I/O Timings', 'WAL',
    'Prefetch', 'I/O', 'Relations', 'Remote SQL',
    'Query Text', 'Query Parameters', 'Query Identifier', 'Settings',
    'Planning', 'Planning Time', 'Execution Time', 'Trigger', 'JIT',
    'Functions', 'Options', 'Timing', 'Serialization', 'Notify',
    'Constraint Name', 'Replaces',
]

NOTES = {
    'Custom Scan': 'needs an extension that provides one',
    'Foreign Insert': 'fdw DML', 'Foreign Update': 'fdw DML',
    'Foreign Delete': 'fdw DML', 'Foreign Merge': 'fdw DML',
    'Foreign Scan': 'postgres_fdw section',
    'Merge': 'pg15+', 'Tuples': 'MERGE, pg15+',
    'Run Condition': 'pg15+',
    'Disabled': 'pg18+', 'Window': 'pg18+',
    'Query Identifier': 'pg16+, verbose only',
    'Estimates': 'pg19+',
    'Relations': 'postgres_fdw', 'Remote SQL': 'postgres_fdw',
    'Planning': 'EXPLAIN only, auto_explain logs its own duration',
    'Planning Time': 'EXPLAIN only, auto_explain logs its own duration',
    'Execution Time': 'EXPLAIN only, auto_explain logs its own duration',
    'Index Searches': 'pg18+', 'Storage': 'pg17+', 'Maximum Storage': 'pg17+',
    'Query Parameters': 'pg16+, bind parameters only',
    'Serialization': 'EXPLAIN (SERIALIZE) only, auto_explain has no switch',
    'Notify': 'utility statement, never reaches the executor hook',
    'Constraint Name': 'utility statement, never reaches the executor hook',
    'Replaces': 'pg19+', 'Prefetch': 'master only, read stream',
    'I/O': 'master only, read stream',
    'I/O Timings': 'track_io_timing and a non-zero wait',
}

# A statement that logs more than this is a chatty case, not a shape worth
# keeping that many times over.
PER_TAG_LIMIT = 3

JOIN_TYPES = ('Right Semi', 'Right Anti', 'Left', 'Right', 'Full', 'Semi', 'Anti', 'Inner')
SETOP_CMDS = ('Intersect All', 'Intersect', 'Except All', 'Except')
JOIN_HEADS = {'Merge': 'Merge Join', 'Hash': 'Hash Join', 'Nested Loop': 'Nested Loop'}
seen_nodes, seen_attrs, extra_attrs = {}, {}, set()


def plan_body(rec):
    return plan_head.sub('', rec['message'], count=1)


def normalize_node(label):
    for p in ('Parallel ', 'Async ', 'Partial ', 'Finalize '):
        if label.startswith(p):
            label = label[len(p):]
    label = re.split(r' on | using ', label)[0].strip()
    label = re.sub(r' Backward$', '', label)
    for cmd in SETOP_CMDS:
        if label.endswith(' ' + cmd):
            label = label[:-len(cmd) - 1]
    if label.endswith(' Join'):
        head = label[:-len(' Join')]
        for jt in JOIN_TYPES:
            if head.endswith(' ' + jt):
                head = head[:-len(jt) - 1]
                break
        label = JOIN_HEADS.get(head, head + ' Join')
    return label.strip()


def fmt_missing(items):
    if not items:
        return 'none'
    return ', '.join('%s%s' % (i, ' [%s]' % NOTES[i] if i in NOTES else '')
                     for i in items)


def normalize_attr(key):
    if re.match(r'^Worker \d+$', key):
        return 'Worker N'
    if key.startswith('Trigger '):
        return 'Trigger'
    return key


def scan_shapes(body, nodes, attrs):
    for line in body.split('\n'):
        m = node_line.match(line)
        if m:
            nodes.add(normalize_node(m.group(3)))
            continue
        stripped = line.strip()
        if not stripped:
            continue
        if stripped in ('JIT:', 'Planning:', 'Triggers:'):
            attrs.add(stripped[:-1])
            continue
        if re.match(r'^(InitPlan|SubPlan|CTE)\b', stripped):
            continue
        for km in attr_key.finditer(stripped):
            attrs.add(normalize_attr(km.group(1)))


def dump_fixtures(version, tagged, target):
    vdir = os.path.join(target, version)
    os.makedirs(vdir, exist_ok=True)
    written = 0
    for tag, recs in tagged.items():
        # json_verbose_* are the json half of the format probe, not a case_dual pair.
        wants_json = tag.endswith('_json') or tag.startswith('json_')
        bodies = [b for b in (plan_body(r) for r in plans(recs))
                  if (b.lstrip()[:1] == '{') == wants_json][:PER_TAG_LIMIT]
        for i, body in enumerate(bodies):
            name, ext = tag, '.txt'
            if wants_json:
                name, ext = name.removesuffix('_json'), '.json'
            elif tag in ('xml', 'yaml'):
                ext = '.' + tag
            if i:
                name = '%s_%d' % (name, i + 1)
            with open(os.path.join(vdir, name + ext), 'w', encoding='utf-8') as fh:
                fh.write(body if body.endswith('\n') else body + '\n')
            written += 1
    return written


def out(line=''):
    print(line)
    summary.append(line)


def csv_records(path):
    with open(path, newline='', encoding='utf-8', errors='replace') as fh:
        for row in csv.reader(fh):
            if len(row) < 14:
                continue
            qid = row[25] if len(row) >= 26 else ''
            yield {'message': row[13], 'query_id': qid, 'cols': len(row), 'severity': row[11]}


def json_records(path):
    with open(path, encoding='utf-8', errors='replace') as fh:
        for line in fh:
            line = line.strip()
            if not line:
                continue
            try:
                rec = json.loads(line)
            except ValueError:
                continue
            yield {'message': rec.get('message', ''), 'query_id': str(rec.get('query_id', '')),
                   'cols': len(rec), 'severity': rec.get('error_severity', '')}


def group(records):
    tagged, tag = {}, None
    for rec in records:
        m = mark.match(rec['message'])
        if m:
            tag = m.group(1)
            tagged.setdefault(tag, [])
            continue
        if tag:
            tagged.setdefault(tag, []).append(rec)
    return tagged


def plans(recs):
    return [r for r in recs if plan_line.match(r['message'])]


def stderr_records(path):
    recs, cur = [], None
    with open(path, encoding='utf-8', errors='replace') as fh:
        for line in fh:
            m = prefix.match(line)
            if m:
                if cur:
                    recs.append(cur)
                cur = {'qid': m.group(1), 'lines': 1, 'text': line}
            elif cur:
                cur['lines'] += 1
                cur['text'] += line
    if cur:
        recs.append(cur)
    return recs


for version in sorted(os.listdir(root), key=lambda d: int(d[2:]) if d[2:].isdigit() else 0):
    vdir = os.path.join(root, version)
    if not os.path.isdir(vdir):
        continue
    csv_path = os.path.join(vdir, 'postgresql.csv')
    json_path = os.path.join(vdir, 'postgresql.json')
    log_path = os.path.join(vdir, 'postgresql.log')

    out('')
    out('### %s' % version)

    if not os.path.exists(csv_path):
        out('  no csvlog produced — check %s/psql.out' % vdir)
        continue

    tagged = group(csv_records(csv_path))
    first = next(csv_records(csv_path), None)
    if first is None:
        out('  csvlog is empty — check %s/psql.out' % vdir)
        continue
    out('  csvlog columns: %d' % first['cols'])

    base = plans(tagged.get('text_verbose_off', []))
    if not base:
        out('  NO PLAN RECORDS — auto_explain did not log anything')
        continue

    b = base[0]
    body = b['message']
    out('  A. query_id on a plan record (csvlog): %s' % (b['query_id'] or 'EMPTY'))
    out('  C. plan kept in one csvlog field: yes (%d lines, %d bytes)'
        % (body.count('\n') + 1, len(body.encode())))

    if os.path.exists(json_path):
        jt = group(json_records(json_path))
        jp = plans(jt.get('text_verbose_off', []))
        out('  B. query_id on a plan record (jsonlog): %s'
            % ((jp[0]['query_id'] or 'EMPTY') if jp else 'no plan record'))
    else:
        out('  B. jsonlog: not produced (expected below 15)')

    if os.path.exists(log_path):
        srecs = [r for r in stderr_records(log_path) if 'ms  plan:' in r['text']]
        if srecs:
            lines = sorted(r['lines'] for r in srecs)
            zero = len([r for r in srecs if r['qid'] == '0'])
            out('  D. stderr: %d plan records, %d..%d lines each (median %d), qid=0 on %d'
                % (len(srecs), lines[0], lines[-1], lines[len(lines) // 2], zero))
        else:
            out('  D. stderr: no plan record found')

    for tag, label in (('text_verbose_off', 'E. Query Text, text, verbose=off'),
                       ('text_verbose_on', 'E. Query Text, text, verbose=on'),
                       ('json_verbose_off', 'E. Query Text, json, verbose=off'),
                       ('json_verbose_on', 'E. Query Text, json, verbose=on')):
        p = plans(tagged.get(tag, []))
        present = ('Query Text' in p[0]['message']) if p else None
        out('  %s: %s' % (label, 'no plan record' if present is None else ('yes' if present else 'no')))

    for tag in ('text_verbose_off', 'json_verbose_off', 'xml', 'yaml'):
        p = plans(tagged.get(tag, []))
        if p:
            body = p[0]['message']
            head = body.split('plan:', 1)[1].strip()[:24].replace('\n', ' ')
            out('  F. %-18s %6d bytes | starts: %s' % (tag + ':', len(body.encode()), head))

    p = plans(tagged.get('analyze_off', []))
    if p:
        out('  H. log_analyze=off -> actual present: %s' % ('yes' if 'actual' in p[0]['message'] else 'no'))

    ids = {t: (plans(tagged.get(t, []))[0]['query_id'] if plans(tagged.get(t, [])) else '') 
           for t in ('param_1', 'param_2')}
    out('  I. query_id stable across literals: %s (%s / %s)'
        % ('yes' if ids['param_1'] and ids['param_1'] == ids['param_2'] else 'NO',
           ids['param_1'] or '-', ids['param_2'] or '-'))

    nested = plans(tagged.get('nested', []))
    nids = {r['query_id'] for r in nested}
    out('  J. nested statement plans: %d record(s), %d distinct query_id %s'
        % (len(nested), len(nids), ','.join(sorted(nids)) or '-'))

    sd = tagged.get('stmt_duration', [])
    with_plan = len(plans(sd))
    without = len([r for r in sd if r['message'].startswith('duration:') and 'plan:' not in r['message']])
    out('  K. log_min_duration_statement overlap: %d plan record(s), %d bare duration record(s)'
        % (with_plan, without))

    pgss = os.path.join(vdir, 'pgss.txt')
    if os.path.exists(pgss):
        ids_pgss = {}
        for line in open(pgss, encoding='utf-8', errors='replace'):
            parts = line.strip().split('|', 1)
            if len(parts) == 2:
                ids_pgss[parts[0]] = parts[1][:60]
        hit = b['query_id'] in ids_pgss
        out('  L. logged query_id found in pg_stat_statements: %s%s'
            % ('YES' if hit else 'NO',
               '' if hit else ' (%d pgss rows: %s)' % (len(ids_pgss), ', '.join(list(ids_pgss)[:3]))))

    nodes, attrs = set(), set()
    for tag, recs in tagged.items():
        if tag in ('xml', 'yaml') or tag.endswith('_json'):
            continue
        for rec in plans(recs):
            body = plan_body(rec)
            if body.lstrip()[:1] in ('{', '<'):
                continue
            scan_shapes(body, nodes, attrs)

    seen_nodes[version], seen_attrs[version] = nodes, attrs
    extra_attrs.update(attrs - set(ATTRS))

    missing_nodes = [n for n in NODES if n not in nodes]
    missing_attrs = [a for a in ATTRS if a not in attrs]
    out('  M. node names: %d of %d in the catalogue' % (len(NODES) - len(missing_nodes), len(NODES)))
    out('     missing: %s' % fmt_missing(missing_nodes))
    out('  N. attribute lines: %d of %d in the catalogue' % (len(ATTRS) - len(missing_attrs), len(ATTRS)))
    out('     missing: %s' % fmt_missing(missing_attrs))

    unknown = sorted(attrs - set(ATTRS))
    if unknown:
        out('  O. seen but not in the catalogue: %s' % ', '.join(unknown))

    written = dump_fixtures(version, tagged, fixdir)
    out('  P. fixtures: %d files -> %s' % (written, os.path.join(fixdir, version)))

probed = sorted(seen_nodes, key=lambda d: int(d[2:]) if d[2:].isdigit() else 0)
if probed:
    head = ' '.join(v[2:].rjust(2) for v in probed)

    def matrix(title, names, seen):
        out('')
        out('### %s' % title)
        out('')
        out('  %-34s %s' % ('', head))
        for name in names:
            cells = ' '.join(('+' if name in seen[v] else '-').rjust(2) for v in probed)
            note = '  [%s]' % NOTES[name] if name in NOTES else ''
            out('  %-34s %s%s' % (name, cells, note))

    matrix('node names by version', NODES, seen_nodes)
    matrix('attribute lines by version', ATTRS, seen_attrs)

    if extra_attrs:
        out('')
        out('### seen but not in the catalogue')
        out('')
        out('  %s' % ', '.join(sorted(extra_attrs)))

with open(os.path.join(root, 'summary.md'), 'w', encoding='utf-8') as fh:
    fh.write('# auto_explain phase 0 probe\n')
    fh.write('\n'.join(summary) + '\n')
print('\nsummary written to %s' % os.path.join(root, 'summary.md'))
PY
