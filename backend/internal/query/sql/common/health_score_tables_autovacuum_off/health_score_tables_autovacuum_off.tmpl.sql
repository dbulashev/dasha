SELECT
    n.nspname AS schema_name,
    c.relname AS table_name,
    array_to_string(c.reloptions, ', ') AS reloptions
FROM pg_class c
JOIN pg_namespace n ON n.oid = c.relnamespace
-- TOAST ('t') included to match per_table_metrics in health_score.tmpl.sql.
WHERE c.relkind IN ('r', 'm', 't')
  AND c.reloptions IS NOT NULL
  -- reloptions keeps the user's spelling (off/0/f/no), so parse it. CASE, not a
  -- bare AND: the cast must not reach other options (fillfactor=70 would fail)
  -- and AND does not guarantee evaluation order.
  AND EXISTS (
      SELECT 1
      FROM pg_options_to_table(c.reloptions) o
      WHERE NOT CASE
          WHEN o.option_name = 'autovacuum_enabled'
          THEN o.option_value::boolean
          ELSE true
      END
  )
ORDER BY n.nspname, c.relname
LIMIT $1 OFFSET $2
