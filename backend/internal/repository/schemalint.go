package repository

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"github.com/dbulashev/dasha/internal/enums"
	"github.com/dbulashev/dasha/internal/query"
	"github.com/dbulashev/dasha/internal/schemalint"
)

const (
	// A check that outruns it becomes a skip, so the others still produce a report.
	schemaLintCheckTimeout = 15 * time.Second
	// A schema with a systematic defect must not produce an unbounded response.
	schemaLintMaxRowsPerCheck = 5000
	// The whole instance sweep, not one database.
	schemaLintSweepTimeout = 2 * time.Minute
	schemaLintMaxDatabases = 30
	// Runs inside a health-score request, polled from the home page, which must
	// answer even when one database does not.
	schemaLintHeadroomTimeout = 20 * time.Second
	// Short because the cause is usually transient; without it a query that fails
	// every time would make every poll wait out its timeout.
	schemaLintFailureTTL = 30 * time.Second
	// Not a check, but its absence changes the report (no rollup), so it is reported as a skip.
	partitionRootsCode = "partition_roots"
)

// The only thing cached between requests: the health score reads it on every
// home page poll, and it costs a read of every sequence in the instance. A
// failed probe is stored too, on a shorter TTL.
type sequenceHeadroomEntry struct {
	worst     float64
	known     bool
	expiresAt time.Time
}

// A failing check is recorded as a skip, not a report failure: a check that did
// not run must not read as clean.
//
// Never cached: the page is opened right after changing something, and a stale
// answer is worse than the catalog scan it saves.
func (p *PgxPool) GetSchemaLintReport(
	ctx context.Context,
	clusterName, instanceName, databaseName string,
) (schemalint.Report, error) {
	pool, err := p.getPoolByClusterNameAndInstance(ctx, clusterName, instanceName, databaseName)
	if err != nil {
		return schemalint.Report{}, fmt.Errorf("GetSchemaLintReport | %w", err)
	}

	return p.schemaLintReportForPool(ctx, clusterName, poolDatabase(pool, databaseName), pool)
}

func poolDatabase(pool *pgxpool.Pool, requested string) string {
	if requested != "" {
		return requested
	}

	if cfg := pool.Config(); cfg != nil && cfg.ConnConfig != nil {
		return cfg.ConnConfig.Database
	}

	return requested
}

// How close to its ceiling the worst sequence is (0..1). Runs one query, not
// the whole report: the score is polled and must not drag a catalog scan.
//
// An empty databaseName means the whole instance: a sequence stops writes in
// whichever database holds it, so one database's answer could report an
// unhealthy instance as healthy.
func (p *PgxPool) GetSequenceHeadroom(
	ctx context.Context,
	clusterName, instanceName, databaseName string,
) (float64, bool, error) {
	if databaseName != "" {
		// Same bound as the instance-wide sweep below.
		ctx, cancel := context.WithTimeout(ctx, schemaLintHeadroomTimeout)
		defer cancel()

		pool, err := p.getPoolByClusterNameAndInstance(ctx, clusterName, instanceName, databaseName)
		if err != nil {
			return 0, false, fmt.Errorf("GetSequenceHeadroom | %w", err)
		}

		return p.sequenceHeadroomForPool(ctx, clusterName, instanceName, poolDatabase(pool, databaseName), pool)
	}

	pools, err := p.instanceDatabasePools(ctx, clusterName, instanceName)
	if err != nil {
		return 0, false, fmt.Errorf("GetSequenceHeadroom | %w", err)
	}

	ctx, cancel := context.WithTimeout(ctx, schemaLintHeadroomTimeout)
	defer cancel()

	type probe struct {
		worst float64
		known bool
		err   error
	}

	probes := make([]probe, len(pools))

	forEachLimited(p.healthDatabaseConcurrency(), pools, func(i int, dbp schemaLintDBPool) {
		if ctx.Err() != nil {
			return
		}

		probes[i].worst, probes[i].known, probes[i].err = p.sequenceHeadroomForPool(ctx, clusterName, instanceName, dbp.database, dbp.pool)
	})

	var (
		worst    float64
		known    bool
		firstErr error
	)

	for _, pr := range probes {
		if pr.err != nil {
			if firstErr == nil {
				firstErr = pr.err
			}

			continue
		}

		if !pr.known {
			continue
		}

		known = true
		if pr.worst > worst {
			worst = pr.worst
		}
	}

	// One unreadable database among several is not a reason to drop the number
	// the others produced; nothing readable at all is.
	if !known && firstErr != nil {
		return 0, false, firstErr
	}

	return worst, known, nil
}

