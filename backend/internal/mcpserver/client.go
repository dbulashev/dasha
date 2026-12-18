package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/dbulashev/dasha/gen/apiclient"
	"github.com/dbulashev/dasha/internal/logs/pattern"
	"github.com/google/uuid"
	"go.uber.org/zap"
)

// DashaClient is a thin, identity-passthrough wrapper over the generated Dasha
// API client: every call forwards the caller's token as the X-API-Key header.
type DashaClient struct {
	api   *apiclient.ClientWithResponses
	token string // the identity bound to this client (stdio default, or per-request via withToken)
	// slowAPI carries the same identity on a longer deadline, for the reports
	// Dasha builds on demand (index_advisor, table bloat) rather than serving from a cache.
	slowAPI *apiclient.ClientWithResponses
	logger  *zap.Logger

	maxResultBytes int
}

// NewDashaClient builds a client against the configured Dasha API.
func NewDashaClient(cfg Config) (*DashaClient, error) {
	cfg = cfg.withDefaults()

	rt := instrumentedTransport{inner: http.DefaultTransport}

	hc := &http.Client{Transport: rt, Timeout: cfg.Timeout, CheckRedirect: refuseCrossOriginRedirect} //nolint:exhaustruct

	api, err := apiclient.NewClientWithResponses(cfg.DashaURL, apiclient.WithHTTPClient(hc))
	if err != nil {
		return nil, fmt.Errorf("mcp: build dasha client: %w", err)
	}

	slowHC := &http.Client{Transport: rt, Timeout: cfg.SlowTimeout, CheckRedirect: refuseCrossOriginRedirect} //nolint:exhaustruct

	slowAPI, err := apiclient.NewClientWithResponses(cfg.DashaURL, apiclient.WithHTTPClient(slowHC))
	if err != nil {
		return nil, fmt.Errorf("mcp: build dasha client: %w", err)
	}

	return &DashaClient{
		api:            api,
		slowAPI:        slowAPI,
		token:          cfg.Token,
		logger:         cfg.Logger,
		maxResultBytes: cfg.MaxResultBytes,
	}, nil
}

// refuseCrossOriginRedirect stops a redirect that leaves the origin of the
// original request: net/http strips only Authorization and Cookie across
// origins, so X-API-Key would otherwise be replayed to the host the redirect
// names.
func refuseCrossOriginRedirect(req *http.Request, via []*http.Request) error {
	if len(via) == 0 {
		return nil
	}

	orig := via[0].URL
	if req.URL.Scheme != orig.Scheme || req.URL.Host != orig.Host {
		return fmt.Errorf("mcp: refusing redirect to %s://%s: it would carry X-API-Key off %s://%s",
			req.URL.Scheme, req.URL.Host, orig.Scheme, orig.Host)
	}

	return nil
}

// withToken returns a shallow copy bound to a specific token, sharing the
// underlying HTTP client. Used in HTTP mode to give each request its own
// identity (per-user passthrough) without rebuilding the API client. An empty
// token keeps the configured default (the DASHA_MCP_TOKEN fallback) rather than
// clearing it, so header-less clients fall back to that identity as documented.
func (d *DashaClient) withToken(token string) *DashaClient {
	if token == "" {
		return d
	}

	c := *d
	c.token = token

	return &c
}

// protoCtxKey carries the scheme the caller reached this server with, from the
// inbound MCP request to the outbound Dasha call.
type protoCtxKey struct{}

// withForwardedProto binds the caller's scheme to ctx, so the outbound call
// reports the scheme of the original client rather than of this hop.
func withForwardedProto(ctx context.Context, proto string) context.Context {
	return context.WithValue(ctx, protoCtxKey{}, proto)
}

func forwardedProtoFrom(ctx context.Context) string {
	p, _ := ctx.Value(protoCtxKey{}).(string)

	return p
}

// normalizeProto reduces an X-Forwarded-Proto value to "http", "https" or "".
// Only the first entry is read (proxies append, left to right, so the first is
// the original client) and anything else is dropped — the value is forwarded to
// Dasha, and only these two mean anything to it.
func normalizeProto(v string) string {
	first, _, _ := strings.Cut(v, ",")

	switch strings.ToLower(strings.TrimSpace(first)) {
	case "https":
		return "https"
	case "http":
		return "http"
	default:
		return ""
	}
}

// editor injects this client's token as X-API-Key: the stdio single identity, or
// the per-request identity bound by withToken in HTTP mode. It also forwards the
// caller's scheme as X-Forwarded-Proto — auth.require_https refuses a request it
// cannot see as HTTPS, and this hop is plain HTTP.
func (d *DashaClient) editor(ctx context.Context) apiclient.RequestEditorFn {
	proto := forwardedProtoFrom(ctx)

	return func(_ context.Context, req *http.Request) error {
		if d.token != "" {
			req.Header.Set("X-API-Key", d.token)
		}

		if proto != "" {
			req.Header.Set("X-Forwarded-Proto", proto)
		}

		return nil
	}
}

// Clusters lists the configured/discovered clusters of the fleet — the entry
// point for an LLM to pick a (cluster, instance) target.
func (d *DashaClient) Clusters(ctx context.Context) ([]apiclient.Cluster, error) {
	resp, err := d.api.GetClustersWithResponse(ctx, d.editor(ctx))
	if err != nil {
		return nil, wrapErr("clusters", err)
	}

	if resp.JSON200 == nil {
		return nil, statusError("clusters", resp.HTTPResponse, resp.Body)
	}

	return *resp.JSON200, nil
}

// HealthScore returns the instance-level composite health score.
func (d *DashaClient) HealthScore(ctx context.Context, cluster, instance string) (*apiclient.HealthScore, error) {
	resp, err := d.api.GetHealthScoreWithResponse(ctx, &apiclient.GetHealthScoreParams{
		ClusterName: cluster,
		Instance:    instance,
	}, d.editor(ctx))
	if err != nil {
		return nil, wrapErr("health_score", err)
	}

	if resp.JSON200 == nil {
		return nil, statusError("health_score", resp.HTTPResponse, resp.Body)
	}

	return resp.JSON200, nil
}

// FleetHealth returns the fleet's worst instances.
func (d *DashaClient) FleetHealth(ctx context.Context, limit int) (*apiclient.HealthScoreFleet, error) {
	resp, err := d.slowAPI.GetHealthScoreFleetWithResponse(ctx, &apiclient.GetHealthScoreFleetParams{
		Limit: opt(limit),
	}, d.editor(ctx))
	if err != nil {
		return nil, wrapErr("fleet_health", err)
	}

	if resp.JSON200 == nil {
		return nil, statusError("fleet_health", resp.HTTPResponse, resp.Body)
	}

	return resp.JSON200, nil
}

