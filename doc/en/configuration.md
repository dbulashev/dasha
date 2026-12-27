# Configuration

[Русская версия](../ru/configuration.md) · [← README](../../README.md)

## Prerequisites

- Go 1.27.5+
- Node.js 22+ & npm
- PostgreSQL 14+ (target databases); Postgres Pro is supported — its `pgpro_stats` is used in place of `pg_stat_statements` automatically
- Docker & Docker Compose (for demo lab)

## Hosting under a URL subpath

The published images support a runtime URL prefix without rebuilding the frontend.
The default is `/`. Set the **same** `DASHA_BASE_PATH=/dasha` on the frontend and
backend containers. The backend also accepts `base_path: /dasha` in `dasha.yaml`;
non-empty `DASHA_BASE_PATH` takes precedence; an empty variable is treated as unset.
Use `/` to explicitly select root. An optional trailing slash is normalized.
Nested paths such as `/tools/dasha` are supported. Segments may contain ASCII
letters, digits, `.`, `_`, `~` and `-`; empty segments, `.`/`..`, encoded paths,
query strings, fragments and full URLs are rejected. The first segment must not be
`api`, `auth` or `mcp`; these names are reserved for internal routes.

With Helm, set `config.base_path: /dasha`: the chart supplies both containers,
updates frontend probes, and scopes Ingress/HTTPRoute matches to the prefix.
For OIDC, set `auth.oidc.redirect_url` to the full external URL, for example
`https://example.com/dasha/auth/callback`, and register that callback and
`https://example.com/dasha/` (post-logout) at the identity provider.

The outer reverse proxy must **preserve** `/dasha` when forwarding to the frontend
nginx and pass the original `Host` and `X-Forwarded-Proto`. No response-body,
`Location` or cookie-path rewriting is needed. The frontend forwards the URI
unchanged; only the backend removes the prefix before routing and authentication.
Unprefixed internal routes remain available directly on the backend. Service-to-service
clients must connect to the backend endpoint, or use a separately configured route to it.
When a base path is configured, the frontend nginx and the chart's Ingress/HTTPRoute
expose only prefixed application paths. Direct backend access does not bypass
authentication/RBAC or configured HTTPS requirements.
`X-Forwarded-Prefix` is not trusted or used.

The frontend entrypoint renders only HTML `<base>` into its writable
`/etc/nginx/conf.d/runtime` directory and links the original static assets there;
compiled JS/CSS are unchanged. This also works with the chart's read-only rootfs
mounts. Session/state cookies and authentication/error/logout links use the prefix.
When moving an existing deployment to a different prefix, sign in again.

Image regression: `bash deploy/images/tests/subpath-smoke.sh <frontend-image>`.
To include Chromium checks, install the frontend's npm dependencies and Playwright
Chromium, then set `DASHA_SUBPATH_BROWSER=true` for that command. Browser checks mock
API/auth responses, while backend tests exercise a complete signed-token OIDC flow.
Set `CHROMIUM_PATH` to use a system Chromium binary; Firefox and WebKit are unaffected.
Set `DASHA_SUBPATH_BACKEND` to the absolute path of a statically built
`backend/internal/http/testdata/subpath-backend` binary to also test real nginx → backend
requests, URI/query/body preservation, RBAC and unprefixed internal routes. CI builds
and supplies this routing fixture. Reserved prefixes are tested as invalid inputs.
With the fixture enabled, smoke tests wait for both frontend HTML and an authenticated
API response before running assertions; a readiness timeout reports the container logs.

## Monitoring role

Dasha only reads the monitored databases and changes nothing in them; the one exception, resetting
query statistics, is off by default. The role it connects as has to be allowed to connect to every
monitored database; with `pg_monitor` it sees the statements of the other roles too:

```sql
CREATE ROLE monitoring_user LOGIN PASSWORD 'secret';
GRANT pg_monitor TO monitoring_user;
GRANT CONNECT ON DATABASE myapp TO monitoring_user;
```

`pg_stat_statements` (`pgpro_stats` on Postgres Pro) belongs in `shared_preload_libraries` and has
to be created in one database of the instance — its contents cover the whole instance, and Dasha
reads them through whichever database carries the extension, in whatever schema it sits:

```sql
CREATE EXTENSION IF NOT EXISTS pg_stat_statements;
```