// Failures are cached too, briefly: a query that fails every time must not cost
// its timeout on every poll. Never queues for a connection: with no free slot
// it returns the last value, even an expired one.
func (p *PgxPool) sequenceHeadroomForPool(
	ctx context.Context,
	clusterName, instanceName, databaseName string,
	pool *pgxpool.Pool,
) (float64, bool, error) {
	key := sequenceHeadroomCacheKey(clusterName, instanceName, databaseName)

	var (
		last    sequenceHeadroomEntry
		hasLast bool
	)

	if cached, ok := p.sequenceHeadroomCache.Load(key); ok {
		last, hasLast = cached.(sequenceHeadroomEntry)
		if hasLast && time.Now().Before(last.expiresAt) {
			return last.worst, last.known, nil
		}
	}

	if !hasFreeConn(pool) {
		if hasLast {
			return last.worst, last.known, nil
		}

		return 0, false, nil
	}

	worst, known, err := p.readSequenceHeadroom(ctx, pool)
	if err != nil {
		// Not when it is the caller's own deadline that expired: that says nothing
		// about this database, and remembering it would blind the next poll too.
		if ctx.Err() == nil {
			p.storeSequenceHeadroom(key, 0, false, schemaLintFailureTTL)
		}

		return 0, false, fmt.Errorf("GetSequenceHeadroom | %s | %w", databaseName, err)
	}

	p.storeSequenceHeadroom(key, worst, known, p.schemaLintConfig.SequenceCacheTTLOrDefault())

	return worst, known, nil
}

func (p *PgxPool) readSequenceHeadroom(ctx context.Context, pool *pgxpool.Pool) (float64, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, schemaLintCheckTimeout)
	defer cancel()

	vNum, err := p.getServerVersionNum(ctx, pool)
	if err != nil {
		return 0, false, err
	}

	qStr, err := query.Get(vNum, enums.QuerySchemaLintSequencesUsage, nil)
	if err != nil {
		return 0, false, err
	}

	conn, err := p.acquireConn(ctx, pool)
	if err != nil {
		return 0, false, err
	}
	defer conn.Release()

	var in schemalint.Inputs

	// Truncation is ignored: the query orders by free_pct nulls first, so the
	// worst sequence is always in what was read.
	if _, err := p.runSchemaLintQuery(ctx, conn, qStr, enums.QuerySchemaLintSequencesUsage, &in); err != nil {
		return 0, false, err
	}

	worst, known := schemalint.WorstSequenceUsage(in.Sequences, p.schemaLintConfig)

	return worst, known, nil
}

func (p *PgxPool) storeSequenceHeadroom(key string, worst float64, known bool, ttl time.Duration) {
	p.sequenceHeadroomCache.Store(key, sequenceHeadroomEntry{
		worst:     worst,
		known:     known,
		expiresAt: time.Now().Add(ttl),
	})
}

func sequenceHeadroomCacheKey(clusterName, instanceName, databaseName string) string {
	return clusterName + "/" + instanceName + "/" + databaseName
}

// Shared by the single-database report and the sweep, which holds pools, not names.
func (p *PgxPool) schemaLintReportForPool(
	ctx context.Context,
	clusterName, databaseName string,
	pool *pgxpool.Pool,
) (schemalint.Report, error) {
	vNum, err := p.getServerVersionNum(ctx, pool)
	if err != nil {
		return schemalint.Report{}, fmt.Errorf("get server version | %w", err)
	}

	started := time.Now()
	report := schemalint.BuildReport(p.collectSchemaLint(ctx, pool, vNum), p.schemaLintConfig)
	report.DurationMs = time.Since(started).Milliseconds()

	p.logSchemaLintSkips(clusterName, databaseName, report.Skipped)

	return report, nil
}

