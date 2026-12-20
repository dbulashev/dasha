package repository

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.uber.org/zap"

	"github.com/dbulashev/dasha/internal/enums"
	"github.com/dbulashev/dasha/internal/indexadvisor"
	"github.com/dbulashev/dasha/internal/logs/source"
	"github.com/dbulashev/dasha/internal/pkg/sanitize"
	"github.com/dbulashev/dasha/internal/query"
	"github.com/dbulashev/dasha/internal/sqlparse"
)

const (
	indexAdvisorQueryTimeout = 15 * time.Second
	// Generous: a partly read catalog is wrong, and a missed index makes a duplicate
	// candidate look new.
	indexAdvisorMaxCatalogRows = 100000
)

// GetIndexAdvisorReport covers every host of the cluster and takes no instance:
// pg_stat_statements is per-instance, so a statement run only on a replica is
// invisible from the primary. Indexes are replicated, so one candidate list serves all.
//
// Never cached, since a stale answer right after a change is worse; only the
// statement parse is cached.
func (p *PgxPool) GetIndexAdvisorReport(
	ctx context.Context,
	clusterName, databaseName string,
	excludeUsers []string,
) (indexadvisor.Report, error) {
	// Build times only itself; the cost is the catalog reads and the parsing here.
	started := time.Now()

	cfg := p.indexAdvisorConfig.WithDefaults()

	ctx, cancel := context.WithTimeout(ctx, cfg.Timeout)
	defer cancel()

	hostPools, err := p.getHostPoolsByClusterAndDatabase(ctx, clusterName, databaseName)
	if err != nil {
		return indexadvisor.Report{}, fmt.Errorf("GetIndexAdvisorReport | %w", err)
	}

	workload, reached := p.collectIndexAdvisorClusterWorkload(ctx, hostPools, excludeUsers)

	// Nothing to judge: skip the catalog read, but still build the report, which
	// explains why the workload is empty.
	if len(workload.Entries) == 0 {
		rep := indexadvisor.Build(workload, indexadvisor.NewCatalog(), p.indexAdvisorConfig)
		rep.DurationMs = time.Since(started).Milliseconds()

		return rep, nil
	}

	cat, err := p.collectIndexAdvisorClusterCatalog(ctx, reached)
	if err != nil {
		return indexadvisor.Report{}, fmt.Errorf("GetIndexAdvisorReport | %w", err)
	}

	rep := indexadvisor.Build(workload, cat, p.indexAdvisorConfig)
	p.attachPlanEvidence(ctx, clusterName, databaseName, &rep)
	rep.DurationMs = time.Since(started).Milliseconds()

	return rep, nil
}

// attachPlanEvidence is best effort: any failure leaves the candidates as Build
// left them (evidence not searched) and never fails the report.
func (p *PgxPool) attachPlanEvidence(
	ctx context.Context, clusterName, databaseName string, rep *indexadvisor.Report,
) {
	if p.planEvidence == nil {
		return
	}

	src := p.planEvidence()
	if src == nil {
		return
	}

	ids := indexAdvisorCoveredIDs(rep.Candidates)
	if len(ids) == 0 {
		return
	}

	to := time.Now()
	from := to.Add(-p.indexAdvisorConfig.WithDefaults().EvidenceWindow)

	window, err := src.PlansForQueryIDs(
		ctx, clusterName, source.StreamPostgreSQL, databaseName, from, to, ids)
	if err != nil {
		p.logger.Debug("index advisor plan evidence unavailable",
			zap.String("cluster", clusterName), zap.Error(err))

		return
	}

	indexadvisor.AttachEvidence(rep, window, from, to)
}

// indexAdvisorCoveredIDs returns each ID once: one scan of the window answers the whole report.
func indexAdvisorCoveredIDs(candidates []indexadvisor.Candidate) []int64 {
	seen := map[int64]struct{}{}

	var out []int64

	for i := range candidates {
		for _, q := range candidates[i].Covered {
			for _, id := range q.QueryIDs {
				if _, ok := seen[id]; ok {
					continue
				}

				seen[id] = struct{}{}

				out = append(out, id)
			}
		}
	}

	return out
}