`pg_monitor` carries `pg_read_all_stats`. A role without it reads `pg_stat_statements` with neither
the identifier nor the text of the statements of other users: the query report and the Top 10
panels then hold the statements of the monitoring role alone, and say so above the tables. The
Activity page likewise sees only the role's own sessions.

Beyond `pg_monitor`, the sequence-exhaustion check reads `last_value` and needs
`GRANT SELECT ON ALL SEQUENCES IN SCHEMA public TO monitoring_user`; the schema-lint page names
the grant on the rows it had to skip. Column statistics and the reset of query statistics have
their own recipes below.

### Column statistics without access to the tables

`pg_catalog.pg_stats` returns a row only for the columns the reading role may select, and
`pg_monitor` opens no user tables: without `SELECT` on them the table pages, index bloat and the
index recommendations come back without column statistics. Where the tables have to stay closed, a
superuser creates a view over `pg_statistic` and Dasha reads that instead:

```sql
CREATE SCHEMA IF NOT EXISTS monitoring;

CREATE VIEW monitoring.pg_stats AS
SELECT n.nspname     AS schemaname,
       c.relname     AS tablename,
       a.attname     AS attname,
       s.stainherit  AS inherited,
       s.stanullfrac AS null_frac,
       s.stawidth    AS avg_width,
       s.stadistinct AS n_distinct
FROM pg_catalog.pg_statistic s
    JOIN pg_catalog.pg_class c ON c.oid = s.starelid
    JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
    JOIN pg_catalog.pg_attribute a ON a.attrelid = c.oid AND a.attnum = s.staattnum
WHERE NOT a.attisdropped;

GRANT USAGE ON SCHEMA monitoring TO monitoring_user;
GRANT SELECT ON monitoring.pg_stats TO monitoring_user;
```

```yaml
pg_stats_view: monitoring.pg_stats
```

The view reads `pg_statistic` as its owner, which is what opens the statistics to a role that may
not read the tables — so a superuser has to create it, and on PostgreSQL 15 and newer it must not
carry `security_invoker = true`. A view over `pg_catalog.pg_stats` gives nothing: the filter inside
it asks about the privileges of the caller. `pg_statistic` is per database, so the view belongs in
every monitored database.

The columns `schemaname`, `tablename`, `attname`, `null_frac`, `n_distinct` and `avg_width` are
required; `inherited` is optional and lets the index recommendations prefer the inherited
statistics of a partitioned table. The name is taken as written and has to be an unquoted
`schema.name`. Dasha probes the view on first use and falls back to `pg_catalog.pg_stats` with a
warning in the log when it is unreadable or short of a column.

Data values stay out of it: the view carries the share of nulls, the width and the number of
distinct values of a column, not the most common values and histogram bounds `pg_stats` exposes.

### Resetting query statistics without a superuser

The reset button calls `pg_stat_statements_reset()` — `pgpro_stats_statements_reset()` on Postgres
Pro — in the database the statistics are read through, and it drops the statistics of the whole
instance. Where the monitoring role has no `EXECUTE` on that function, a superuser owns a wrapper
and Dasha calls the wrapper instead:

```sql
CREATE SCHEMA IF NOT EXISTS monitoring;
GRANT USAGE ON SCHEMA monitoring TO monitoring_user;

CREATE FUNCTION monitoring.reset_pgss() RETURNS void
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, pg_temp AS $$
BEGIN
    PERFORM public.pg_stat_statements_reset();
END;
$$;

REVOKE EXECUTE ON FUNCTION monitoring.reset_pgss() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION monitoring.reset_pgss() TO monitoring_user;
```

```yaml
enable_query_stats_reset: true
pgss_reset_function: monitoring.reset_pgss
```

The wrapper belongs in the database that holds the extension, and the call inside it carries the
schema `pg_stat_statements` was installed in — `public` above. `PUBLIC` must have no `CREATE` on
that schema: `REVOKE CREATE ON SCHEMA public FROM PUBLIC` (the default since PostgreSQL 15), or
install the extension in a schema only a superuser can create in. Dasha calls the function as
`SELECT monitoring.reset_pgss()`, without arguments and discarding the result, so the return type
is free. The name has to be an unquoted `schema.name`; an invalid one is ignored with a warning and
the function of the extension is called. Without `enable_query_stats_reset` the button is not shown
at all.

## Configuration file

Create `dasha.yaml` (searched in `.`, `$HOME/.dasha/`, `/etc/dasha/`):