// Sequential, capped and time-bounded: dozens of databases must not turn one
// page load into a catalog scan storm. An unreadable database is marked failed,
// not reported clean.
func (p *PgxPool) GetSchemaLintSummary(
	ctx context.Context,
	clusterName, instanceName string,
) ([]schemalint.DatabaseSummary, error) {
	pools, err := p.instanceDatabasePools(ctx, clusterName, instanceName)
	if err != nil {
		return nil, fmt.Errorf("GetSchemaLintSummary | %w", err)
	}

	ctx, cancel := context.WithTimeout(ctx, schemaLintSweepTimeout)
	defer cancel()

	out := make([]schemalint.DatabaseSummary, 0, len(pools))

	for _, dbp := range pools {
		report, err := p.schemaLintReportForPool(ctx, clusterName, dbp.database, dbp.pool)
		if err != nil {
			p.logger.Warn("schema lint sweep: database unreadable",
				zap.String("cluster", clusterName),
				zap.String("instance", instanceName),
				zap.String("database", dbp.database),
				zap.Error(err))

			out = append(out, schemalint.DatabaseSummary{Database: dbp.database, Failed: true})

			continue
		}

		out = append(out, schemalint.DatabaseSummary{
			Database: dbp.database,
			Error:    report.Summary[schemalint.LevelError],
			Warning:  report.Summary[schemalint.LevelWarning],
			Notice:   report.Summary[schemalint.LevelNotice],
			Skipped:  report.NotRun(),
		})
	}

	return out, nil
}

type schemaLintDBPool struct {
	database string
	pool     *pgxpool.Pool
}

func (p *PgxPool) instanceDatabasePools(
	ctx context.Context,
	clusterName, instanceName string,
) ([]schemaLintDBPool, error) {
	if err := p.ensurePool(ctx); err != nil {
		return nil, fmt.Errorf("ensure pool | %w", err)
	}

	p.mu.RLock()

	var pools []schemaLintDBPool

	seen := make(map[string]bool)

	for cluster, items := range p.pools {
		if cluster.String() != clusterName {
			continue
		}

		for _, it := range items {
			if it.Host.String() != instanceName {
				continue
			}

			db := string(it.Database)
			if seen[db] {
				continue
			}

			seen[db] = true

			pools = append(pools, schemaLintDBPool{database: db, pool: it.pool})
		}
	}

	p.mu.RUnlock()

	if len(pools) == 0 {
		return nil, fmt.Errorf("%w | %s/%s", ErrNotFound, clusterName, instanceName)
	}

	// Sorted for a stable visit order; capped so a database per tenant cannot stall the page.
	slices.SortFunc(pools, func(a, b schemaLintDBPool) int {
		return strings.Compare(a.database, b.database)
	})

	if len(pools) > schemaLintMaxDatabases {
		pools = pools[:schemaLintMaxDatabases]
	}

	return pools, nil
}

