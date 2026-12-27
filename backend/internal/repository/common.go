package repository

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"maps"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"github.com/dbulashev/dasha/internal/activity"
	"github.com/dbulashev/dasha/internal/config"
	"github.com/dbulashev/dasha/internal/dto"
	"github.com/dbulashev/dasha/internal/hotobjects"
	"github.com/dbulashev/dasha/internal/indexadvisor"
	"github.com/dbulashev/dasha/internal/logs/insights"
	"github.com/dbulashev/dasha/internal/piicatalog"
	"github.com/dbulashev/dasha/internal/pkg/mapstruct"
	"github.com/dbulashev/dasha/internal/schemalint"
	"github.com/dbulashev/dasha/internal/sqlparse"
	"github.com/dbulashev/dasha/internal/statio"
	"github.com/dbulashev/dasha/internal/statlock"
)

const (
	poolConnectTimeout = 5 * time.Second
	queryTimeout       = 10 * time.Second
)

var ErrNotFound = dto.ErrNotFound

// ErrPoolBusy means every connection of the pool stayed taken until the
// caller's deadline.
var ErrPoolBusy = errors.New("connection pool busy")

type Repository interface {
	Clusters(ctx context.Context) ([]dto.ClusterInfo, error)
	GetCommonSummary(ctx context.Context, clusterName, instanceName, databaseName string) ([]dto.CommonSummary, error)
	GetConnectionSources(ctx context.Context, clusterName, instanceName string, limit, offset int) ([]dto.ConnectionSources, error)
	GetConnectionStates(ctx context.Context, clusterName, instanceName string) ([]dto.ConnectionStates, error)
	GetConnectionStatActivity(
		ctx context.Context,
		clusterName,
		instanceName string,
		limit,
		offset int,
		username,
		state string,
	) ([]dto.ConnectionStatActivity, error)
	GetConnectionWaitEvents(ctx context.Context, clusterName, instanceName string) ([]dto.WaitEvent, error)
	GetDatabaseUsers(ctx context.Context, clusterName, instanceName string) ([]string, error)
	GetHealthScoreMetrics(ctx context.Context, clusterName, instanceName, databaseName string, cold map[string]dto.ColdArgs) (*dto.HealthScoreMetrics, error)
	GetHealthScorePerDatabase(ctx context.Context, clusterName, instanceName string, cold map[string]dto.ColdArgs) ([]dto.HealthScoreDatabaseMetrics, error)
	GetHealthScoreColdTables(ctx context.Context, clusterName, instanceName, databaseName string, cold dto.ColdArgs, limit int) ([]dto.HealthScoreColdTable, int, error)
	GetHealthScoreXidWraparoundDatabases(ctx context.Context, clusterName, instanceName string, limit, offset int) ([]dto.HealthScoreXidWraparoundDatabase, error)
	GetHealthScoreTablesAutovacuumOff(ctx context.Context, clusterName, instanceName, databaseName string, limit, offset int) ([]dto.HealthScoreTableReloption, error)
	GetHealthScoreLowHotUpdateTables(ctx context.Context, clusterName, instanceName, databaseName string, limit, offset int) ([]dto.HealthScoreLowHotUpdateTable, error)
	GetHealthScoreHighDeadRatioTables(ctx context.Context, clusterName, instanceName, databaseName string, cold dto.ColdArgs, limit, offset int) ([]dto.HealthScoreHighDeadRatioTable, error)
	GetHealthScoreHorizonBlockingSessions(ctx context.Context, clusterName, instanceName string, limit, offset int) ([]dto.HealthScoreHorizonBlockingSession, error)
	GetInvalidConstraints(ctx context.Context, clusterName, instanceName, databaseName string) ([]dto.InvalidConstraint, error)
	GetDatabaseHealth(ctx context.Context, clusterName, instanceName, databaseName string) (*dto.DatabaseHealth, error)
	GetDatabaseSize(ctx context.Context, clusterName, instanceName, databaseName string) (*dto.DatabaseSize, error)
	GetStatsResetTime(ctx context.Context, clusterName, instanceName, databaseName string) ([]dto.StatsResetTime, error)
	GetPgssStatsResetTime(ctx context.Context, clusterName, instanceName, databaseName string) (*dto.StatsResetTime, error)
	GetFksPossibleNulls(ctx context.Context, clusterName, instanceName, databaseName string) ([]dto.FksPossibleNulls, error)
	GetFksPossibleSimilar(ctx context.Context, clusterName, instanceName, databaseName string) ([]dto.FksPossibleSimilar, error)
	GetFkTypeMismatch(ctx context.Context, clusterName, instanceName, databaseName string) ([]dto.FkTypeMismatch, error)
	GetIndexesBloat(ctx context.Context, clusterName, instanceName, databaseName string, limit, offset int) ([]dto.IndexBloat, error)
	GetIndexesBtreeOnArray(ctx context.Context, clusterName, instanceName, databaseName string) ([]dto.IndexBtreeOnArray, error)
	GetIndexesCaching(ctx context.Context, clusterName, instanceName, databaseName string, limit, offset int) ([]dto.IndexCaching, error)
	GetIndexesHitRate(ctx context.Context, clusterName, instanceName, databaseName string) ([]dto.IndexHitRate, error)
	GetIndexesInvalidOrNotReady(ctx context.Context, clusterName, instanceName, databaseName string) ([]dto.IndexInvalidOrNotReady, error)
	GetIndexesMissing(ctx context.Context, clusterName, instanceName, databaseName string) ([]dto.IndexMissing, error)
	GetIndexesSimilar1(ctx context.Context, clusterName, instanceName, databaseName string) ([]dto.IndexSimilar1, error)
	GetIndexesSimilar2(ctx context.Context, clusterName, instanceName, databaseName string) ([]dto.IndexSimilar2, error)
	GetIndexesSimilar3(ctx context.Context, clusterName, instanceName, databaseName string) ([]dto.IndexSimilar3, error)
	GetIndexesTopKBySize(ctx context.Context, clusterName, instanceName, databaseName string) ([]dto.IndexTopKBySize, error)
	GetIndexesUnused(
		ctx context.Context, clusterName,
		instanceName,
		databaseName string,
		threshold,
		limit,
		offset int,
	) ([]dto.IndexUnused, error)
	GetIndexesUnusedAllHosts(ctx context.Context, clusterName, databaseName string, threshold, limit, offset int) ([]dto.IndexUnused, error)
	GetIndexUnusedReport(ctx context.Context, clusterName, databaseName string) (dto.IndexClusterScans, error)
	GetIndexesUsage(ctx context.Context, clusterName, instanceName, databaseName string, limit, offset int) ([]dto.IndexUsage, error)
	GetInstanceInfo(ctx context.Context, clusterName, instanceName string) (dto.InstanceInfo, error)
	GetPgSettings(ctx context.Context, clusterName, instanceName string, limit, offset int) ([]dto.PgSetting, error)
	GetAutovacuumSettings(ctx context.Context, clusterName, instanceName string) ([]dto.PgSetting, error)
	GetSettingsAnalyze(ctx context.Context, clusterName, instanceName string) ([]dto.SettingsNotification, error)
	GetPlanLogSettings(ctx context.Context, clusterName, instanceName string) (map[string]string, error)
	GetBackgroundLogSettings(ctx context.Context, clusterName, instanceName string) (map[string]string, error)
	GetMaintenanceAutovacuumFreezeMaxAge(
		ctx context.Context,
		clusterName,
		instanceName string,
	) ([]dto.MaintenanceAutovacuumFreezeMaxAge, error)
	GetMaintenanceInfo(
		ctx context.Context,
		clusterName,
		instanceName,
		databaseName string,
		tableName *string,
		activity string,
		cold dto.ColdArgs,
		limit,
		offset int,
	) ([]dto.MaintenanceInfo, error)
	GetMaintenanceTransactionIdDanger(
		ctx context.Context,
		clusterName,
		instanceName,
		databaseName string,
	) ([]dto.MaintenanceTransactionIdDanger, error)
	GetMaintenanceAutovacuumSummary(ctx context.Context, clusterName, instanceName, databaseName string) (*dto.MaintenanceAutovacuumSummary, error)
	GetMaintenanceAutovacuumQueue(
		ctx context.Context,
		clusterName, instanceName, databaseName string,
		limit, offset int,
	) (*dto.MaintenanceAutovacuumQueue, error)
	GetHotSampleTables(ctx context.Context, clusterName, instanceName, databaseName string, schema, object *string) ([]hotobjects.AnchorRow, *time.Time, bool, error)
	GetHotSampleIndexes(ctx context.Context, clusterName, instanceName, databaseName string, schema, object *string) ([]hotobjects.AnchorRow, *time.Time, bool, error)
	GetColumnCatalog(
		ctx context.Context, clusterName, instanceName, databaseName string,
		excludeSchemas []string, stmtTimeout time.Duration,
	) ([]piicatalog.Column, int, error)
	GetActivitySample(ctx context.Context, clusterName, instanceName string, maxSessions int) (activity.Sample, error)
	GetActivityAccess(ctx context.Context, clusterName, instanceName string) (activity.Access, error)
	// GetIOSample takes no database: pg_stat_io is instance-wide.
	GetIOSample(ctx context.Context, clusterName, instanceName string) (*statio.Snapshot, error)
	// GetLockSample takes no database: pg_stat_lock is instance-wide.
	GetLockSample(ctx context.Context, clusterName, instanceName string) (*statlock.Snapshot, error)
	GetServerVersionNum(ctx context.Context, clusterName, instanceName string) (int, error)
	// GetIndexAdvisorReport takes no instance: pg_stat_statements is per-host and
	// not replicated, so the candidates are built from the whole cluster's load.
	GetIndexAdvisorReport(
		ctx context.Context,
		clusterName, databaseName string,
		excludeUsers []string,
	) (indexadvisor.Report, error)
	GetSchemaLintReport(ctx context.Context, clusterName, instanceName, databaseName string) (schemalint.Report, error)
	GetSchemaLintSummary(ctx context.Context, clusterName, instanceName string) ([]schemalint.DatabaseSummary, error)
	GetSequenceHeadroom(ctx context.Context, clusterName, instanceName, databaseName string) (float64, bool, error)
	GetQueriesBlocked(ctx context.Context, clusterName, instanceName, databaseName, scope string) ([]dto.QueryBlocked, error)
	GetQueriesRunning(ctx context.Context, clusterName, instanceName, databaseName string, minDuration int, queryFilter *string, queryFilterMode string, username *string) ([]dto.QueryRunning, error)
	GetQueriesTop10ByTime(ctx context.Context, clusterName, instanceName, databaseName, scope string) ([]dto.QueryTop10ByTime, error)
	GetQueriesTop10ByWal(ctx context.Context, clusterName, instanceName, databaseName, scope string) ([]dto.QueryTop10ByWal, error)
	GetQueriesReport(ctx context.Context, clusterName, instanceName, databaseName string, excludeUsers []string, queryID *int64) ([]dto.QueryReport, error)
	GetQueriesTop10Chart(ctx context.Context, clusterName, instanceName, databaseName, scope string) ([]dto.QueryTop10ChartItem, error)
	PgssDatabase(ctx context.Context, clusterName, instanceName, databaseName string) (string, error)
	PgssSource(ctx context.Context, clusterName, instanceName, databaseName string) (string, error)
	GetQueryStatsStatus(ctx context.Context, clusterName, instanceName, databaseName string) (dto.QueryStatsStatus, error)
	ResetQueryStats(ctx context.Context, clusterName, instanceName, databaseName string) error
	GetActiveConnectionCount(ctx context.Context, clusterName, instanceName string) (int, error)
	GetBlockedSessionCount(ctx context.Context, clusterName, instanceName, databaseName string) (int, error)
	GetProgressAnalyze(ctx context.Context, clusterName, instanceName string) ([]dto.ProgressAnalyze, error)
	GetProgressBaseBackup(ctx context.Context, clusterName, instanceName string) ([]dto.ProgressBaseBackup, error)
	GetProgressCluster(ctx context.Context, clusterName, instanceName string) ([]dto.ProgressCluster, error)
	GetProgressCopy(ctx context.Context, clusterName, instanceName string) ([]dto.ProgressCopy, error)
	GetProgressIndex(ctx context.Context, clusterName, instanceName string) ([]dto.ProgressIndex, error)
	GetProgressVacuum(ctx context.Context, clusterName, instanceName string) ([]dto.ProgressVacuum, error)
	GetTablesDescribe(ctx context.Context, clusterName, instanceName, databaseName, schemaName, tableName string) (*dto.TableDescribe, error)
	GetTablesDescribeBloat(ctx context.Context, clusterName, instanceName, databaseName, schemaName, tableName string) (*dto.TableDescribeBloat, error)
	GetTablesDescribePartitions(ctx context.Context, clusterName, instanceName, databaseName, schemaName, tableName string, limit, offset int) ([]dto.TableDescribePartition, error)
	GetTablesDescribeVacuumStats(ctx context.Context, clusterName, instanceName, databaseName, schemaName, tableName string) (*dto.VacuumStats, error)
	GetTablesDescribeRowEstimate(ctx context.Context, clusterName, instanceName, databaseName, schemaName, tableName string) (*dto.RowEstimate, error)
	GetPgstattupleAvailable(ctx context.Context, clusterName, instanceName, databaseName string) (bool, error)
	GetReplicationStatus(ctx context.Context, clusterName, instanceName string) ([]dto.ReplicationStatus, error)
	GetReplicationSlots(ctx context.Context, clusterName, instanceName string) (*dto.ReplicationSlots, error)
	GetReplicationWalPosition(ctx context.Context, clusterName, instanceName string) (*dto.WalPosition, error)
	GetReplicationSlotsForecast(ctx context.Context, clusterName, instanceName, fromLsn string, fromTime time.Time) (*dto.ReplicationSlotsForecast, error)
	GetReplicationConfig(ctx context.Context, clusterName, instanceName string) (*dto.ReplicationConfig, error)
	GetReplicationRecovery(ctx context.Context, clusterName, instanceName string) (*dto.ReplicationRecovery, error)
	GetTablesSchemas(ctx context.Context, clusterName, instanceName, databaseName string) ([]string, error)
	GetTablesSearch(ctx context.Context, clusterName, instanceName, databaseName, schemaName, q string, limit int) ([]string, error)
	GetTablesTopKBySize(ctx context.Context, clusterName, instanceName, databaseName string, limit int) ([]dto.TableTopKBySize, error)
	GetTablesCaching(ctx context.Context, clusterName, instanceName, databaseName string, limit, offset int) ([]dto.TableCaching, error)
	GetTablesHitRate(ctx context.Context, clusterName, instanceName, databaseName string) ([]dto.TableHitRate, error)
	GetTablesPartitions(ctx context.Context, clusterName, instanceName, databaseName string) ([]dto.TablePartition, error)
}