```yaml
debug: false
# pg_stats_view: monitoring.pg_stats  # see "Column statistics without access to the tables"
clusters:
  - name: production
    username: monitoring_user
    password: secret
    port: 5432
    databases:
      - myapp
    hosts:
      - pg-master.example.com
      - pg-replica-1.example.com

  - name: staging
    username: monitoring_user
    password: secret
    databases:
      - myapp
    hosts:
      - pg-staging.example.com
```

## HTTP timeouts

An API request has 30 seconds by default. On some installations the pg_stat_statements pages do not make it: up to PostgreSQL 17 every `IN ($1, …, $N)` with a different list length is a separate entry, and the view grows to tens of thousands of rows. Raise the timeouts along the whole request path:

1. Backend, the `http_server` section of `dasha.yaml` (`config.http_server` in Helm). Each value is `1s` to `10m`; the defaults are shown:

   ```yaml
   http_server:
     read_timeout: 30s         # reading the request: headers and body
     read_header_timeout: 10s
     write_timeout: 30s        # write deadline, counted from the request headers to the end of the response
     idle_timeout: 30s
   ```

   A long page needs a larger `write_timeout`: the database query runs inside it. `read_timeout` covers only reading the request and does not bound the query. `write_timeout` is a deadline for writing to the socket: after it a response write fails, but a query that is still running is not interrupted, and the client keeps waiting until the backend attempts the write or a proxy in front gives up. The HTTP timeouts do not cancel the query. Dasha cancels it when the client closes the connection, for example when nginx gives up after `proxy_read_timeout`. PostgreSQL may abort it earlier on its own `statement_timeout` (set on the instance, database or role); then raising the HTTP timeouts does not help. When `write_timeout` is shorter than `read_timeout`, the backend logs a warning at startup: a slow request body can leave no time to write the response.

2. nginx in the frontend image: the `API_PROXY_READ_TIMEOUT` environment variable (`frontend.proxyReadTimeout` in Helm), `30s` by default. It sets `proxy_read_timeout` for `/api/` and must be at least `write_timeout`.

3. The proxy in front of Dasha. ingress-nginx has its own `proxy-read-timeout`, 60 seconds by default; raise it with the `nginx.ingress.kubernetes.io/proxy-read-timeout` and `proxy-send-timeout` annotations in `ingress.annotations`. They apply only to the Ingress the chart renders with `ingress.enabled: true`; an Ingress managed outside the chart needs the same annotations set on it. With Gateway API it is `timeouts.request` on the HTTPRoute or a policy of the implementation.

Helm example for a page that may take up to two minutes:

```yaml
config:
  http_server:
    write_timeout: 2m
frontend:
  proxyReadTimeout: 150s
ingress:
  enabled: true
  annotations:
    nginx.ingress.kubernetes.io/proxy-read-timeout: "180"
    nginx.ingress.kubernetes.io/proxy-send-timeout: "180"
```

## Dasha's own metrics

Dasha serves its own Prometheus metrics on a separate port, on by default:

```yaml
telemetry:
  metrics:
    enabled: true   # default
    listen: ":9090" # default; dasha autosnapshot uses ":9091"
```

The block applies to both `dasha` and `dasha autosnapshot`. With `listen` unset the two processes use
different ports and can share a host. With it set, both get the same address, so override it for one of them
with the environment variable. The port must differ from the API port (8000).

Environment variables take precedence over the file: `DASHA_TELEMETRY_METRICS_ENABLED` (`true`/`false`) and
`DASHA_TELEMETRY_METRICS_LISTEN`. The Helm chart sets the port through them.