// indexAdvisorHost keeps the version so the catalog pass does not ask twice.
type indexAdvisorHost struct {
	host string
	pool *pgxpool.Pool
	vNum int
}

// collectIndexAdvisorClusterWorkload reads every host in parallel.
//
// A failed host is listed in Unreachable, not skipped: its candidates are missing
// from an answer that otherwise looks complete.
func (p *PgxPool) collectIndexAdvisorClusterWorkload(
	ctx context.Context,
	hostPools []hostPool,
	excludeUsers []string,
) (indexadvisor.Workload, []indexAdvisorHost) {
	type hostResult struct {
		host     string
		pool     *pgxpool.Pool
		vNum     int
		workload indexadvisor.Workload
		err      error
	}

	resultsCh := make(chan hostResult, len(hostPools))

	var wg sync.WaitGroup

	for _, hp := range hostPools {

		wg.Go(func() {

			vNum, err := p.getServerVersionNum(ctx, hp.Pool)
			if err != nil {
				resultsCh <- hostResult{host: hp.Host, err: err} //nolint:exhaustruct

				return
			}

			w, err := p.collectIndexAdvisorWorkload(ctx, hp.Pool, hp.Host, vNum, excludeUsers)
			resultsCh <- hostResult{host: hp.Host, pool: hp.Pool, vNum: vNum, workload: w, err: err}
		})
	}

	wg.Wait()
	close(resultsCh)

	var (
		out     indexadvisor.Workload
		reached []indexAdvisorHost
	)

	for r := range resultsCh {
		if r.err != nil {
			p.logger.Warn("index advisor workload on host",
				zap.String("host", r.host), zap.Error(r.err))

			out.Unreachable = append(out.Unreachable, r.host)

			continue
		}

		out.Merge(r.workload)
		reached = append(reached, indexAdvisorHost{host: r.host, pool: r.pool, vNum: r.vNum})
	}

	// Goroutines finish in any order, and the catalog host is picked by position.
	sort.Slice(reached, func(i, j int) bool { return reached[i].host < reached[j].host })

	return out, reached
}

// collectIndexAdvisorClusterCatalog reads the schema once, since it is identical
// on a physical replica. pg_stat_user_tables is per-instance, so its counters are
// summed over every host that answered.
func (p *PgxPool) collectIndexAdvisorClusterCatalog(
	ctx context.Context,
	hosts []indexAdvisorHost,
) (indexadvisor.Catalog, error) {
	cat, err := p.readIndexAdvisorSchemaFromAny(ctx, hosts)
	if err != nil {
		return cat, err
	}

	for _, h := range hosts {
		// Best effort: counters shape a warning, never whether a candidate exists.
		if err := p.readIndexAdvisorWrites(ctx, h.pool, h.vNum, &cat); err != nil {
			p.logger.Warn("index advisor table activity on host",
				zap.String("host", h.host), zap.Error(err))
		}
	}

	return cat, nil
}

// readIndexAdvisorSchemaFromAny reads the structure from the first host able to
// answer. Every attempt fills a fresh catalog: appending to a half-read one would
// double its columns and indexes and invent a duplicate index.
func (p *PgxPool) readIndexAdvisorSchemaFromAny(
	ctx context.Context,
	hosts []indexAdvisorHost,
) (indexadvisor.Catalog, error) {
	lastErr := ErrNotFound

	for _, h := range hosts {
		cat := indexadvisor.NewCatalog()

		if err := p.readIndexAdvisorSchema(ctx, h.pool, h.vNum, &cat); err != nil {
			lastErr = fmt.Errorf("host %s | %w", h.host, err)

			// The schema is the same on every host: only every host failing is fatal.
			p.logger.Warn("index advisor catalog on host",
				zap.String("host", h.host), zap.Error(err))

			continue
		}

		return cat, nil
	}

	return indexadvisor.NewCatalog(), fmt.Errorf("collectIndexAdvisorCatalog | %w", lastErr)
}