// Recommendations returns the health-score recommendations; pass a non-nil
// database for the per-database drill-down.
func (d *DashaClient) Recommendations(
	ctx context.Context,
	cluster, instance string,
	database *string,
) (*apiclient.HealthScoreRecommendations, error) {
	resp, err := d.api.GetHealthScoreRecommendationsWithResponse(ctx, &apiclient.GetHealthScoreRecommendationsParams{
		ClusterName: cluster,
		Instance:    instance,
		Database:    database,
	}, d.editor(ctx))
	if err != nil {
		return nil, wrapErr("recommendations", err)
	}

	if resp.JSON200 == nil {
		return nil, statusError("recommendations", resp.HTTPResponse, resp.Body)
	}

	return resp.JSON200, nil
}

// Health-score drill-downs. Recommendations names the rule that fired and how bad
// it is; these name the objects behind it, one method per rule_id, so a caller can
// go straight from a recommendation to its evidence. A zero limit lets the API
// apply its own default (15).

// HealthTablesAutovacuumOff lists tables with autovacuum_enabled=false in their
// reloptions — the evidence for the tables_with_autovacuum_off rule.
func (d *DashaClient) HealthTablesAutovacuumOff(
	ctx context.Context,
	cluster, instance, database string,
	limit int,
) (any, error) {
	r, err := d.api.GetHealthScoreTablesAutovacuumOffWithResponse(ctx, &apiclient.GetHealthScoreTablesAutovacuumOffParams{
		ClusterName: cluster, Instance: instance, Database: database, Limit: opt(limit), Offset: nil,
	}, d.editor(ctx))
	if err != nil {
		return nil, wrapErr("tables_autovacuum_off", err)
	}

	return pick(r.JSON200, r.HTTPResponse, r.Body, "tables_autovacuum_off")
}

// HealthLowHotUpdateTables lists the tables whose UPDATEs least often take the HOT
// path (every non-HOT update rewrites every index) — evidence for the
// low_hot_update_ratio and high_newpage_update_ratio rules.
func (d *DashaClient) HealthLowHotUpdateTables(
	ctx context.Context,
	cluster, instance, database string,
	limit int,
) (any, error) {
	r, err := d.api.GetHealthScoreLowHotUpdateTablesWithResponse(ctx, &apiclient.GetHealthScoreLowHotUpdateTablesParams{
		ClusterName: cluster, Instance: instance, Database: database, Limit: opt(limit), Offset: nil,
	}, d.editor(ctx))
	if err != nil {
		return nil, wrapErr("low_hot_update_tables", err)
	}

	return pick(r.JSON200, r.HTTPResponse, r.Body, "low_hot_update_tables")
}

// HealthHighDeadRatioTables lists the tables with the most dead tuples relative to
// live ones — evidence for the high_dead_ratio rule.
func (d *DashaClient) HealthHighDeadRatioTables(
	ctx context.Context,
	cluster, instance, database string,
	limit int,
) (any, error) {
	r, err := d.api.GetHealthScoreHighDeadRatioTablesWithResponse(ctx, &apiclient.GetHealthScoreHighDeadRatioTablesParams{
		ClusterName: cluster, Instance: instance, Database: database, Limit: opt(limit), Offset: nil,
	}, d.editor(ctx))
	if err != nil {
		return nil, wrapErr("high_dead_ratio_tables", err)
	}

	return pick(r.JSON200, r.HTTPResponse, r.Body, "high_dead_ratio_tables")
}

// HealthXidWraparoundDatabases lists databases by transaction-id age — evidence for
// the transaction-id wraparound rules. Instance-wide: it takes no database.
func (d *DashaClient) HealthXidWraparoundDatabases(
	ctx context.Context,
	cluster, instance string,
	limit int,
) (any, error) {
	r, err := d.api.GetHealthScoreXidWraparoundDatabasesWithResponse(ctx, &apiclient.GetHealthScoreXidWraparoundDatabasesParams{
		ClusterName: cluster, Instance: instance, Limit: opt(limit), Offset: nil,
	}, d.editor(ctx))
	if err != nil {
		return nil, wrapErr("xid_wraparound_databases", err)
	}

	return pick(r.JSON200, r.HTTPResponse, r.Body, "xid_wraparound_databases")
}

// HealthHorizonBlockingSessions lists the sessions holding back the xmin horizon
// (so vacuum cannot reclaim dead tuples) — evidence for the horizon rules.
// Instance-wide: it takes no database.
func (d *DashaClient) HealthHorizonBlockingSessions(
	ctx context.Context,
	cluster, instance string,
	limit int,
) (any, error) {
	r, err := d.api.GetHealthScoreHorizonBlockingSessionsWithResponse(ctx, &apiclient.GetHealthScoreHorizonBlockingSessionsParams{
		ClusterName: cluster, Instance: instance, Limit: opt(limit), Offset: nil,
	}, d.editor(ctx))
	if err != nil {
		return nil, wrapErr("horizon_blocking_sessions", err)
	}

	return pick(r.JSON200, r.HTTPResponse, r.Body, "horizon_blocking_sessions")
}

// InstanceInfo returns server version and recovery state for an instance.
func (d *DashaClient) InstanceInfo(ctx context.Context, cluster, instance string) (any, error) {
	r, err := d.api.GetInstanceInfoWithResponse(ctx, &apiclient.GetInstanceInfoParams{
		ClusterName: cluster, Instance: instance,
	}, d.editor(ctx))
	if err != nil {
		return nil, wrapErr("instance_info", err)
	}

	return pick(r.JSON200, r.HTTPResponse, r.Body, "instance_info")
}

// TopQueriesByTime lists the top queries by total execution time. A named
// database narrows the ranking to it; without one the ranking is instance-wide.
func (d *DashaClient) TopQueriesByTime(ctx context.Context, cluster, instance, database string) (any, error) {
	r, err := d.api.GetQueriesTop10ByTimeWithResponse(ctx, &apiclient.GetQueriesTop10ByTimeParams{
		ClusterName: cluster, Instance: instance, Database: opt(database),
	}, d.editor(ctx))
	if err != nil {
		return nil, wrapErr("top_queries", err)
	}

	return pick(r.JSON200, r.HTTPResponse, r.Body, "top_queries")
}

// TopQueriesByWal lists the top queries by WAL volume.
func (d *DashaClient) TopQueriesByWal(ctx context.Context, cluster, instance, database string) (any, error) {
	r, err := d.api.GetQueriesTop10ByWalWithResponse(ctx, &apiclient.GetQueriesTop10ByWalParams{
		ClusterName: cluster, Instance: instance, Database: opt(database),
	}, d.editor(ctx))
	if err != nil {
		return nil, wrapErr("top_queries", err)
	}

	return pick(r.JSON200, r.HTTPResponse, r.Body, "top_queries")
}

// RunningQueries lists currently-running queries on a database.
func (d *DashaClient) RunningQueries(ctx context.Context, cluster, instance, database string) (any, error) {
	r, err := d.api.GetQueriesRunningWithResponse(ctx, &apiclient.GetQueriesRunningParams{
		ClusterName: cluster, Instance: instance, Database: database,
	}, d.editor(ctx))
	if err != nil {
		return nil, wrapErr("running_queries", err)
	}

	return pick(r.JSON200, r.HTTPResponse, r.Body, "running_queries")
}

