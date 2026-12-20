-- Oldest backend_xmin first: these sessions pin the MVCC horizon.
SELECT
    pid,
    COALESCE(datname, '') AS datname,
    COALESCE(usename, '') AS usename,
    -- An autovacuum worker legitimately holds a long snapshot and must not be killed.
    COALESCE(backend_type, '') AS backend_type,
    state,
    COALESCE(wait_event_type, '') AS wait_event_type,
    COALESCE(wait_event, '') AS wait_event,
    COALESCE(EXTRACT(EPOCH FROM (now() - xact_start)), 0)::float8 AS xact_duration_seconds,
    backend_xmin::text AS backend_xmin,
    COALESCE(query, '') AS query
FROM pg_stat_activity
WHERE backend_xmin IS NOT NULL
-- age(), not the bare column: ORDER BY would bind to the ::text output alias
-- above and sort xids lexicographically.
ORDER BY age(backend_xmin) DESC
LIMIT $1 OFFSET $2