// Sequential: the pool has four connections by default and is shared with the
// pages the user is looking at, so parallel catalog scans would crowd them out.
func (p *PgxPool) collectSchemaLint(ctx context.Context, pool *pgxpool.Pool, vNum int) schemalint.Inputs {
	plans, skips := schemalint.Plan(p.schemaLintConfig, vNum)

	in := schemalint.Inputs{ServerVersionNum: vNum, Skipped: skips}

	needsRoots := false

	for _, plan := range plans {
		qStr, err := query.Get(vNum, plan.Query, nil)
		if err != nil {
			in.Skipped = append(in.Skipped, skipForCodes(plan.Codes, schemalint.SkipError, "template unavailable")...)
			continue
		}

		// Merged only once the query has finished: a check that dies mid-cursor
		// must not leave half its findings next to its own skip.
		var scratch schemalint.Inputs

		truncated, err := p.runSchemaLintQuery(ctx, pool, qStr, plan.Query, &scratch)
		if err != nil {
			in.Skipped = append(in.Skipped, skipForCodes(plan.Codes, classifySchemaLintError(err), skipDetail(err))...)
			continue
		}

		mergeSchemaLintInputs(&in, scratch)

		in.Truncated = in.Truncated || truncated

		needsRoots = needsRoots || planCollapses(plan.Codes)
	}

	if needsRoots {
		roots, truncated, err := p.getPartitionRoots(ctx, pool, vNum)
		if err != nil {
			// Without the map every partition reports separately: noisy, but the
			// findings are correct, so this is a skip, not an error.
			in.Skipped = append(in.Skipped, schemalint.Skip{
				Code:   partitionRootsCode,
				Reason: classifySchemaLintError(err),
				Detail: skipDetail(err),
			})
		}

		// A partly read map leaves partitions unrolled; same flag as a capped
		// check: what is on screen is not the finished answer.
		in.Truncated = in.Truncated || truncated
		in.PartitionRoots = roots
	}

	return in
}

// Only the row slices are merged; skips, version and truncation are the caller's.
func mergeSchemaLintInputs(dst *schemalint.Inputs, src schemalint.Inputs) {
	dst.Sequences = append(dst.Sequences, src.Sequences...)
	dst.RelationKeys = append(dst.RelationKeys, src.RelationKeys...)
	dst.SchemaPrivileges = append(dst.SchemaPrivileges, src.SchemaPrivileges...)
	dst.Unlogged = append(dst.Unlogged, src.Unlogged...)
	dst.UUIDLikeColumns = append(dst.UUIDLikeColumns, src.UUIDLikeColumns...)
	dst.WithoutFk = append(dst.WithoutFk, src.WithoutFk...)
	dst.WithoutColumns = append(dst.WithoutColumns, src.WithoutColumns...)
	dst.UnsafeNames = append(dst.UnsafeNames, src.UnsafeNames...)
	dst.InvalidConstrs = append(dst.InvalidConstrs, src.InvalidConstrs...)
	dst.FkTypeMismatch = append(dst.FkTypeMismatch, src.FkTypeMismatch...)
	dst.FkNullable = append(dst.FkNullable, src.FkNullable...)
	dst.FkSimilar = append(dst.FkSimilar, src.FkSimilar...)
	dst.IndexSimilar = append(dst.IndexSimilar, src.IndexSimilar...)
	dst.BtreeOnArray = append(dst.BtreeOnArray, src.BtreeOnArray...)
}

// Whether the partition roots query is worth running.
func planCollapses(codes []string) bool {
	for _, chk := range schemalint.Registry() {
		for _, code := range codes {
			if chk.Code == code && chk.CollapseParts {
				return true
			}
		}
	}

	return false
}

// Their SQL serves pages of its own and takes no limit parameter, so the cap is
// applied while scanning.
var borrowedQueries = map[enums.Query]bool{
	enums.QueryConstraintsInvalidConstraints: true,
	enums.QueryFksTypeMismatch:               true,
	enums.QueryFksPossibleNulls:              true,
	enums.QueryFksPossibleSimilar1:           true,
	enums.QueryIndexesSimilar3:               true,
	enums.QueryIndexesBtreeOnArray:           true,
}