// indexAdvisorParser builds the parser on first use: compiling the WASM module
// takes about a second and stays resident.
func (p *PgxPool) indexAdvisorParser() sqlparse.Parser {
	p.sqlParserOnce.Do(func() {
		cfg := p.indexAdvisorConfig.WithDefaults()

		p.sqlParser = sqlparse.New(sqlparse.Config{
			MaxQueryBytes: cfg.MaxQueryBytes,
			CacheSize:     cfg.ParseCacheSize,
		})
	})

	return p.sqlParser
}

// collectIndexAdvisorWorkload reads the top of pg_stat_statements on one host for
// the current database and parses each statement.
//
// An unparsable statement is counted by reason, not dropped: an empty candidate
// list means something different next to fifty unparsed statements.
func (p *PgxPool) collectIndexAdvisorWorkload(
	ctx context.Context,
	pool *pgxpool.Pool,
	host string,
	vNum int,
	excludeUsers []string,
) (indexadvisor.Workload, error) {
	rows, err := p.readIndexAdvisorWorkloadRows(ctx, pool, vNum, excludeUsers)
	if err != nil {
		// Unreadable statistics name the host in NoStats; any other error marks it unreachable.
		if p.statsUnavailable(ctx, pool, err) {
			return indexadvisor.Workload{NoStats: []string{host}}, nil
		}

		return indexadvisor.Workload{}, err
	}

	// Parse after the rows are read: WASM work must not hold a connection of a shared pool.
	out := indexadvisor.Workload{Available: true, Collected: len(rows), Hosts: []string{host}}
	parser := p.indexAdvisorParser()

	for _, row := range rows {
		// The parser takes no context: check the deadline so an expired report stops
		// holding its semaphore.
		if err := ctx.Err(); err != nil {
			return indexadvisor.Workload{}, fmt.Errorf("collectIndexAdvisorWorkload | %w", err)
		}

		stmt, err := parser.Parse(row.query)
		if err != nil {
			out.CountNotParsed(sqlparse.ReasonOf(err))

			continue
		}

		out.Entries = append(out.Entries, indexadvisor.WorkloadEntry{
			QueryIDs: []int64{row.queryID},
			// Pairing is known only here; folding by fingerprint loses it.
			QueryIDByHost: map[string]int64{host: row.queryID},
			Fingerprint:   stmt.Fingerprint,
			Query:         sanitize.SQL(row.query),
			Calls:         row.calls,
			TotalTimeMs:   row.totalTimeMs,
			Rows:          row.rows,
			Stmt:          stmt,
			Hosts:         []string{host},
		})
	}

	return out, nil
}

type indexAdvisorWorkloadRow struct {
	queryID     int64
	query       string
	calls       int64
	totalTimeMs float64
	rows        int64
}