// IndexesMissing lists suggested missing indexes for a database.
func (d *DashaClient) IndexesMissing(ctx context.Context, cluster, instance, database string) (any, error) {
	r, err := d.api.GetIndexesMissingWithResponse(ctx, &apiclient.GetIndexesMissingParams{
		ClusterName: cluster, Instance: instance, Database: database,
	}, d.editor(ctx))
	if err != nil {
		return nil, wrapErr("list_indexes", err)
	}

	return pick(r.JSON200, r.HTTPResponse, r.Body, "list_indexes")
}

// IndexesUnused lists never-scanned (unused) indexes for a database.
// AllHosts is forced on: idx_scan is per-instance and is NOT replicated, so an
// index idle on the primary can be serving the whole read workload on a replica.
// The cluster-wide aggregation takes max(idx_scan) across every host, so only an
// index unused EVERYWHERE is reported — recommending a DROP from the single-host
// view would break replica reads.
func (d *DashaClient) IndexesUnused(ctx context.Context, cluster, instance, database string) (any, error) {
	r, err := d.api.GetIndexesUnusedWithResponse(ctx, &apiclient.GetIndexesUnusedParams{
		ClusterName: cluster, Instance: instance, Database: database, AllHosts: opt(true),
	}, d.editor(ctx))
	if err != nil {
		return nil, wrapErr("list_indexes", err)
	}

	return pick(r.JSON200, r.HTTPResponse, r.Body, "list_indexes")
}

// UnusedIndexReport returns the cluster-wide verdict on every index: whether it can
// be dropped, and why. Takes no instance — the whole point is that one host cannot
// prove an index unused (idx_scan is not replicated), so the verdict weighs every
// host of the cluster and the statistics window behind each counter.
func (d *DashaClient) UnusedIndexReport(ctx context.Context, cluster, database string, limit int) (any, error) {
	r, err := d.api.GetIndexesUnusedReportWithResponse(ctx, &apiclient.GetIndexesUnusedReportParams{
		ClusterName: cluster, Database: database, Limit: opt(limit), Offset: nil,
	}, d.editor(ctx))
	if err != nil {
		return nil, wrapErr("unused_index_report", err)
	}

	return pick(r.JSON200, r.HTTPResponse, r.Body, "unused_index_report")
}

// IndexAdvisor returns the index candidates for one database, derived from the
// workload of every host of the cluster. Takes no instance: pg_stat_statements
// is per-host and is not replicated, so a single-host answer would rank the
// candidates against a load it never saw. It runs on the slow client — the
// report is built on demand, never cached — and maps both timeout outcomes
// to one retryable error.
func (d *DashaClient) IndexAdvisor(
	ctx context.Context, cluster, database string, excludeUsers []string, limit int,
) (*apiclient.IndexAdvisorReport, error) {
	r, err := d.slowAPI.GetIndexesAdvisorWithResponse(ctx, &apiclient.GetIndexesAdvisorParams{
		ClusterName:  cluster,
		Database:     database,
		ExcludeUsers: optStrings(excludeUsers),
		Limit:        opt(limit),
		Offset:       nil,
	}, d.editor(ctx))
	if err != nil {
		if isTimeout(err) {
			return nil, errAdvisorTimeout
		}

		return nil, wrapErr("index_advisor", err)
	}

	if r.JSON200 == nil && r.HTTPResponse != nil {
		switch r.HTTPResponse.StatusCode {
		case http.StatusNotFound:
			return nil, fmt.Errorf("%w on index_advisor — either the cluster/database is unknown (check "+
				"list_clusters), or the index_advisor feature is disabled in Dasha's configuration. It never "+
				"means \"no candidates\"", errNotFound)
		case http.StatusGatewayTimeout:
			return nil, errAdvisorTimeout
		}
	}

	if r.JSON200 == nil {
		return nil, statusError("index_advisor", r.HTTPResponse, r.Body)
	}

	return r.JSON200, nil
}

// errAdvisorTimeout covers both ends of the same wait: the transport deadline of
// the slow client and a 504 from Dasha's own timeout.
var errAdvisorTimeout = errors.New("dasha: the index advisor did not finish in time on index_advisor — " +
	"the report is built on demand and never cached; retry, or ask the operator to lower " +
	"index_advisor.max_queries")

// isTimeout reports whether err is a deadline rather than a refused or broken
// connection: only the former is worth retrying with a narrower workload.
func isTimeout(err error) bool {
	var ne net.Error

	return errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout())
}

// HotTables returns the stored hot-tables top for one metric class: daily
// per-host deltas summed cluster-wide, with the tail histogram and the
// coverage ratio that says how representative the top is.
func (d *DashaClient) HotTables(ctx context.Context, cluster, database, class string, limit int) (any, error) {
	params := &apiclient.GetTablesHotParams{ //nolint:exhaustruct
		ClusterName: cluster, Database: database, Limit: opt(limit),
	}

	if class != "" {
		c := apiclient.GetTablesHotParamsClass(class)
		params.Class = &c
	}

	r, err := d.api.GetTablesHotWithResponse(ctx, params, d.editor(ctx))
	if err != nil {
		return nil, wrapErr("hot_tables", err)
	}

	return pick(r.JSON200, r.HTTPResponse, r.Body, "hot_tables")
}

// HotIndexes is HotTables for indexes (classes: reads, io — PostgreSQL keeps
// no per-index write counters).
func (d *DashaClient) HotIndexes(ctx context.Context, cluster, database, class string, limit int) (any, error) {
	params := &apiclient.GetIndexesHotParams{ //nolint:exhaustruct
		ClusterName: cluster, Database: database, Limit: opt(limit),
	}

	if class != "" {
		c := apiclient.GetIndexesHotParamsClass(class)
		params.Class = &c
	}

	r, err := d.api.GetIndexesHotWithResponse(ctx, params, d.editor(ctx))
	if err != nil {
		return nil, wrapErr("hot_indexes", err)
	}

	return pick(r.JSON200, r.HTTPResponse, r.Body, "hot_indexes")
}

// IndexesUsage lists index scan statistics for a database.
func (d *DashaClient) IndexesUsage(ctx context.Context, cluster, instance, database string) (any, error) {
	r, err := d.api.GetIndexesUsageWithResponse(ctx, &apiclient.GetIndexesUsageParams{
		ClusterName: cluster, Instance: instance, Database: database,
	}, d.editor(ctx))
	if err != nil {
		return nil, wrapErr("list_indexes", err)
	}

	return pick(r.JSON200, r.HTTPResponse, r.Body, "list_indexes")
}

// TopTables lists the largest tables in a database.
func (d *DashaClient) TopTables(ctx context.Context, cluster, instance, database string) (any, error) {
	r, err := d.api.GetTablesTopKBySizeWithResponse(ctx, &apiclient.GetTablesTopKBySizeParams{
		ClusterName: cluster, Instance: instance, Database: database,
	}, d.editor(ctx))
	if err != nil {
		return nil, wrapErr("top_tables", err)
	}

	return pick(r.JSON200, r.HTTPResponse, r.Body, "top_tables")
}