func (p *PgxPool) runSchemaLintQuery(
	ctx context.Context,
	pool querier,
	qStr string,
	q enums.Query,
	in *schemalint.Inputs,
) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, schemaLintCheckTimeout)
	defer cancel()

	// One row over the cap reveals truncation.
	args := []any{schemaLintMaxRowsPerCheck + 1}
	if borrowedQueries[q] {
		args = nil
	}

	rows, err := pool.Query(ctx, qStr, args...)
	if err != nil {
		return false, err
	}
	defer rows.Close()

	count := 0
	truncated := false

	for rows.Next() {
		count++
		if count > schemaLintMaxRowsPerCheck {
			truncated = true
			break
		}

		if err := scanSchemaLintRow(rows, q, in); err != nil {
			return false, err
		}
	}

	if err := rows.Err(); err != nil {
		return false, err
	}

	return truncated, nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanSchemaLintRow(rows rowScanner, q enums.Query, in *schemalint.Inputs) error {
	switch q {
	case enums.QuerySchemaLintSequencesUsage:
		var (
			r       schemalint.SequenceRow
			freePct pgtype.Float8
		)

		if err := rows.Scan(&r.Schema, &r.Object, &r.LastValue, &r.LastValueKnown,
			&r.MaxValue, &r.MinValue, &freePct, &r.OwnedBy, &r.OwnedColumnType); err != nil {
			return err
		}

		// NULL means maxvalue = minvalue: a single-value sequence, exhausted by definition.
		if freePct.Valid {
			r.FreePct = freePct.Float64
		}

		in.Sequences = append(in.Sequences, r)

	case enums.QuerySchemaLintRelationsWithoutKey:
		var r schemalint.RelationKeyRow

		if err := rows.Scan(&r.Schema, &r.Object, &r.HasUnique, &r.UniqueNullable); err != nil {
			return err
		}

		in.RelationKeys = append(in.RelationKeys, r)

	case enums.QuerySchemaLintPublicCreatePrivileges:
		var r schemalint.SchemaPrivilegeRow

		if err := rows.Scan(&r.Schema, &r.Owner); err != nil {
			return err
		}

		in.SchemaPrivileges = append(in.SchemaPrivileges, r)

	case enums.QuerySchemaLintUnloggedObjects:
		var r schemalint.UnloggedRow

		if err := rows.Scan(&r.Schema, &r.Object, &r.RelKind); err != nil {
			return err
		}

		in.Unlogged = append(in.Unlogged, r)

	case enums.QuerySchemaLintUuidLikeColumns:
		var r schemalint.ColumnRow

		if err := rows.Scan(&r.Schema, &r.Object, &r.Column, &r.ColumnType); err != nil {
			return err
		}

		in.UUIDLikeColumns = append(in.UUIDLikeColumns, r)

	case enums.QuerySchemaLintRelationsWithoutFk:
		var r schemalint.RelationRow

		if err := rows.Scan(&r.Schema, &r.Object); err != nil {
			return err
		}

		in.WithoutFk = append(in.WithoutFk, r)

	case enums.QuerySchemaLintRelationsWithoutColumns:
		var r schemalint.RelationRow

		if err := rows.Scan(&r.Schema, &r.Object); err != nil {
			return err
		}

		in.WithoutColumns = append(in.WithoutColumns, r)

	case enums.QuerySchemaLintUnsafeNames:
		var r schemalint.NameRow

		if err := rows.Scan(&r.Schema, &r.Object, &r.RelKind, &r.Reserved); err != nil {
			return err
		}

		in.UnsafeNames = append(in.UnsafeNames, r)

	case enums.QueryConstraintsInvalidConstraints:
		var r schemalint.ConstraintRow

		if err := rows.Scan(&r.Schema, &r.Object, &r.Constraint, &r.ReferencedSchema, &r.ReferencedTable); err != nil {
			return err
		}

		in.InvalidConstrs = append(in.InvalidConstrs, r)

	case enums.QueryFksTypeMismatch:
		var (
			r                 schemalint.PairRow
			toSchema, toRel   string
			fromAtts, toAttrs []string
		)

		if err := rows.Scan(&r.Schema, &r.First, &r.Object, &fromAtts, &toSchema, &toRel, &toAttrs); err != nil {
			return err
		}

		r.Second = toSchema + "." + toRel
		in.FkTypeMismatch = append(in.FkTypeMismatch, r)

	case enums.QueryFksPossibleNulls:
		var (
			r    schemalint.PairRow
			atts []string
		)

		if err := rows.Scan(&r.Schema, &r.First, &r.Object, &atts); err != nil {
			return err
		}

		r.Second = strings.Join(atts, ", ")
		in.FkNullable = append(in.FkNullable, r)

	case enums.QueryFksPossibleSimilar1:
		var r schemalint.PairRow

		if err := rows.Scan(&r.Schema, &r.Object, &r.First, &r.Second); err != nil {
			return err
		}

		in.FkSimilar = append(in.FkSimilar, r)

	case enums.QueryIndexesSimilar3:
		var (
			r          schemalint.PairRow
			simplified string
			def1, def2 string
			used1      pgtype.Text
			used2      pgtype.Text
		)

		if err := rows.Scan(&r.Schema, &r.Object, &r.First, &r.Second,
			&simplified, &def1, &def2, &used1, &used2); err != nil {
			return err
		}

		in.IndexSimilar = append(in.IndexSimilar, r)

	case enums.QueryIndexesBtreeOnArray:
		var r schemalint.PairRow

		if err := rows.Scan(&r.Schema, &r.Object, &r.First); err != nil {
			return err
		}

		in.BtreeOnArray = append(in.BtreeOnArray, r)

	default:
		return fmt.Errorf("schema lint: no scanner for query %s", q)
	}

	return nil
}