func (p *PgxPool) readIndexAdvisorWorkloadRows(
	ctx context.Context,
	pool *pgxpool.Pool,
	vNum int,
	excludeUsers []string,
) ([]indexAdvisorWorkloadRow, error) {
	qStr, err := query.Get(vNum, enums.QueryIndexAdvisorWorkload, p.pgssTemplateData(ctx, pool))
	if err != nil {
		return nil, fmt.Errorf("collectIndexAdvisorWorkload | %w", err)
	}

	ctx, cancel := context.WithTimeout(ctx, indexAdvisorQueryTimeout)
	defer cancel()

	if excludeUsers == nil {
		excludeUsers = []string{}
	}

	limit := p.indexAdvisorConfig.WithDefaults().MaxQueries

	pgRows, err := pool.Query(ctx, qStr, excludeUsers, limit)
	if err != nil {
		return nil, fmt.Errorf("collectIndexAdvisorWorkload | %w", err)
	}
	defer pgRows.Close()

	out := make([]indexAdvisorWorkloadRow, 0, limit)

	for pgRows.Next() {
		var (
			row       indexAdvisorWorkloadRow
			text      pgtype.Text
			calls     pgtype.Int8
			totalTime pgtype.Float8
			rowCount  pgtype.Int8
		)

		if err := pgRows.Scan(&row.queryID, &text, &calls, &totalTime, &rowCount); err != nil {
			return nil, fmt.Errorf("collectIndexAdvisorWorkload | %w", err)
		}

		row.query = text.String
		row.calls = calls.Int64
		row.totalTimeMs = totalTime.Float64
		row.rows = rowCount.Int64

		out = append(out, row)
	}

	if err := pgRows.Err(); err != nil {
		return nil, fmt.Errorf("collectIndexAdvisorWorkload | %w", err)
	}

	return out, nil
}

type indexAdvisorReader struct {
	q    enums.Query
	data query.TemplateData
	// scan names the relation of the row so a read stopped by the row cap can drop it.
	scan func(rowScanner) (indexadvisor.RelKey, error)
}

// readIndexAdvisorSchema reads what exists, its columns and its indexes.
//
// Sequential: the pool has four connections by default and is shared with user-facing pages.
func (p *PgxPool) readIndexAdvisorSchema(
	ctx context.Context,
	pool *pgxpool.Pool,
	vNum int,
	cat *indexadvisor.Catalog,
) error {
	pgStatsView := p.resolvePgStatsView(ctx, pool)

	return p.runIndexAdvisorReaders(ctx, pool, vNum, cat, []indexAdvisorReader{
		{
			q:    enums.QueryIndexAdvisorRelations,
			scan: func(row rowScanner) (indexadvisor.RelKey, error) { return scanIndexAdvisorRelation(row, cat) },
		},
		{
			q: enums.QueryIndexAdvisorColumns,
			data: struct {
				PgStatsView         string
				PgStatsHasInherited bool
			}{PgStatsView: pgStatsView.Name, PgStatsHasInherited: pgStatsView.HasInherited},
			scan: func(row rowScanner) (indexadvisor.RelKey, error) { return scanIndexAdvisorColumn(row, cat) },
		},
		{
			q:    enums.QueryIndexAdvisorIndexes,
			scan: func(row rowScanner) (indexadvisor.RelKey, error) { return scanIndexAdvisorIndex(row, cat) },
		},
	})
}

// readIndexAdvisorWrites adds one host's table activity to the catalog. Separate
// from the schema because pg_stat_user_tables counters are not replicated and are summed over hosts.
func (p *PgxPool) readIndexAdvisorWrites(
	ctx context.Context,
	pool *pgxpool.Pool,
	vNum int,
	cat *indexadvisor.Catalog,
) error {
	return p.runIndexAdvisorReaders(ctx, pool, vNum, cat, []indexAdvisorReader{
		{
			q:    enums.QueryIndexAdvisorWrites,
			scan: func(row rowScanner) (indexadvisor.RelKey, error) { return scanIndexAdvisorWrites(row, cat) },
		},
	})
}

func (p *PgxPool) runIndexAdvisorReaders(
	ctx context.Context,
	pool *pgxpool.Pool,
	vNum int,
	cat *indexadvisor.Catalog,
	readers []indexAdvisorReader,
) error {
	for _, r := range readers {
		qStr, err := query.Get(vNum, r.q, r.data)
		if err != nil {
			return fmt.Errorf("collectIndexAdvisorCatalog | %s | %w", r.q, err)
		}

		last, truncated, err := scanIndexAdvisorRows(ctx, pool, qStr, r.scan)
		if err != nil {
			return fmt.Errorf("collectIndexAdvisorCatalog | %s | %w", r.q, err)
		}

		if truncated {
			// Queries are ordered by relation, so the cap falls inside the last one read.
			// Drop it: a partial index list makes a duplicate candidate look new.
			cat.Forget(last)

			cat.Truncated = true
		}
	}

	return nil
}