// BlockedQueries lists sessions blocked on locks (and their blockers). scope
// "instance" widens the list beyond the named database; object names still
// resolve through that database's catalog.
func (d *DashaClient) BlockedQueries(ctx context.Context, cluster, instance, database, scope string) (any, error) {
	r, err := d.api.GetQueriesBlockedWithResponse(ctx, &apiclient.GetQueriesBlockedParams{
		ClusterName: cluster, Instance: instance, Database: database, Scope: opt(scope),
	}, d.editor(ctx))
	if err != nil {
		return nil, wrapErr("blocked_queries", err)
	}

	return pick(r.JSON200, r.HTTPResponse, r.Body, "blocked_queries")
}

// HealthTrend returns the health-score time series (points, seasonal baseline,
// dips) over [from, to] at the given step (seconds). Metrics-backed mode only.
func (d *DashaClient) HealthTrend(
	ctx context.Context, cluster, instance string, from, to time.Time, step int,
) (*apiclient.HealthScoreHistory, error) {
	r, err := d.api.GetHealthScoreHistoryWithResponse(ctx, &apiclient.GetHealthScoreHistoryParams{
		ClusterName: cluster, Instance: instance, From: from, To: to, StepSeconds: &step,
	}, d.editor(ctx))
	if err != nil {
		return nil, wrapErr("health_trend", err)
	}

	if r.JSON200 == nil {
		return nil, statusError("health_trend", r.HTTPResponse, r.Body)
	}

	return r.JSON200, nil
}

// HealthDatabases returns per-database health scores (incl. the worst).
func (d *DashaClient) HealthDatabases(ctx context.Context, cluster, instance string) (any, error) {
	r, err := d.api.GetHealthScoreDatabasesWithResponse(ctx, &apiclient.GetHealthScoreDatabasesParams{
		ClusterName: cluster, Instance: instance,
	}, d.editor(ctx))
	if err != nil {
		return nil, wrapErr("health_databases", err)
	}

	return pick(r.JSON200, r.HTTPResponse, r.Body, "health_databases")
}

// ReplicationStatus returns standby state and lag.
func (d *DashaClient) ReplicationStatus(ctx context.Context, cluster, instance string) (any, error) {
	r, err := d.api.GetReplicationStatusWithResponse(ctx, &apiclient.GetReplicationStatusParams{
		ClusterName: cluster, Instance: instance,
	}, d.editor(ctx))
	if err != nil {
		return nil, wrapErr("replication_status", err)
	}

	return pick(r.JSON200, r.HTTPResponse, r.Body, "replication_status")
}

// ReplicationSlots returns replication slots and their WAL retention.
func (d *DashaClient) ReplicationSlots(ctx context.Context, cluster, instance string) (any, error) {
	r, err := d.api.GetReplicationSlotsWithResponse(ctx, &apiclient.GetReplicationSlotsParams{
		ClusterName: cluster, Instance: instance,
	}, d.editor(ctx))
	if err != nil {
		return nil, wrapErr("replication_slots", err)
	}

	return pick(r.JSON200, r.HTTPResponse, r.Body, "replication_slots")
}

// ReplicationConfig returns synchronous replication settings.
func (d *DashaClient) ReplicationConfig(ctx context.Context, cluster, instance string) (any, error) {
	r, err := d.api.GetReplicationConfigWithResponse(ctx, &apiclient.GetReplicationConfigParams{
		ClusterName: cluster, Instance: instance,
	}, d.editor(ctx))
	if err != nil {
		return nil, wrapErr("replication_config", err)
	}

	return pick(r.JSON200, r.HTTPResponse, r.Body, "replication_config")
}

// SettingsAnalyze returns configuration findings/suggestions from pg_settings.
func (d *DashaClient) SettingsAnalyze(ctx context.Context, cluster, instance string) (any, error) {
	r, err := d.api.GetSettingsAnalyzeWithResponse(ctx, &apiclient.GetSettingsAnalyzeParams{
		ClusterName: cluster, Instance: instance,
	}, d.editor(ctx))
	if err != nil {
		return nil, wrapErr("settings_analyze", err)
	}

	return pick(r.JSON200, r.HTTPResponse, r.Body, "settings_analyze")
}

// WaitEvents returns current wait events grouped by type/event.
func (d *DashaClient) WaitEvents(ctx context.Context, cluster, instance string) (any, error) {
	r, err := d.api.GetConnectionWaitEventsWithResponse(ctx, &apiclient.GetConnectionWaitEventsParams{
		ClusterName: cluster, Instance: instance,
	}, d.editor(ctx))
	if err != nil {
		return nil, wrapErr("wait_events", err)
	}

	return pick(r.JSON200, r.HTTPResponse, r.Body, "wait_events")
}

// IOHistory returns the pg_stat_io deltas of one host over a period.
func (d *DashaClient) IOHistory(ctx context.Context, params *apiclient.GetIOHistoryParams) (*apiclient.IOHistory, error) {
	r, err := d.api.GetIOHistoryWithResponse(ctx, params, d.editor(ctx))
	if err != nil {
		return nil, wrapErr("io_history", err)
	}

	if r.JSON200 == nil && r.HTTPResponse != nil && r.HTTPResponse.StatusCode == http.StatusNotImplemented {
		return nil, errors.New("dasha: I/O history needs snapshot storage, which this Dasha has not " +
			"configured (501) — pg_stat_io history is unavailable on this deployment")
	}

	if r.JSON200 == nil {
		return nil, statusError("io_history", r.HTTPResponse, r.Body)
	}

	return r.JSON200, nil
}

// IOSupported probes the live route, which answers 501 below PostgreSQL 16.
func (d *DashaClient) IOSupported(ctx context.Context, cluster, instance string) (bool, error) {
	r, err := d.api.GetIOCurrentWithResponse(ctx, &apiclient.GetIOCurrentParams{
		ClusterName: cluster, Instance: instance,
	}, d.editor(ctx))
	if err != nil {
		return false, wrapErr("io_current", err)
	}

	if r.HTTPResponse != nil && r.HTTPResponse.StatusCode == http.StatusNotImplemented {
		return false, nil
	}

	if r.JSON200 == nil {
		return false, statusError("io_current", r.HTTPResponse, r.Body)
	}

	return true, nil
}

// SchemaLint returns the structural defects of one database's schema: code,
// level, object and the numbers behind each finding. Reads the system catalog
// only. Optional level filter ("error", "warning", "notice") narrows the list
// without changing the summary counts.
func (d *DashaClient) SchemaLint(ctx context.Context, cluster, instance, database, level string, limit int) (any, error) {
	params := &apiclient.GetSchemaLintParams{ //nolint:exhaustruct
		ClusterName: cluster, Instance: instance, Database: database, Limit: opt(limit),
	}

	if level != "" {
		l := apiclient.GetSchemaLintParamsLevel(level)
		params.Level = &l
	}

	r, err := d.api.GetSchemaLintWithResponse(ctx, params, d.editor(ctx))
	if err != nil {
		return nil, wrapErr("schema_lint", err)
	}

	return pick(r.JSON200, r.HTTPResponse, r.Body, "schema_lint")
}