func (p *PgxPool) getPartitionRoots(
	ctx context.Context,
	pool *pgxpool.Pool,
	vNum int,
) (map[schemalint.ObjectRef]schemalint.ObjectRef, bool, error) {
	qStr, err := query.Get(vNum, enums.QuerySchemaLintPartitionRoots, nil)
	if err != nil {
		return nil, false, fmt.Errorf("getPartitionRoots | %w", err)
	}

	ctx, cancel := context.WithTimeout(ctx, schemaLintCheckTimeout)
	defer cancel()

	// Thousands of partitions must not pull an unbounded map into memory. One row
	// over the cap marks the map incomplete, which the report must say: an
	// unrolled partition looks like a table with a defect of its own.
	rows, err := pool.Query(ctx, qStr, schemaLintMaxRowsPerCheck+1)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()

	var (
		roots     = make(map[schemalint.ObjectRef]schemalint.ObjectRef)
		truncated bool
	)

	for rows.Next() {
		if len(roots) >= schemaLintMaxRowsPerCheck {
			truncated = true
			break
		}

		var child, root schemalint.ObjectRef

		if err := rows.Scan(&child.Schema, &child.Object, &root.Schema, &root.Object); err != nil {
			return nil, false, err
		}

		roots[child] = root
	}

	if err := rows.Err(); err != nil {
		return nil, false, err
	}

	return roots, truncated, nil
}

func skipForCodes(codes []string, reason schemalint.SkipReason, detail string) []schemalint.Skip {
	out := make([]schemalint.Skip, 0, len(codes))
	for _, code := range codes {
		out = append(out, schemalint.Skip{Code: code, Reason: reason, Detail: detail})
	}

	return out
}

func classifySchemaLintError(err error) schemalint.SkipReason {

	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok {
		switch pgErr.Code {
		case insufficientPrivilegeCode:
			return schemalint.SkipInsufficientPrivileges
		case undefinedTableCode, undefinedColumnCode, undefinedFunctionCode:
			// The catalog the check reads is absent: an older or differently built server, not a fault.
			return schemalint.SkipUnsupportedVersion
		}
	}

	return schemalint.SkipError
}

// skipDetail keeps the reason short and free of anything read from the database:
// a SQLSTATE, or the fact that time ran out.
func skipDetail(err error) string {
	if IsTimeout(err) {
		return "timeout"
	}

	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok {
		return "SQLSTATE " + pgErr.Code
	}

	return "query failed"
}

// The API shows only a sanitized detail; an operator needs more than that.
func (p *PgxPool) logSchemaLintSkips(clusterName, databaseName string, skips []schemalint.Skip) {
	for _, s := range skips {
		if s.Reason == schemalint.SkipError {
			p.logger.Warn("schema lint check failed",
				zap.String("cluster", clusterName),
				zap.String("database", databaseName),
				zap.String("check", s.Code),
				zap.String("detail", s.Detail))
		}
	}
}