const defaultPgStatsView = "pg_catalog.pg_stats"

// Safe to interpolate into SQL.
var validPgIdentifier = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*(\.[a-zA-Z_][a-zA-Z0-9_]*)?$`)

type pgxPoolItem struct {
	Host     config.Host
	Database config.Database
	conn     connParams // holds the password; never log it
	pool     *pgxpool.Pool
}

type PgxPools map[config.ClusterName][]pgxPoolItem

type PgxPool struct {
	mu                    sync.RWMutex
	clusters              config.Clusters
	logSources            LogCapability
	planEvidence          func() PlanEvidenceSource
	pools                 PgxPools
	logger                *zap.Logger
	pgStatsViewConfig     string
	resolvedPgStatsView   sync.Map // *pgxpool.Pool → string (resolved view name)
	resolvedExtSchemas    sync.Map // extSchemaKey → string (quoted extension schema)
	resolvedStatsSources  sync.Map // *pgxpool.Pool → statsSourceEntry
	statsReadable         sync.Map // statsReadableKey → statsReadableEntry
	pgssResetFuncConfig   string
	poolConfig            config.PoolConfig
	schemaLintConfig      schemalint.Config
	sequenceHeadroomCache sync.Map // cluster/instance/database → sequenceHeadroomEntry
	serverVersions        sync.Map // *pgxpool.Pool → serverVersionEntry
	healthDBConcurrency   int
	indexAdvisorConfig    indexadvisor.Config
	sqlParserOnce         sync.Once
	sqlParser             sqlparse.Parser // built on first use, see indexAdvisorParser
	retired               poolCounters    // guarded by mu, see retire
}

type LogCapability interface {
	Supports(cluster config.Cluster) bool
	Streams(cluster config.Cluster) []string
	Severities(cluster config.Cluster) map[string][]string
	WordSearch(cluster config.Cluster) bool
}

// Implemented by the log service, which needs the repository itself, hence a
// resolver evaluated at the first request instead of the value. A nil resolver,
// a nil source or an error all mean the same to the report: it says the plans
// are unavailable rather than claiming they back nothing.
type PlanEvidenceSource interface {
	PlansForQueryIDs(
		ctx context.Context, cluster, stream, database string, from, to time.Time, ids []int64,
	) (insights.PlanWindow, error)
}

func NewRepositoryPgxPool(
	clusters config.Clusters,
	logSources LogCapability,
	planEvidence func() PlanEvidenceSource,
	pgStatsView, pgssResetFunc string,
	poolCfg config.PoolConfig,
	schemaLintCfg schemalint.Config,
	indexAdvisorCfg indexadvisor.Config,
	healthDBConcurrency int,
	logger *zap.Logger,
) Repository {
	p := &PgxPool{
		clusters:            clusters,
		logSources:          logSources,
		planEvidence:        planEvidence,
		pools:               PgxPools{},
		mu:                  sync.RWMutex{},
		logger:              logger,
		pgStatsViewConfig:   pgStatsView,
		pgssResetFuncConfig: pgssResetFunc,
		poolConfig:          poolCfg,
		schemaLintConfig:    schemaLintCfg,
		indexAdvisorConfig:  indexAdvisorCfg,
		healthDBConcurrency: healthDBConcurrency,
	}

	clusterPools.add(p)

	return p
}

// A configured name is used as written (it may carry its own schema); otherwise
// the extension's function, qualified with a schema that need not be on search_path.
func (p *PgxPool) pgssResetFunction(ctx context.Context, pool *pgxpool.Pool) string {
	return resetFunction(p.pgssResetFuncConfig, func() string {
		return p.statsSource(ctx, pool).ResetFunc()
	}, p.logger)
}

func resetFunction(configured string, fallback func() string, logger *zap.Logger) string {
	f := strings.TrimSpace(configured)
	if f == "" {
		return fallback()
	}

	if !validPgIdentifier.MatchString(f) {
		def := fallback()

		logger.Warn("invalid pgss_reset_function, using default",
			zap.String("configured", f), zap.String("default", def))

		return def
	}

	return f
}

func (p *PgxPool) Clusters(ctx context.Context) ([]dto.ClusterInfo, error) {
	err := p.ensurePool(ctx)
	if err != nil {
		return nil, fmt.Errorf("ensure pool: %w", err)
	}

	sources := make(map[config.ClusterName]string)
	supportsLogs := make(map[config.ClusterName]bool)
	wordSearch := make(map[config.ClusterName]bool)
	logStreams := make(map[config.ClusterName][]string)
	logSeverities := make(map[config.ClusterName]map[string][]string)
	hostMeta := make(map[config.ClusterName]map[config.Host]config.HostMeta)
	standbyOf := make(map[config.ClusterName]string)

	if cls, cfgErr := p.clusters.Get(ctx); cfgErr == nil {
		for _, c := range cls {
			sources[c.Name] = c.Source
			hostMeta[c.Name] = c.HostMeta
			standbyOf[c.Name] = c.Labels[config.LabelPatroniStandbyOf]

			if p.logSources == nil {
				continue
			}

			supportsLogs[c.Name] = p.logSources.Supports(c)
			wordSearch[c.Name] = p.logSources.WordSearch(c)
			logStreams[c.Name] = p.logSources.Streams(c)
			logSeverities[c.Name] = p.logSources.Severities(c)
		}
	} else {
		p.logger.Warn("clusters metadata lookup failed; source/supports_logs will be empty",
			zap.Error(cfgErr))
	}

	p.mu.RLock()
	defer p.mu.RUnlock()

	var ret []dto.ClusterInfo

	for clusterName, pools := range p.pools {
		hosts := mapstruct.SliceUniqueMember(pools, func(i pgxPoolItem) config.Host {
			return i.Host
		})

		databases := mapstruct.SliceUniqueMember(pools, func(i pgxPoolItem) string {
			return string(i.Database)
		})

		instances := mapstruct.SliceMap(hosts, func(h config.Host) dto.Instance {
			return dto.Instance{HostName: h, Alias: hostMeta[clusterName][h].Alias}
		})

		ret = append(ret, dto.ClusterInfo{
			Name:               clusterName,
			Source:             sources[clusterName],
			SupportsLogs:       supportsLogs[clusterName],
			SupportsWordSearch: wordSearch[clusterName],
			LogStreams:         logStreams[clusterName],
			LogSeverities:      logSeverities[clusterName],
			Instances:          instances,
			Databases:          databases,
			StandbyOf:          standbyOf[clusterName],
		})
	}

	return ret, nil
}

type poolResult struct {
	clusterName config.ClusterName
	item        pgxPoolItem
}

type hostDbKey struct {
	Host config.Host
	Db   config.Database
}

func (p *PgxPool) ensurePool(ctx context.Context) error {
	type connTask struct {
		cluster config.ClusterName
		host    config.Host
		db      config.Database
		conn    connParams
	}

	p.mu.Lock()

	// Read under p.mu: the snapshot is never older than the one a previous lock
	// holder registered pools from.
	cls, err := p.clusters.Get(ctx)
	if err != nil {
		p.mu.Unlock()

		return fmt.Errorf("config.Clusters.Get | %w", err)
	}

	desired := desiredConns(cls)

	var toClose []*pgxpool.Pool

	for clName, items := range p.pools {
		want, ok := desired[clName]
		if !ok {
			for _, item := range items {
				toClose = append(toClose, item.pool)
			}

			delete(p.pools, clName)
			p.logger.Debug("cluster removed from pool", zap.String("cluster", string(clName)))

			continue
		}
		var kept []pgxPoolItem

		seen := make(map[hostDbKey]bool, len(items))

		for _, item := range items {
			key := hostDbKey{item.Host, item.Database}

			conn, wanted := want.lookup(key)

			switch {
			case !wanted || conn != item.conn:
				toClose = append(toClose, item.pool)
				p.logger.Debug("pool removed",
					zap.String("cluster", string(clName)),
					zap.String("host", string(item.Host)),
					zap.String("database", string(item.Database)),
				)
			case seen[key]:
				// Two ensurePool calls planned the same connection before either
				// registered it; nothing looks a second pool up, so it would idle forever.
				toClose = append(toClose, item.pool)
				p.logger.Debug("duplicate pool dropped",
					zap.String("cluster", string(clName)),
					zap.String("host", string(item.Host)),
					zap.String("database", string(item.Database)),
				)
			default:
				seen[key] = true

				kept = append(kept, item)
			}
		}

		p.pools[clName] = kept
	}

	var tasks []connTask

	for _, cl := range cls {
		if _, ok := p.pools[cl.Name]; !ok {
			p.pools[cl.Name] = make([]pgxPoolItem, 0)
		}

		for _, host := range cl.Hosts {
			for _, db := range cl.Databases {
				found := false

				for _, pp := range p.pools[cl.Name] {
					if pp.Host == host && pp.Database == db {
						found = true

						break
					}
				}

				if !found {
					tasks = append(tasks, connTask{
						cluster: cl.Name,
						host:    host,
						db:      db,
						conn:    desired[cl.Name].hosts[host],
					})
				}
			}
		}
	}

	for _, pool := range toClose {
		p.retire(pool)
	}

	p.mu.Unlock()

	// Close removed pools in background (Close waits for active queries).
	for _, pool := range toClose {
		p.forgetPool(pool)

		go pool.Close()
	}

	if len(tasks) == 0 {
		return nil
	}

	resultsCh := make(chan poolResult, len(tasks))

	var wg sync.WaitGroup
	for _, task := range tasks {
		wg.Add(1)

		go func(t connTask) {
			defer wg.Done()

			pool, err := p.getPool(ctx, t.cluster, t.conn.dsn(t.db))
			if err != nil {
				clusterErrors.WithLabelValues(string(t.cluster), kindConnect).Inc()

				p.logger.Warn("failed to connect to database, skipping",
					zap.String("cluster", string(t.cluster)),
					zap.String("host", string(t.host)),
					zap.String("database", string(t.db)),
					zap.Error(err),
				)

				return
			}

			p.logger.Debug("pool connected",
				zap.String("cluster", string(t.cluster)),
				zap.String("host", string(t.host)),
				zap.String("database", string(t.db)),
			)

			resultsCh <- poolResult{
				clusterName: t.cluster,
				item:        pgxPoolItem{Host: t.host, Database: t.db, conn: t.conn, pool: pool},
			}
		}(task)
	}

	wg.Wait()
	close(resultsCh)

	var dropped []*pgxpool.Pool

	p.mu.Lock()

	// Concurrent ensurePool calls connect without the lock and may have planned
	// from different cluster snapshots: the latest snapshot decides which pool stays.
	if latest, err := p.clusters.Get(ctx); err == nil {
		desired = desiredConns(latest)
	}

	for r := range resultsCh {
		key := hostDbKey{r.item.Host, r.item.Database}
		if conn, ok := desired[r.clusterName].lookup(key); !ok || conn != r.item.conn {
			dropped = append(dropped, r.item.pool)

			continue
		}

		items := p.pools[r.clusterName]
		i := slices.IndexFunc(items, func(it pgxPoolItem) bool { return it.Host == key.Host && it.Database == key.Db })

		switch {
		case i < 0:
			p.pools[r.clusterName] = append(items, r.item)
		case items[i].conn == r.item.conn:
			dropped = append(dropped, r.item.pool)
		default:
			dropped = append(dropped, items[i].pool)
			next := slices.Clone(items)
			next[i] = r.item
			p.pools[r.clusterName] = next
		}
	}

	for _, pool := range dropped {
		p.retire(pool)
	}

	p.mu.Unlock()

	for _, pool := range dropped {
		p.logger.Debug("pool closed after a concurrent connect")
		p.forgetPool(pool)

		go pool.Close()
	}

	return nil
}

type connParams struct {
	User, Password, Address, Port string
}

// url.URL escapes credentials containing @ : / or ?.
func (c connParams) dsn(db config.Database) string {
	u := url.URL{ //nolint:exhaustruct
		Scheme: "postgres",
		User:   url.UserPassword(c.User, c.Password),
		Host:   net.JoinHostPort(c.Address, c.Port),
		Path:   "/" + string(db),
	}

	return u.String()
}

func hostConn(cl config.Cluster, host config.Host) connParams {
	return connParams{
		User:     cl.UserName,
		Password: cl.Password,
		Address:  cmp.Or(cl.HostMeta[host].Address, string(host)),
		Port:     hostPort(cl, host),
	}
}

type clusterConns struct {
	hosts map[config.Host]connParams
	dbs   map[config.Database]bool
}

func (c clusterConns) lookup(key hostDbKey) (connParams, bool) {
	conn, ok := c.hosts[key.Host]
	if !ok || !c.dbs[key.Db] {
		return connParams{}, false //nolint:exhaustruct
	}

	return conn, true
}

func desiredConns(cls []config.Cluster) map[config.ClusterName]clusterConns {
	desired := make(map[config.ClusterName]clusterConns, len(cls))

	for _, cl := range cls {
		want, ok := desired[cl.Name]
		if !ok {
			want = clusterConns{
				hosts: make(map[config.Host]connParams, len(cl.Hosts)),
				dbs:   make(map[config.Database]bool, len(cl.Databases)),
			}
			desired[cl.Name] = want
		}

		for _, host := range cl.Hosts {
			want.hosts[host] = hostConn(cl, host)
		}

		for _, db := range cl.Databases {
			want.dbs[db] = true
		}
	}

	return desired
}

func poolDSN(cl config.Cluster, host config.Host, db config.Database) string {
	return hostConn(cl, host).dsn(db)
}

func hostPort(cl config.Cluster, host config.Host) string {
	return cmp.Or(cl.HostMeta[host].Port, cl.Port, "5432")
}

// One pool per (host, database) under a single monitoring role: pgx's default
// MaxConns = max(4, NumCPU) multiplies badly behind a per-user pooler (Odyssey/
// PgBouncer pool_size). Small pool, short idle time; db_pool /
// autosnapshot_db_pool override per field.
const (
	defaultPoolMaxConns        = 4
	defaultPoolMaxConnIdleTime = 2 * time.Minute
)

func (p *PgxPool) getPool(ctx context.Context, cluster config.ClusterName, dsn string) (*pgxpool.Pool, error) {
	databaseConfig, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("pgxpool.ParseConfig | %w", err)
	}

	databaseConfig.ConnConfig.ConnectTimeout = poolConnectTimeout
	databaseConfig.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	databaseConfig.ConnConfig.Tracer = newClusterTracer(cluster)

	databaseConfig.MaxConns = defaultPoolMaxConns
	if p.poolConfig.MaxConns > 0 {
		databaseConfig.MaxConns = p.poolConfig.MaxConns
	}

	databaseConfig.MaxConnIdleTime = defaultPoolMaxConnIdleTime
	if p.poolConfig.MaxConnIdleTime > 0 {
		databaseConfig.MaxConnIdleTime = p.poolConfig.MaxConnIdleTime
	}

	if p.poolConfig.MaxConnLifetime > 0 {
		databaseConfig.MaxConnLifetime = p.poolConfig.MaxConnLifetime
	}

	if databaseConfig.ConnConfig.RuntimeParams == nil {
		databaseConfig.ConnConfig.RuntimeParams = make(map[string]string)
	}

	maps.Copy(databaseConfig.ConnConfig.RuntimeParams, runtimeParams)

	connectCtx, cancel := context.WithTimeout(ctx, poolConnectTimeout)
	defer cancel()

	ret, err := pgxpool.NewWithConfig(connectCtx, databaseConfig)
	if err != nil {
		return nil, fmt.Errorf("pgxpool.NewWithConfig | %w", err)
	}

	return ret, nil
}

// Extensions the SQL templates address by name; commonly installed into a
// dedicated schema outside search_path. Query statistics are resolved
// separately, see statsSourceDefs.
const (
	extPgss        = "pg_stat_statements"
	extPgstattuple = "pgstattuple"
)

const extensionSchemaQuery = `
SELECT n.nspname
FROM pg_catalog.pg_extension e
JOIN pg_catalog.pg_namespace n ON n.oid = e.extnamespace
WHERE e.extname::text = $1`

// Per pool, not per host: pg_extension is per-database, so each database of one
// instance may hold the extension in a different schema.
type extSchemaKey struct {
	pool *pgxpool.Pool
	ext  string
}

// A miss is held briefly so CREATE EXTENSION needs no restart; a hit is held
// long, but ALTER EXTENSION … SET SCHEMA must not need one either.
type extSchemaEntry struct {
	schema  string
	expires time.Time
}

const (
	extSchemaMissTTL = time.Minute
	extSchemaHitTTL  = time.Hour
)

// "" when the extension is absent or the catalog is unreadable: the caller's
// query then fails on its own terms.
func (p *PgxPool) extensionSchema(ctx context.Context, pool *pgxpool.Pool, ext string) string {
	key := extSchemaKey{pool: pool, ext: ext}
	if v, ok := p.resolvedExtSchemas.Load(key); ok {
		entry := v.(extSchemaEntry)
		if time.Now().Before(entry.expires) {
			return entry.schema
		}
	}

	queryCtx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()

	var schema string

	err := pool.QueryRow(queryCtx, extensionSchemaQuery, ext).Scan(&schema)
	if err != nil {
		if !errors.Is(err, pgx.ErrNoRows) {
			p.logger.Warn("extension schema lookup failed",
				zap.String("extension", ext), zap.Error(err))
		}

		p.resolvedExtSchemas.Store(key, extSchemaEntry{schema: "", expires: time.Now().Add(extSchemaMissTTL)})

		return ""
	}

	quoted := pgx.Identifier{schema}.Sanitize()
	p.resolvedExtSchemas.Store(key, extSchemaEntry{schema: quoted, expires: time.Now().Add(extSchemaHitTTL)})

	p.logger.Debug("extension schema resolved",
		zap.String("extension", ext), zap.String("schema", quoted))

	return quoted
}

func (p *PgxPool) forgetPool(pool *pgxpool.Pool) {
	p.resolvedPgStatsView.Delete(pool)
	p.resolvedStatsSources.Delete(pool)
	p.serverVersions.Delete(pool)

	p.resolvedExtSchemas.Range(func(k, _ any) bool {
		if key, ok := k.(extSchemaKey); ok && key.pool == pool {
			p.resolvedExtSchemas.Delete(k)
		}

		return true
	})

	p.statsReadable.Range(func(k, _ any) bool {
		if key, ok := k.(statsReadableKey); ok && key.pool == pool {
			p.statsReadable.Delete(k)
		}

		return true
	})
}

const lockTimeout = "1s"

const rollbackTimeout = 5 * time.Second

// Lets the same callback run outside a transaction.
type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// A table held by DDL (ALTER TABLE, VACUUM FULL, REINDEX) fails with SQLSTATE
// 55P03, reported as 423, instead of stalling until the query deadline.
func (p *PgxPool) withLockTimeout(ctx context.Context, pool *pgxpool.Pool, fn func(querier) error) error {
	return p.withTxSettings(ctx, pool, []string{"SET LOCAL lock_timeout = '" + lockTimeout + "'"}, fn)
}

// SET LOCAL, not a session SET or startup parameter: PgBouncer refuses untracked
// startup parameters and transaction pooling discards session state, while a
// transaction stays on one backend.
//
// A statement-mode pooler rejects BEGIN; the query then runs without the
// settings, bounded only by the context deadline.
func (p *PgxPool) withTxSettings(ctx context.Context, pool *pgxpool.Pool, settings []string, fn func(querier) error) error {
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly}) //nolint:exhaustruct
	if err != nil {
		p.logger.Debug("no transaction available, running without transaction settings", zap.Error(err))

		return fn(pool)
	}

	// Always roll back so the transaction does not outlive the request as an
	// idle-in-transaction session. It survives a cancelled ctx (else pgx destroys
	// the connection) but has its own deadline so an unresponsive backend cannot
	// hold the caller.
	defer func() {
		rbCtx, rbCancel := context.WithTimeout(context.WithoutCancel(ctx), rollbackTimeout)
		defer rbCancel()

		_ = tx.Rollback(rbCtx)
	}()

	for _, stmt := range settings {
		if _, err := tx.Exec(ctx, stmt); err != nil {
			return fmt.Errorf("%s | %w", stmt, err)
		}
	}

	return fn(tx)
}

// Bare object when the schema is unknown.
func qualify(schema, object string) string {
	if schema == "" {
		return object
	}

	return schema + "." + object
}

// Qualified in the SQL instead of extending search_path: transaction-pooling
// poolers discard session state (Odyssey's pool_discard issues RESET ALL;
// PgBouncer hands the next query to another backend).
type pgssTemplateData struct {
	Pgss     string
	PgssInfo string
}

func (p *PgxPool) pgssTemplateData(ctx context.Context, pool *pgxpool.Pool) pgssTemplateData {
	src := p.statsSource(ctx, pool)

	return pgssTemplateData{
		Pgss:     src.Relation(),
		PgssInfo: src.InfoRelation(),
	}
}

type statsPreloadedTemplateData struct {
	StatsPreloaded string
}

type pgstattupleTemplateData struct {
	PgstattupleApprox string
}

func (p *PgxPool) pgstattupleTemplateData(ctx context.Context, pool *pgxpool.Pool) pgstattupleTemplateData {
	return pgstattupleTemplateData{
		PgstattupleApprox: qualify(p.extensionSchema(ctx, pool, extPgstattuple), "pgstattuple_approx"),
	}
}

// A custom view need not carry `inherited` (only the index advisor reads it), so
// its absence degrades one query instead of costing the whole view.
type pgStatsViewInfo struct {
	Name         string
	HasInherited bool
}

var defaultPgStatsViewInfo = pgStatsViewInfo{Name: defaultPgStatsView, HasInherited: true}

func (p *PgxPool) resolvePgStatsView(ctx context.Context, pool *pgxpool.Pool) pgStatsViewInfo {
	if v, ok := p.resolvedPgStatsView.Load(pool); ok {
		return v.(pgStatsViewInfo)
	}

	configured := p.pgStatsViewConfig
	if configured == "" || !validPgIdentifier.MatchString(configured) {
		if configured != "" {
			p.logger.Warn("pg_stats_view has invalid identifier format, using default",
				zap.String("pg_stats_view", configured))
		}

		p.resolvedPgStatsView.Store(pool, defaultPgStatsViewInfo)

		return defaultPgStatsViewInfo
	}

	// A view short of a column the templates read would fail mid-page, where the
	// fallback is no longer available.
	checkCtx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()

	result := defaultPgStatsViewInfo

	_, err := pool.Exec(checkCtx,
		"SELECT schemaname, tablename, attname, null_frac, n_distinct, avg_width FROM "+
			configured+" LIMIT 0")
	if err != nil {
		p.logger.Warn("pg_stats_view not usable, falling back to pg_catalog.pg_stats",
			zap.String("pg_stats_view", configured),
			zap.Error(err))
	} else {
		// Probed apart from the required set: the index advisor prefers the
		// inherited row of a partitioned table but does without it.
		_, errInherited := pool.Exec(checkCtx, "SELECT inherited FROM "+configured+" LIMIT 0")
		result = pgStatsViewInfo{Name: configured, HasInherited: errInherited == nil}

		p.logger.Debug("using custom pg_stats_view",
			zap.String("pg_stats_view", configured),
			zap.Bool("has_inherited", result.HasInherited))
	}

	p.resolvedPgStatsView.Store(pool, result)

	return result
}