// SchemaLintSummary returns per-database finding counts for one instance —
// which database to look at before pulling its full report.
func (d *DashaClient) SchemaLintSummary(ctx context.Context, cluster, instance string) (any, error) {
	r, err := d.api.GetSchemaLintSummaryWithResponse(ctx, &apiclient.GetSchemaLintSummaryParams{
		ClusterName: cluster, Instance: instance,
	}, d.editor(ctx))
	if err != nil {
		return nil, wrapErr("schema_lint_summary", err)
	}

	return pick(r.JSON200, r.HTTPResponse, r.Body, "schema_lint_summary")
}

// QueryReport returns the full pg_stat_statements report for an instance,
// optionally excluding the given usernames (e.g. monitoring/replication roles).
// A named queryID joins the response even when it tops no metric.
func (d *DashaClient) QueryReport(
	ctx context.Context,
	cluster, instance, database, queryID string,
	excludeUsers []string,
) (any, error) {
	r, err := d.api.GetQueriesReportWithResponse(ctx, &apiclient.GetQueriesReportParams{
		ClusterName: cluster, Instance: instance, Database: opt(database),
		Queryid: opt(queryID), ExcludeUsers: optStrings(excludeUsers),
	}, d.editor(ctx))
	if err != nil {
		return nil, wrapErr("query_report", err)
	}

	return pick(r.JSON200, r.HTTPResponse, r.Body, "query_report")
}

// Snapshots lists the stored pg_stat_statements snapshots of an instance — the
// source of the snapshot IDs that query_compare consumes. The listing is
// host-wide: a snapshot holds every database of the instance.
func (d *DashaClient) Snapshots(ctx context.Context, cluster, instance string) (any, error) {
	r, err := d.api.GetSnapshotsWithResponse(ctx, &apiclient.GetSnapshotsParams{
		ClusterName: cluster, Instance: instance,
	}, d.editor(ctx))
	if err != nil {
		return nil, wrapErr("list_snapshots", err)
	}

	return pick(r.JSON200, r.HTTPResponse, r.Body, "list_snapshots")
}

// QueryCompare diffs two pg_stat_statements snapshots (or snapshotA vs. live
// when snapshotB is empty), so regressions between two points in time surface.
func (d *DashaClient) QueryCompare(
	ctx context.Context,
	cluster, instance, database, scope, snapshotA string,
	snapshotB *string,
	excludeUsers []string,
) ([]apiclient.QueryCompareItem, error) {
	a, err := uuid.Parse(snapshotA)
	if err != nil {
		return nil, fmt.Errorf("mcp: query_compare: invalid snapshot_a %q: %w", snapshotA, err)
	}

	var bPtr *uuid.UUID
	if snapshotB != nil && *snapshotB != "" {
		b, perr := uuid.Parse(*snapshotB)
		if perr != nil {
			return nil, fmt.Errorf("mcp: query_compare: invalid snapshot_b %q: %w", *snapshotB, perr)
		}
		bPtr = &b
	}

	r, err := d.api.GetQueriesCompareWithResponse(ctx, &apiclient.GetQueriesCompareParams{
		ClusterName: cluster, Instance: instance, Database: database, Scope: opt(scope),
		SnapshotA: a, SnapshotB: bPtr, ExcludeUsers: optStrings(excludeUsers),
	}, d.editor(ctx))
	if err != nil {
		return nil, wrapErr("query_compare", err)
	}

	// 409 carries the only actionable detail — which pair was refused and why —
	// so it is passed through instead of collapsing into a bare status code.
	if r.JSON409 != nil {
		return nil, fmt.Errorf("mcp: query_compare: %s", r.JSON409.Message)
	}

	if r.JSON200 == nil {
		return nil, statusError("query_compare", r.HTTPResponse, r.Body)
	}

	return *r.JSON200, nil
}

// TransactionIdDanger reports per-table transaction-id age vs. the wraparound
// horizon for a database (the urgent vacuum-freeze targets).
func (d *DashaClient) TransactionIdDanger(ctx context.Context, cluster, instance, database string) (any, error) {
	r, err := d.api.GetMaintenanceTransactionIdDangerWithResponse(ctx, &apiclient.GetMaintenanceTransactionIdDangerParams{
		ClusterName: cluster, Instance: instance, Database: database,
	}, d.editor(ctx))
	if err != nil {
		return nil, wrapErr("transaction_id_danger", err)
	}

	return pick(r.JSON200, r.HTTPResponse, r.Body, "transaction_id_danger")
}

// AutovacuumFreezeMaxAge returns the instance-level autovacuum freeze settings
// and how close relations sit to the freeze threshold.
func (d *DashaClient) AutovacuumFreezeMaxAge(ctx context.Context, cluster, instance string) (any, error) {
	r, err := d.api.GetMaintenanceAutovacuumFreezeMaxAgeWithResponse(ctx, &apiclient.GetMaintenanceAutovacuumFreezeMaxAgeParams{
		ClusterName: cluster, Instance: instance,
	}, d.editor(ctx))
	if err != nil {
		return nil, wrapErr("autovacuum_freeze_max_age", err)
	}

	return pick(r.JSON200, r.HTTPResponse, r.Body, "autovacuum_freeze_max_age")
}

// ConnectionStates returns connection counts grouped by backend state.
func (d *DashaClient) ConnectionStates(ctx context.Context, cluster, instance string) (any, error) {
	r, err := d.api.GetConnectionStatesWithResponse(ctx, &apiclient.GetConnectionStatesParams{
		ClusterName: cluster, Instance: instance,
	}, d.editor(ctx))
	if err != nil {
		return nil, wrapErr("connection_states", err)
	}

	return pick(r.JSON200, r.HTTPResponse, r.Body, "connection_states")
}

// ConnectionSources returns connection counts grouped by client source.
func (d *DashaClient) ConnectionSources(ctx context.Context, cluster, instance string) (any, error) {
	r, err := d.api.GetConnectionSourcesWithResponse(ctx, &apiclient.GetConnectionSourcesParams{
		ClusterName: cluster, Instance: instance,
	}, d.editor(ctx))
	if err != nil {
		return nil, wrapErr("connection_sources", err)
	}

	return pick(r.JSON200, r.HTTPResponse, r.Body, "connection_sources")
}

// ConnectionStatActivity returns a capped slice of live pg_stat_activity rows
// (who holds the connections), to diagnose connection saturation.
func (d *DashaClient) ConnectionStatActivity(ctx context.Context, cluster, instance string, limit int) (any, error) {
	r, err := d.api.GetConnectionStatActivityWithResponse(ctx, &apiclient.GetConnectionStatActivityParams{
		ClusterName: cluster, Instance: instance, Limit: &limit,
	}, d.editor(ctx))
	if err != nil {
		return nil, wrapErr("connection_stat_activity", err)
	}

	return pick(r.JSON200, r.HTTPResponse, r.Body, "connection_stat_activity")
}