func scanIndexAdvisorRelation(row rowScanner, cat *indexadvisor.Catalog) (indexadvisor.RelKey, error) {
	var (
		rel                      indexadvisor.Relation
		rootSchema, rootName     string
		parentSchema, parentName string
	)

	if err := row.Scan(&rel.Schema, &rel.Name, &rel.Kind, &rel.Rows, &rel.Pages,
		&rootSchema, &rootName, &parentSchema, &parentName); err != nil {
		return indexadvisor.RelKey{}, err
	}

	if rootName != "" {
		rel.Root = indexadvisor.RelKey{Schema: rootSchema, Name: rootName}
	}

	if parentName != "" {
		rel.Parent = indexadvisor.RelKey{Schema: parentSchema, Name: parentName}
	}

	cat.AddRelation(rel)

	return rel.RelKey, nil
}

func scanIndexAdvisorColumn(row rowScanner, cat *indexadvisor.Catalog) (indexadvisor.RelKey, error) {
	var (
		key indexadvisor.RelKey
		col indexadvisor.Column
	)

	if err := row.Scan(&key.Schema, &key.Name, &col.Name, &col.DataType,
		&col.BtreeIndexable, &col.StatsKnown, &col.NDistinct, &col.NullFrac); err != nil {
		return indexadvisor.RelKey{}, err
	}

	cat.AddColumn(key, col)

	return key, nil
}

func scanIndexAdvisorIndex(row rowScanner, cat *indexadvisor.Catalog) (indexadvisor.RelKey, error) {
	var (
		key       indexadvisor.RelKey
		idx       indexadvisor.Index
		predicate *string
	)

	if err := row.Scan(&key.Schema, &key.Name, &idx.Name, &idx.Method,
		&idx.Unique, &idx.Primary, &idx.Valid, &idx.Partial, &idx.Expression,
		&idx.Columns, &predicate); err != nil {
		return indexadvisor.RelKey{}, err
	}

	if predicate != nil {
		idx.NullPredicate = indexadvisor.NullPredicateColumns(*predicate)
	}

	cat.AddIndex(key, idx)

	return key, nil
}

func scanIndexAdvisorWrites(row rowScanner, cat *indexadvisor.Catalog) (indexadvisor.RelKey, error) {
	var (
		key indexadvisor.RelKey
		w   indexadvisor.Writes
	)

	if err := row.Scan(&key.Schema, &key.Name, &w.Inserted, &w.Updated, &w.Deleted,
		&w.SeqScans, &w.IdxScans); err != nil {
		return indexadvisor.RelKey{}, err
	}

	cat.AddWrites(key, w)

	return key, nil
}

// scanIndexAdvisorRows runs one catalog query and hands each row to scan. A row
// over the cap reports the catalog as truncated, with the relation of the last
// row read, which may be incomplete.
func scanIndexAdvisorRows(
	ctx context.Context,
	pool *pgxpool.Pool,
	qStr string,
	scan func(rowScanner) (indexadvisor.RelKey, error),
) (indexadvisor.RelKey, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, indexAdvisorQueryTimeout)
	defer cancel()

	rows, err := pool.Query(ctx, qStr, indexAdvisorMaxCatalogRows+1)
	if err != nil {
		return indexadvisor.RelKey{}, false, err
	}
	defer rows.Close()

	var last indexadvisor.RelKey

	count := 0

	for rows.Next() {
		count++
		if count > indexAdvisorMaxCatalogRows {
			return last, true, nil
		}

		key, err := scan(rows)
		if err != nil {
			return indexadvisor.RelKey{}, false, err
		}

		last = key
	}

	return indexadvisor.RelKey{}, false, rows.Err()
}
