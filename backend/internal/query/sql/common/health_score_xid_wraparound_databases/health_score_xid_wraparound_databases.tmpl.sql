SELECT
    datname,
    age(datfrozenxid)::bigint AS xid_age
FROM pg_database
-- No datallowconn/datistemplate filter: template0/template1 often have the
-- oldest datfrozenxid in the cluster.
ORDER BY xid_age DESC
LIMIT $1 OFFSET $2