// TableDescribe returns the column/index/constraint layout of one table.
func (d *DashaClient) TableDescribe(
	ctx context.Context, cluster, instance, database, schema, table string,
) (*apiclient.TableDescribe, error) {
	r, err := d.api.GetTablesDescribeWithResponse(ctx, &apiclient.GetTablesDescribeParams{
		ClusterName: cluster, Instance: instance, Database: database, Schema: schema, Table: table,
	}, d.editor(ctx))
	if err != nil {
		return nil, wrapErr("describe_table", err)
	}

	if r.JSON200 == nil {
		return nil, statusError("describe_table", r.HTTPResponse, r.Body)
	}

	return r.JSON200, nil
}

// TableDescribeBloat returns the estimated bloat of one table.
func (d *DashaClient) TableDescribeBloat(
	ctx context.Context, cluster, instance, database, schema, table string,
) (*apiclient.TableDescribeBloat, error) {
	r, err := d.slowAPI.GetTablesDescribeBloatWithResponse(ctx, &apiclient.GetTablesDescribeBloatParams{
		ClusterName: cluster, Instance: instance, Database: database, Schema: schema, Table: table,
	}, d.editor(ctx))
	if err != nil {
		if isTimeout(err) {
			return nil, fmt.Errorf("%w: %w", errQueryTimeout, err)
		}

		return nil, wrapErr("describe_table", err)
	}

	switch {
	case r.JSON200 != nil:
		return r.JSON200, nil
	case r.JSON423 != nil:
		return nil, fmt.Errorf("%w: %s", errObjectLocked, r.JSON423.Message)
	case r.JSON504 != nil:
		return nil, fmt.Errorf("%w: %s", errQueryTimeout, r.JSON504.Message)
	case r.StatusCode() == http.StatusInternalServerError:
		return nil, fmt.Errorf("%w: %w", errBloatFailed, statusError("describe_table", r.HTTPResponse, r.Body))
	default:
		return nil, statusError("describe_table", r.HTTPResponse, r.Body)
	}
}

// TableDescribePartitions returns up to limit partitions of one partitioned
// table (heavily partitioned tables can have thousands — the cap keeps the
// result within the response size limit).
func (d *DashaClient) TableDescribePartitions(
	ctx context.Context, cluster, instance, database, schema, table string, limit int,
) ([]apiclient.TableDescribePartition, error) {
	r, err := d.api.GetTablesDescribePartitionsWithResponse(ctx, &apiclient.GetTablesDescribePartitionsParams{
		ClusterName: cluster, Instance: instance, Database: database, Schema: schema, Table: table, Limit: &limit,
	}, d.editor(ctx))
	if err != nil {
		return nil, wrapErr("describe_table", err)
	}

	if r.JSON200 == nil {
		return nil, statusError("describe_table", r.HTTPResponse, r.Body)
	}

	return *r.JSON200, nil
}

// TableDescribeRowEstimate returns the estimated vs. exact row count of one table.
func (d *DashaClient) TableDescribeRowEstimate(ctx context.Context, cluster, instance, database, schema, table string) (any, error) {
	r, err := d.api.GetTablesDescribeRowEstimateWithResponse(ctx, &apiclient.GetTablesDescribeRowEstimateParams{
		ClusterName: cluster, Instance: instance, Database: database, Schema: schema, Table: table,
	}, d.editor(ctx))
	if err != nil {
		return nil, wrapErr("describe_table", err)
	}

	return pick(r.JSON200, r.HTTPResponse, r.Body, "describe_table")
}

// TableDescribeVacuumStats returns autovacuum/analyze stats for one table.
func (d *DashaClient) TableDescribeVacuumStats(ctx context.Context, cluster, instance, database, schema, table string) (any, error) {
	r, err := d.api.GetTablesDescribeVacuumStatsWithResponse(ctx, &apiclient.GetTablesDescribeVacuumStatsParams{
		ClusterName: cluster, Instance: instance, Database: database, Schema: schema, Table: table,
	}, d.editor(ctx))
	if err != nil {
		return nil, wrapErr("describe_table", err)
	}

	return pick(r.JSON200, r.HTTPResponse, r.Body, "describe_table")
}

// SearchLogs searches PostgreSQL / connection-pooler logs of a cluster over a
// bounded time window. Dasha proxies every call to the log store bound to the
// cluster and rate-limits the route per user, so each non-200 is mapped to
// guidance the model can act on (wait on 429, narrow on 504) instead of a bare
// status code.
func (d *DashaClient) SearchLogs(ctx context.Context, params *apiclient.GetLogsParams) (any, error) {
	r, err := d.api.GetLogsWithResponse(ctx, params, d.editor(ctx))
	if err != nil {
		return nil, wrapErr("search_logs", err)
	}

	if r.JSON200 == nil && r.HTTPResponse != nil {
		switch r.HTTPResponse.StatusCode {
		case http.StatusTooManyRequests:
			return nil, errors.New("dasha: log search is rate-limited per user to protect the log store " +
				"(the operator sets the limit per source) — back off before retrying, and combine every " +
				"needed filter into that one call")
		case http.StatusNotImplemented:
			return nil, errors.New("dasha: log search is unavailable for this cluster or stream (501) — " +
				"check supports_logs and log_streams in list_clusters(cluster=<exact name>) for the service_type you asked for")
		case http.StatusBadRequest:
			return nil, errors.New("dasha: invalid log search parameters (400) — e.g. page_token combined " +
				"with dedup, an unknown severity value, preset or text_mode")
		case http.StatusBadGateway:
			return nil, errors.New("dasha: the log store failed upstream (502) — retry later")
		case http.StatusGatewayTimeout:
			return nil, errors.New("dasha: log search timed out before collecting anything (504) — narrow " +
				"the time window or add severity/message filters")
		}
	}

	if r.JSON200 == nil {
		return nil, statusError("search_logs", r.HTTPResponse, r.Body)
	}

	compactDedupFields(r.JSON200, params.ClusterName)
	truncateLogEntries(r.JSON200)

	if r.JSON200.Dedup {
		return dedupGroups(r.JSON200), nil
	}

	return r.JSON200, nil
}

// LogInsights reads one window of cluster logs: event categories and plan groups.
func (d *DashaClient) LogInsights(ctx context.Context, p *apiclient.GetLogsInsightsParams) (*apiclient.LogInsights, error) {
	r, err := d.slowAPI.GetLogsInsightsWithResponse(ctx, p, d.editor(ctx))
	if err != nil {
		return nil, wrapErr("plan_insights", err)
	}

	if r.JSON200 == nil {
		return nil, planLogsError("plan_insights", r.HTTPResponse, r.Body)
	}

	return r.JSON200, nil
}

// LogPlans reads the auto_explain plans of one window, optionally of one query_id.
func (d *DashaClient) LogPlans(ctx context.Context, p *apiclient.GetLogsPlansParams) (*apiclient.LogInsights, error) {
	r, err := d.slowAPI.GetLogsPlansWithResponse(ctx, p, d.editor(ctx))
	if err != nil {
		return nil, wrapErr("query_plans", err)
	}

	if r.JSON200 == nil {
		return nil, planLogsError("query_plans", r.HTTPResponse, r.Body)
	}

	return r.JSON200, nil
}