Metric catalog, dashboard and keeping the port private: [Dasha's own metrics](monitoring.md).

## Yandex MDB Service Discovery (optional)

```yaml
discovery:
  yandex_mdb:
    type: yandex-mdb
    config:
      authorized_key: /path/to/service-account-key.json
      folder_id: "b1g..."
      user: "monitoring_user"
      password: "secret"
      refresh_interval: 5m  # default 5m, min 1m
      clusters:
        - name: "prod-.*"       # regex filter
          exclude_name: "test"
          exclude_db: "system_db"
```

`refresh_interval` takes a duration (`5m`, `90s`) in every discovery type. A bare number is read as
minutes, so older configs (`refresh_interval: 5`) keep working. A positive value below `1m` is raised to `1m`
with a warning. Zero, a negative value or an unset key gives the default `5m`.

## Database discovery inside a cluster (optional)

Instead of listing `databases` by hand, Dasha can ask the cluster itself and keep the list current —
a database created after startup shows up within `refresh_interval`, a dropped one disappears
together with its connections:

```yaml
discovery:
  onprem_prod:                    # entry name = cluster name (lower-case)
    type: postgres
    config:
      hosts: [pg-01.local, pg-02.local]   # primary and replicas
      port: 5432                  # default 5432
      user: dasha
      password: secret            # or password_from_env: DASHA_PG_PASSWORD
      bootstrap_db: postgres      # database the discovery query connects to
      refresh_interval: 5m        # default 5m, min 1m
      db: ".*"                    # regex filter
      exclude_db: "(template.*)"
```

Databases the role may not connect to are simply left out. Templates and databases with connections
disabled are never listed. Hosts are tried in order and the one that answered is preferred next
time, so a single unreachable host costs nothing; while no host answers, the previously discovered
list is kept.

Dasha opens one connection pool per host and database, so on a cluster with dozens of databases
narrow the list with `db` / `exclude_db` and check `db_pool.max_conns`.

## Patroni clusters from etcd or Consul (optional)

Dasha reads the keys Patroni keeps in its DCS and turns every Patroni cluster (scope) into a Dasha
cluster: the members become hosts, the databases are listed from PostgreSQL as with `type: postgres`.
A cluster created or removed in Patroni, a replica added or lost, a database created or dropped —
all show up within `refresh_interval`. Dasha only reads the DCS and never writes to it.

```yaml
discovery:
  etcd:
    type: patroni
    config:
      dcs: etcd3                  # etcd3 | consul
      namespace: /service         # Patroni "namespace", default /service
      etcd3:
        endpoints: [https://etcd-1:2379, https://etcd-2:2379]
        username: dasha_ro
        password_from_env: DASHA_ETCD_PASSWORD
        tls:                      # optional; https:// endpoints use TLS anyway
          ca_file: /etc/dasha/etcd-ca.pem
          cert_file: /etc/dasha/etcd-client.pem   # client certificate, optional
          key_file: /etc/dasha/etcd-client.key
      scope: ".*"                 # regex over scope names
      exclude_scope: "test-.*"
      refresh_interval: 5m        # default 5m, min 1m
      # PostgreSQL side, shared by every scope
      user: dasha
      password_from_env: DASHA_PG_PASSWORD
      port: ""                    # empty: the port from each member's conn_url
      bootstrap_db: postgres
      db: ".*"
      exclude_db: "(template.*)"
      overrides:                  # per scope, by exact scope name
        billing:
          user: dasha_billing
          password_from_env: DASHA_BILLING_PASSWORD
          db: "^app$"
  consul:
    type: patroni
    config:
      dcs: consul
      consul:
        address: https://consul.local:8501
        datacenter: dc2           # empty: the agent's datacenter
        token_from_env: DASHA_CONSUL_TOKEN
        tls: { ca_file: /etc/dasha/consul-ca.pem }
      user: dasha
      password_from_env: DASHA_PG_PASSWORD
```

- **Cluster names.** A cluster is named after its scope. With two or more `type: patroni` entries
  the name gets the entry name in front (`etcd_alpha`, `consul_alpha`), so the same scope in two DCS
  does not clash. Entries of other types do not count: adding a `yandex-mdb` folder never renames
  Patroni clusters. A name already taken by a static cluster or another source is skipped with a
  warning.
- **Hosts.** Each member becomes a host, addressed by the host and port of its `conn_url`
  (`conn_kwargs` when `conn_url` is empty). The host selector shows the member name next to the
  address. Members of one scope on one machine with different ports are named `host:port`. A
  member with no usable address (a unix socket, an empty host, an unparseable value) is skipped
  with a warning. A scope with no member left is not published as a cluster.
- **Membership** follows the member keys only: a stopped member disappears once its key expires
  (Patroni `ttl`), a switchover changes nothing. Roles and tags are not read.
- **Databases** are listed per scope, up to 8 scopes at a time, starting with the member that
  answered last time. When no member answers, the last known list is kept, or the cluster is
  shown without databases.
- **Overrides** replace single settings of one scope: a password without a user keeps the entry
  user, and the other way round. `password` and `password_from_env` count as one setting.
  Override keys match scope names case-insensitively. A scope with a dot in its name
  (`pg.prod`) cannot be overridden: the config loader splits such keys into nested ones.
- **Standby clusters.** A Patroni standby cluster (`standby_cluster` in its dynamic config) is
  linked to the cluster it replicates from: first by the PostgreSQL system identifier both keep in
  `<scope>/initialize`, so a standby pointed at a VIP or a load balancer is still matched; failing
  that, by the `standby_cluster` host and port equal to a member's address. The Summary and
  Replication pages show the link both ways.
- **DCS outages.** When the DCS does not answer, the cycle fails with a warning and the clusters
  stay as they were. An empty namespace is a valid answer: the clusters are removed.
- Citus groups (`<scope>/<group>/members/…`) are not supported.

Read-only access to the DCS:

```bash
# etcd v3
etcdctl role add dasha_ro
etcdctl role grant-permission dasha_ro --prefix=true read /service/
etcdctl user add dasha_ro
etcdctl user grant-role dasha_ro dasha_ro
```

```hcl
# Consul ACL policy for the dasha token
key_prefix "service/" {
  policy = "read"
}
```

Consul does not refuse a token without `read` on the namespace: it hides the keys. Dasha treats
such an answer as an error, so a missing ACL rule does not look like "all clusters removed".

On the PostgreSQL side the role is the same as for static clusters (see
[Monitoring role](#monitoring-role)); create it on the primary of each cluster and allow it in
`pg_hba` through the Patroni config (`postgresql.pg_hba`), otherwise discovery finds the hosts but
not the databases.

## Metrics from several VictoriaMetrics instances (optional)

When Health Score reads metrics from several VictoriaMetrics instances, a cluster is bound to its
own with `metrics_datasource`: in `clusters[]` for a static cluster, in the `discovery` entry next
to `type` for discovered ones. An entry's binding applies to all of its clusters.

```yaml
clusters:
  - name: billing
    metrics_datasource: onprem
    hosts: [pg-billing-1.dc.local, pg-billing-2.dc.local]

discovery:
  dc-patroni:
    type: patroni
    metrics_datasource: onprem
    config: { … }
```

The value is a name from `health_score.metrics.datasources`, or `default`. Without the field the
cluster is read from the default datasource. A reference to an undefined datasource stops startup.
The datasources themselves, the selection order and what happens when one of them is down are
described in the [Health Score README](../../README-health-score.md#several-victoriametrics-instances).

## Log Search (optional)

The `/logs` page reads an existing log store; Dasha never collects or parses logs itself. For clusters
discovered via Yandex MDB it works out of the box (it reuses the discovery service-account key). Every
other cluster reads from a source declared in `log_search.sources` and referenced by name.

```yaml
log_search:
  max_scan: 5000          # max records scanned per search
  max_page_size: 1000     # upper bound for page_size
  timeout_seconds: 30     # upstream read timeout
  pushdown: true          # hand the message, database and user filters to the store and allow word search; false filters on the Dasha side only
  rate_limit:             # per user (per IP when anonymous); rps <= 0 disables
    requests_per_second: 0.0333   # 1 request per 30s
    burst: 10
  admin_rate_limit:
    requests_per_second: 0.2      # 1 request per 5s
    burst: 20
```

### OpenSearch sources

The server must write `log_destination = jsonlog` (PostgreSQL 15+) or `csvlog`, and the delivery
pipeline must keep the fields intact — an index holding the raw log line is not supported.

```yaml
log_search:
  default_source: main          # serves every cluster that names no source
  sources:
    main:
      type: opensearch
      addresses: ["https://os-1.example.net:9200"]
      auth:
        kind: basic             # none | basic | api_key
        user: dasha
        password_from_env: OS_PASSWORD
      tls:
        ca_file: /etc/dasha/os-ca.pem
        insecure_skip_verify: false
      batch_size: 1000          # records per upstream request
      max_boundary_ids: 10000   # cursor stops past this many records at one timestamp;
                                # never below batch_size, never above the index
                                # max_result_window
      rate_limit:               # overrides the global limits for this source
        requests_per_second: 1
        burst: 20
      streams:
        postgresql:
          index: "pg-logs-{{ .Cluster }}-*"
          selector:             # extra term filter when one index holds the whole fleet
            cluster: "{{ .Cluster }}"
          field_map:
            preset: jsonlog     # jsonlog | csvlog | odyssey | pgbouncer | none
            timestamp: "@timestamp"
            host: host.name
            host_match: suffix  # exact (default) or suffix, when the index holds FQDNs
            keyword_fields:     # exact-match field of a field the store analyzes
              error_severity: error_severity.keyword
              host.name: host.name.keyword
        pooler:
          index: "pgbouncer-logs-*"
          field_map:
            preset: pgbouncer
            timestamp: "@timestamp"
            host: host.name
            severities: [NOISE, LOG, WARNING, ERROR, FATAL]  # narrows the preset vocabulary
            mask: [msg, query]  # extra fields to sanitize; text is always masked

clusters:
  - name: prod
    log_source: main
```

In the Helm chart the CA is attached as a backend volume, and the mount path goes into `ca_file`:

```yaml
# values.yaml; kubectl create secret generic dasha-os-ca --from-file=ca.pem=os-ca.pem
backend:
  extraVolumes:
    - name: os-ca
      secret:
        secretName: dasha-os-ca
  extraVolumeMounts:
    - name: os-ca
      mountPath: /etc/ssl/opensearch   # ca_file: /etc/ssl/opensearch/ca.pem
      readOnly: true
```

In the chart `/etc/dasha` is taken by the ConfigMap holding `dasha.yaml`: the certificate volume
mounts elsewhere.

Binding order: the cluster's `log_source`, then the built-in Yandex MDB source for clusters
discovered there, then `default_source`. A source named in `log_source` must be declared in
`sources`, and a source may only declare the `postgresql` and `pooler` streams; both are checked at
startup. The name `yandex-mdb` belongs to the built-in source. With any `auth.kind` but `none` every
address must start with `https://`, and `tls.insecure_skip_verify` is rejected.

`{{ .Cluster }}` is the only substitution; it expands in the index pattern, in `query` and in the
values of `selector` and `stream_selector`.
The host is not substituted: a search without a host filter has none, so a host-dependent index would
resolve to nothing.

### VictoriaLogs sources

A stream is addressed by a LogsQL expression. The delivery agent must split
the record into fields; a whole log line in `_msg` is not supported.

```yaml
log_search:
  sources:
    vlogs:
      type: victorialogs
      addresses: ["https://vlogs.example.net:9428"]
      auth:
        kind: bearer            # none | basic | api_key | bearer
        token_from_env: VL_TOKEN
      tenant:                   # 0/0 by default
        account_id: 12
        project_id: 34
      batch_size: 1000          # records per request
      max_boundary_ids: 1000    # records of one timestamp the cursor remembers
      streams:
        postgresql:
          stream_selector:      # -> {cluster="prod"}
            cluster: "{{ .Cluster }}"
          selector:             # -> "app":="postgres"
            app: postgres
          query: '*'            # extra LogsQL expression
          field_map:
            preset: jsonlog
            timestamp: _time
            text: _msg
            host: host

clusters:
  - name: prod
    log_source: vlogs
```

One of `query`, `selector` or `stream_selector` must be set: a source without a filter serves the
logs of the whole fleet under the name of one cluster. `index` is rejected in a VictoriaLogs stream,
and so are `query` and `stream_selector` in an OpenSearch one. Both are checked at startup.


### Common to external sources

A preset fills in the field names of a known log format, and any field overrides it. `timestamp` and
`host` are never part of a preset — PostgreSQL writes neither, the delivery agent names them — so both
must be set. Severity and host are the only filters pushed down to the store; message, database and
user substrings are matched by Dasha, so a `text` field analyzed by the store still behaves the way
the search box promises. In OpenSearch severity, host and selector fields are matched exactly, so
they must be indexed as `keyword`; when the store analyzes one of them instead — the default dynamic mapping does —
name its exact-match counterpart in `keyword_fields`, otherwise the filter matches nothing. The check
endpoint below reports the type of every mapped field.

`query_id` is optional. The `jsonlog` and `csvlog` presets bind it to the field of that name, which
PostgreSQL fills when `compute_query_id` is on; `odyssey` and `pgbouncer` leave it unset. A stream
whose records lack the field still searches, and the check endpoint lists the role among the missing
ones.

`sql_state` is optional too: `csvlog` binds it to `sql_state_code`, `jsonlog` to `state_code`. The log
insights summary assigns an event its category by the SQLSTATE code first and by the message text only
after that.

`severities` lists the levels one stream accepts, in the casing the store holds them: the search
rejects any other value and the log page offers exactly this list in its level filter. Every preset
brings its own — upper-case PostgreSQL levels for `jsonlog` and `csvlog`, lower-case for `odyssey`,
`NOISE, DEBUG, LOG, WARNING, ERROR, FATAL` for `pgbouncer`.

The `text` field is always masked: its value passes through the query sanitizer before it leaves the
backend. `mask` adds the other free-text fields. When `text` sits in a nested object
(`text: pg.message`), a mask entry without a dot covers both names: `detail` masks `detail` and
`pg.detail`.

A stream a source does not declare is unavailable: the API answers 501 and the UI hides the switch.

`GET /api/logs/check?cluster_name=…&service_type=…` (admin only) probes a source: the resolved target
— an index name or a LogsQL expression — how many records the last hour holds, which mapped fields
exist, which are missing, and one masked sample record.

### Log insights

`GET /api/logs/insights` reads a cluster's logs for the selected interval and returns two summaries:
event counts by category (locks, checkpoints, autovacuum, errors and more) and the `auto_explain`
plans, grouped by query and plan shape. The logs come from the same source as the log search, with
the same `timeout_seconds` and `rate_limit`. The global `log_insights` block limits a single request:

```yaml
log_insights:
  enabled: true           # false answers 404
  max_records: 50000      # records read per request
  max_bytes: 67108864     # bytes read per request
  max_plan_bytes: 2097152 # a larger plan is counted but not parsed
  max_plans: 5000         # plans parsed per request
  compare_rate_limit:     # GET /api/logs/plans/compare, per user
    requests_per_second: 0.016
    burst: 3
  index_advisor_evidence: false  # back index candidates with plans from the log
```

If a limit is reached before the end of the interval, the response says which part of the interval
the summary covers: the latest records for VictoriaLogs, the earliest for OpenSearch. If `max_plans`
runs out first, the plans cover a shorter part than the categories.

`GET /api/logs/plans` returns the plans alone, over the whole interval or for one `query_id`. The log
store is handed a narrowing filter: the level `auto_explain` writes with, then the statement id, then
the word `plan`. The level is sent only when `auto_explain.log_level` was read from every host the
scan covers. The `narrowed_by` field of the response lists what the store executed itself; a filter
it cannot run is not sent, and Dasha reads a wider window instead. The records the store
returns are filtered on the Dasha side regardless. A log stream without a `query_id` role answers 400
to a request for one; `GET /api/logs/check` shows which roles are missing.

With `index_advisor_evidence: true`, a candidate in the index recommendation report comes with the
number of plans over the last hour that read its table sequentially, the time those nodes spent and
the rows their filters discarded. A candidate no such plan was found for and a candidate whose plans
were never read are two different answers in the response: the second is no argument against the
index. A window auto_explain wrote no plan to is the second answer, not the first. A plan that
misestimated the rows of that table raises the `stale_statistics` warning — `ANALYZE` first, the
index after. The depth of the window is `index_advisor.evidence_window` (`1h` by default). Off by default: with it on, the latency of the report depends on the log store.

`GET /api/logs/plans/compare` reads two intervals and lists the statements that got
worse: a plan shape the baseline interval did not hold, an index it read and the current one does
not, a p95 at least twice as high, or at least 5 times as many slow runs per unit of time. The p95
counts only where the costliest shape of each interval holds at least 20 plans; the number of runs,
only where the current interval holds at least 20 plans of the statement and the baseline one was read
in full. Statements with plans in the current interval only come apart, in `only_in_current`: the 10
costliest at most, and how many there are in all. When the baseline interval was read only in part or
holds no parsed plan, `skipped_reason` comes instead of the list. The
durations of each side are those of the shape that took the most time in that interval, and the ratio
of two truncated intervals is marked `partial`. The current interval comes from `from` and `to`, or
from a stored scan named in `scan_id`; the baseline interval is read only when the current one found
a plan, and with `scan_id` it is read for the host the stored scan covers — a `host` naming another
one answers 400. One request costs two reads of the log store: it counts against the `rate_limit` of
its source like every other log endpoint, and against `compare_rate_limit` besides. Both reads
together stay within the `timeout_seconds` of a single one.

The `configuration` block of the response carries what Dasha read from `pg_settings` of one host,
named in `instance`: whether `auto_explain` is loaded, its `auto_explain.log_min_duration`,
`auto_explain.log_analyze`, `auto_explain.log_format`, `auto_explain.log_level`, and
`compute_query_id`. A cluster that did not answer leaves the block out, and the scan runs anyway.

Plans reach the log when `auto_explain` is loaded through `shared_preload_libraries` and
`auto_explain.log_format` is `text` or `json`. Only queries slower than
`auto_explain.log_min_duration` make it into the summary. Plan checks based on actual row counts and
timings need `auto_explain.log_analyze = on`. Tying a plan to a statement needs
`compute_query_id = on` and a `query_id` role on the log stream. Plans are masked for credentials
only, as in the log search; query literals stay as they are.

A large plan may never reach Dasha. VictoriaLogs drops lines longer than `-insert.maxLineSizeBytes`
(256 KiB by default, 2 MB at most), and the Fluent Bit `tail` input with `Skip_Long_Lines` on skips
lines longer than `Buffer_Max_Size`. If the delivery agent truncates long lines, a text plan arrives
without its end and a json plan fails to parse.

With snapshot storage configured (`storage.dsn`), every scan is stored as a snapshot and the
response carries `scan_id`. `GET /api/logs/scans/{scan_id}` repeats the same numbers,
`.../groups` lists every plan group — the summary itself carries the top ones only — and
`.../groups/{ord}` hands out one plan tree. None of them reads the log source again, so refining a
summary costs nothing and cannot disagree with it. Without storage the three endpoints answer 501
and the summary carries no `scan_id`.

The auto-snapshot daemon empties the snapshots once a day, the first time on start: a `scan_id`
lives a day at most, after which it answers 404 and the client scans again. Without a running
daemon the tables `log_insights_scans` and `log_insights_groups` are never cleared. Query literals
are not masked in a stored plan and are readable by any viewer until the cleanup.

## Activity & Waits (optional)

The Activity page works without configuration. The global `activity` block:

```yaml
activity:
  window_minutes: 60   # minutes of samples the page keeps in the browser, 5–240
  sample_timeout: 1s   # limit of one pg_stat_activity read, 200ms–10s
  max_sessions: 2000   # sessions read per sample, 100–20000
```

One host's sample is shared by every tab and MCP call: each Dasha instance reads
`pg_stat_activity` at most once per second. A sample that misses `sample_timeout` is drawn as a
gap. With more sessions than `max_sessions` the page warns that the numbers are a lower bound.

Statements are grouped by `query_id` when the server computes it: `compute_query_id = on`, or
`auto` with `pg_stat_statements` or `pgpro_stats` in `shared_preload_libraries`. Without it the grouping is
approximate.

## Index recommendations (optional)

The index recommendation report needs no configuration. The global `index_advisor` block bounds the
work and the shape of the candidates:

```yaml
index_advisor:
  enabled: true            # false answers 404
  max_queries: 500         # statements read per report, by total time descending
  max_query_bytes: 102400  # a longer statement is not parsed
  max_candidates: 50       # candidates in the report
  max_index_columns: 3     # columns in a candidate key; 4 is the ceiling
  min_table_rows: 10000    # a smaller table yields no candidate
  parse_cache_size: 1000   # parsed statements kept between reports
  timeout: 60s             # bounds one report
  evidence_window: 1h      # window the logged plans behind a candidate are read over
```

`evidence_window` is read only with `log_insights.index_advisor_evidence` on. The MCP server asks for
this report with its own `--slow-timeout` (`90s` by default): raised above it, `timeout` never applies,
because the MCP call gives up first.

## Schema Checks (optional)

The `/schema-lint` page works without configuration. The global `schema_lint` block silences checks and
schemas, and tunes the sequence thresholds:

```yaml
schema_lint:
  disabled_checks: [uuid_in_non_uuid_type]   # never run these
  enabled_checks: [relation_without_fk]      # opt-in for checks that are off by default
  ignore_schemas: ["_timescaledb*", "cron"]  # glob masks; system schemas are always excluded
  sequence_thresholds:                       # percent of values still free
    error: 5
    warning: 10
    notice: 20
  sequence_cache_ttl: 15m                    # TTL of the worst-sequence value the health score reads
```

Two more optional subsystems are configured in the same file but documented separately:

- authentication and personal access tokens — [auth.md](auth.md)
- snapshot storage and auto-snapshots — [autosnapshot.md](autosnapshot.md)