// LogPlansCompare compares the plans of two windows.
func (d *DashaClient) LogPlansCompare(
	ctx context.Context, p *apiclient.GetLogsPlansCompareParams,
) (*apiclient.LogPlanComparison, error) {
	r, err := d.slowAPI.GetLogsPlansCompareWithResponse(ctx, p, d.editor(ctx))
	if err != nil {
		return nil, wrapErr("plan_regressions", err)
	}

	if r.JSON200 == nil {
		if r.HTTPResponse != nil && r.HTTPResponse.StatusCode == http.StatusNotFound && p.ScanId != nil {
			return nil, scanGoneError(*p.ScanId)
		}

		return nil, planLogsError("plan_regressions", r.HTTPResponse, r.Body)
	}

	return r.JSON200, nil
}

// LogScan reads a stored scan's summary; it never reaches the log store.
func (d *DashaClient) LogScan(ctx context.Context, op string, id uuid.UUID) (*apiclient.LogInsights, error) {
	r, err := d.api.GetLogsScanWithResponse(ctx, id, d.editor(ctx))
	if err != nil {
		return nil, wrapErr(op, err)
	}

	if r.JSON200 == nil {
		return nil, scanError(op, id, r.HTTPResponse, r.Body)
	}

	return r.JSON200, nil
}

// LogScanGroups pages the plan groups of a stored scan, without trees.
func (d *DashaClient) LogScanGroups(
	ctx context.Context, id uuid.UUID, p *apiclient.GetLogsScanGroupsParams,
) (*apiclient.LogPlanGroupPage, error) {
	r, err := d.api.GetLogsScanGroupsWithResponse(ctx, id, p, d.editor(ctx))
	if err != nil {
		return nil, wrapErr("query_plans", err)
	}

	if r.JSON200 == nil {
		return nil, scanError("query_plans", id, r.HTTPResponse, r.Body)
	}

	return r.JSON200, nil
}

func (d *DashaClient) LogScanGroup(ctx context.Context, id uuid.UUID, ord int) (*apiclient.LogPlanGroup, error) {
	r, err := d.api.GetLogsScanGroupWithResponse(ctx, id, ord, d.editor(ctx))
	if err != nil {
		return nil, wrapErr("query_plans", err)
	}

	if r.JSON200 == nil {
		if r.HTTPResponse != nil && r.HTTPResponse.StatusCode == http.StatusNotFound {
			return nil, fmt.Errorf("dasha: scan %s has no group ord=%d, or the scan is gone (404) — "+
				"query_plans(scan_id) lists the groups it holds", id, ord)
		}

		return nil, scanError("query_plans", id, r.HTTPResponse, r.Body)
	}

	return r.JSON200, nil
}

// scanError is not errNotFound: a missing snapshot is resolved by scanning
// again, never by another cluster name.
func scanError(op string, id uuid.UUID, resp *http.Response, body []byte) error {
	if resp == nil {
		return statusError(op, resp, body)
	}

	switch resp.StatusCode {
	case http.StatusNotFound:
		return scanGoneError(id)
	case http.StatusNotImplemented:
		return fmt.Errorf("dasha: %s cannot read stored scans (501) — Dasha has no snapshot storage; "+
			"call it with a time window instead of scan_id", op)
	case http.StatusBadRequest:
		return fmt.Errorf("dasha: invalid parameters for %s (400) — e.g. a query_id that is not an integer or an ord below 1", op)
	}

	return statusError(op, resp, body)
}

func scanGoneError(id uuid.UUID) error {
	return fmt.Errorf("dasha: scan %s not found (404) — stored scans are cleared once a day and on a "+
		"restart of the snapshot daemon, or log_insights is disabled; call plan_insights again for a fresh scan_id", id)
}

func planLogsError(op string, resp *http.Response, body []byte) error {
	if resp == nil {
		return statusError(op, resp, body)
	}

	switch resp.StatusCode {
	case http.StatusTooManyRequests:
		return fmt.Errorf("dasha: %s is rate-limited per user to protect the log store (plan_regressions "+
			"has its own stricter limit, about one comparison a minute) — back off before retrying; a scan_id "+
			"refinement through query_plans reads no logs and is not limited", op)
	case http.StatusNotImplemented:
		return fmt.Errorf("dasha: %s is unavailable for this cluster or stream (501) — check supports_logs "+
			"and log_streams in list_clusters(cluster=<exact name>) for the service_type you asked for", op)
	case http.StatusBadRequest:
		return fmt.Errorf("dasha: invalid parameters for %s (400) — e.g. query_id on a log stream whose "+
			"field map carries no query_id, a window the store rejects, or a scan_id of another stream or host", op)
	case http.StatusBadGateway:
		return fmt.Errorf("dasha: the log store failed upstream on %s (502) — retry later", op)
	case http.StatusGatewayTimeout:
		return fmt.Errorf("dasha: %s timed out before reading anything (504) — narrow the window or pass host", op)
	}

	return statusError(op, resp, body)
}

type logGroups struct {
	Dedup       bool                                  `json:"dedup"`
	Items       []logGroup                            `json:"items"`
	Partial     bool                                  `json:"partial"`
	Scanned     *int                                  `json:"scanned,omitempty"`
	NarrowedBy  *[]string                             `json:"narrowed_by,omitempty"`
	TextMode    *apiclient.LogSearchResultTextMode    `json:"text_mode,omitempty"`
	TextSkipped *apiclient.LogSearchResultTextSkipped `json:"text_skipped,omitempty"`
}

// logGroup is apiclient.LogEntry without timestamp, which in a group repeats last_seen.
type logGroup struct {
	Count     *int               `json:"count,omitempty"`
	FirstSeen *time.Time         `json:"first_seen,omitempty"`
	LastSeen  *time.Time         `json:"last_seen,omitempty"`
	Hostname  *string            `json:"hostname,omitempty"`
	Database  *string            `json:"database,omitempty"`
	User      *string            `json:"user,omitempty"`
	Severity  *string            `json:"severity,omitempty"`
	Text      *string            `json:"text,omitempty"`
	Fields    *map[string]string `json:"fields,omitempty"`
}

func dedupGroups(res *apiclient.LogSearchResult) logGroups {
	items := make([]logGroup, 0, len(res.Items))
	for _, e := range res.Items {
		items = append(items, logGroup{
			Count: e.Count, FirstSeen: e.FirstSeen, LastSeen: e.LastSeen,
			Hostname: e.Hostname, Database: e.Database, User: e.User, Severity: e.Severity,
			Text: e.Text, Fields: e.Fields,
		})
	}

	return logGroups{
		Dedup: true, Items: items, Partial: res.Partial, Scanned: res.Scanned,
		NarrowedBy: res.NarrowedBy, TextMode: res.TextMode, TextSkipped: res.TextSkipped,
	}
}

// dedupSampleFields identify the one record a dedup group was sampled from,
// not the group.
var dedupSampleFields = map[string]bool{
	"pid": true, "process_id": true, "leader_pid": true,
	"session_id": true, "session_line_num": true, "line_num": true,
	"session_start": true, "session_start_time": true,
	"vxid": true, "virtual_transaction_id": true, "txid": true, "transaction_id": true,
	"remote_port": true, "timestamp": true, "log_time": true,
}

// compactDedupFields keeps in each dedup group only the fields that add to its
// text, host, database, user and severity. The latest record's message stays
// once when the template masks values in it (a table name, a size, a wait).
func compactDedupFields(res *apiclient.LogSearchResult, cluster string) {
	if !res.Dedup {
		return
	}

	for i := range res.Items {
		e := &res.Items[i]
		if e.Fields == nil {
			continue
		}

		shown := []string{cluster, deref(e.Hostname), deref(e.Database), deref(e.User), deref(e.Severity)}
		text := deref(e.Text)
		masked := strings.Contains(text, pattern.Placeholder)
		kept := make(map[string]string, len(*e.Fields))
		messageKept := false

		for _, k := range slices.Sorted(maps.Keys(*e.Fields)) {
			v := (*e.Fields)[k]

			if text != "" && pattern.Display(v) == text {
				if masked && !messageKept {
					kept[k] = v
					messageKept = true
				}

				continue
			}

			if !redundantDedupField(k, v, shown) {
				kept[k] = v
			}
		}

		if len(kept) == 0 {
			e.Fields = nil
		} else {
			e.Fields = &kept
		}
	}
}

func redundantDedupField(key, value string, shown []string) bool {
	switch {
	case value == "", strings.HasPrefix(key, "_"), dedupSampleFields[strings.ToLower(key)]:
		return true
	case key == "query_id" && value == "0":
		return true
	}

	return slices.Contains(shown, value)
}

// maxLogFieldBytes caps any single log field (message text, query, …) in a
// search_logs result: one multi-megabyte statement would otherwise flood the
// model's context — or trip the whole-result size cap — while its head is
// enough to identify the query.
const maxLogFieldBytes = 2000

// truncateLogEntries clips oversized field values in place, appending a marker
// with the original length so the model knows content was cut.
func truncateLogEntries(res *apiclient.LogSearchResult) {
	for i := range res.Items {
		e := &res.Items[i]
		if e.Text != nil {
			*e.Text = clipTo(*e.Text, maxLogFieldBytes)
		}

		if e.Fields != nil {
			for k, v := range *e.Fields {
				(*e.Fields)[k] = clipTo(v, maxLogFieldBytes)
			}
		}
	}
}

// clipTo cuts s at n bytes on a rune boundary, naming the original length so the
// model knows the value continues.
func clipTo(s string, n int) string {
	if len(s) <= n {
		return s
	}

	cut := n
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}

	return s[:cut] + fmt.Sprintf("… [truncated, %d bytes total]", len(s))
}

// optStrings returns a pointer to the slice for optional query params, or nil
// when empty so the parameter is omitted entirely.
func optStrings(v []string) *[]string {
	if len(v) == 0 {
		return nil
	}

	return &v
}

// deref returns the pointed-to value, or T's zero value for nil — for optional
// response fields.
func deref[T any](p *T) T {
	if p == nil {
		var zero T

		return zero
	}

	return *p
}

// opt returns a pointer to v for optional query params, or nil when v is the
// zero value so the parameter is omitted entirely.
func opt[T comparable](v T) *T {
	var zero T
	if v == zero {
		return nil
	}

	return &v
}

func wrapErr(op string, err error) error {
	return fmt.Errorf("mcp: %s: %w", op, err)
}

// pick returns the 200 payload, or a mapped error when it is absent. Call only
// after the transport error has been checked (so the response is non-nil).
func pick[T any](payload *T, resp *http.Response, body []byte, op string) (any, error) {
	if payload == nil {
		return nil, statusError(op, resp, body)
	}

	return payload, nil
}

// statusError maps a non-200 Dasha response to a message an LLM can act on.
func statusError(op string, resp *http.Response, body []byte) error {
	code := 0
	if resp != nil {
		code = resp.StatusCode
	}

	switch code {
	case http.StatusUnauthorized:
		return fmt.Errorf("dasha: not authenticated (401) on %s — the token is missing, invalid or expired", op)
	case http.StatusForbidden:
		// Not stated as "insufficient role": 403 also covers a request Dasha
		// rejects before authorising it, and naming only the role sends the reader
		// hunting through RBAC.
		return fmt.Errorf("dasha: refused (403) on %s — either the token's role is insufficient, or Dasha "+
			"rejected the request before authorising it (auth.require_https answers 403 when the call does "+
			"not arrive as HTTPS and carries no X-Forwarded-Proto)", op)
	case http.StatusNotFound:
		return fmt.Errorf("%w on %s — unknown cluster/instance/database, or the feature is disabled in "+
			"Dasha's configuration", errNotFound, op)
	case http.StatusTooManyRequests:
		return fmt.Errorf("dasha: rate limited (429) on %s — pause before retrying instead of calling again immediately", op)
	case http.StatusServiceUnavailable:
		if reason, ok := unavailableReason(body); ok {
			return instanceUnavailableError(op, reason)
		}

		if ra := resp.Header.Get("Retry-After"); ra != "" {
			return fmt.Errorf("dasha: busy (503) on %s — retry in %s s", op, ra)
		}

		return fmt.Errorf("dasha: busy (503) on %s — retry later", op)
	default:
		return fmt.Errorf("dasha: %s returned status %d", op, code)
	}
}

// Not the generated JSON503: only the operations that declare the 503 have it.
// Fleet health's 503 has no reason and means Dasha is busy.
func unavailableReason(body []byte) (apiclient.InstanceUnavailableReason, bool) {
	var v struct {
		Reason apiclient.InstanceUnavailableReason `json:"reason"`
	}

	if json.Unmarshal(body, &v) != nil || v.Reason == "" {
		return "", false
	}

	return v.Reason, true
}

// instanceUnavailableError says what to do instead of retrying: an instance
// that is down will not come back within an agent's retry loop.
func instanceUnavailableError(op string, reason apiclient.InstanceUnavailableReason) error {
	switch reason {
	case apiclient.InstanceUnavailableStartingUp:
		return fmt.Errorf("dasha: instance unavailable (503) on %s: starting up — the instance is starting, "+
			"shutting down or recovering (a replica restored from a backup can take minutes to hours); "+
			"do not retry right away, tell the user and come back to it later", op)
	case apiclient.InstanceUnavailableTooManyConnections:
		return fmt.Errorf("dasha: instance unavailable (503) on %s: out of connections — max_connections is "+
			"exhausted by other sessions; retrying will not help until the load drops, tell the user to check "+
			"the connection count and the pooler", op)
	case apiclient.InstanceUnavailableNotResponding:
		return fmt.Errorf("dasha: instance unavailable (503) on %s: not responding — the instance refuses or "+
			"does not answer connections; retrying will not help until it is started or reachable again, "+
			"tell the user to check the host", op)
	default:
		return fmt.Errorf("dasha: instance unavailable (503) on %s", op)
	}
}
