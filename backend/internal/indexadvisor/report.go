package indexadvisor

import "sort"

// Why a well-ranked candidate may still be a bad idea. Prose lives in the frontend
// i18n bundle and the MCP tool description, not here.
const (
	// The table is written far more than read.
	WarnWriteHeavy = "write_heavy"
	WarnLowWeight  = "low_weight"
	// The root index of a partitioned table cannot be built CONCURRENTLY and every
	// partition pays for it.
	WarnPartitionRoot = "partition_root"
	// No pg_stats row for some columns: key order follows the statement, and an IS NULL
	// filter may have been left out of the index.
	WarnStatsMissing = "stats_missing"
	WarnWideIndex    = "wide_index"
	// A plain REFRESH rebuilds every index on a materialized view; REFRESH CONCURRENTLY
	// needs a unique one.
	WarnMatview      = "matview"
	WarnSimilarIndex = "similar_index"
	WarnManyIndexes  = "many_indexes"
	// A logged plan of a covered statement misestimated this table's rows.
	WarnStaleStatistics = "stale_statistics"
)

// Passed to i18n as-is: part of the contract with the locale files.
const (
	ParamWriteCalls = "write_calls"
	ParamReadCalls  = "read_calls"
	ParamWeightPct  = "weight_pct"
	ParamColumns    = "columns"
	ParamRequested  = "requested"
	ParamPartitions = "partitions"
	ParamIndexes    = "indexes"
	ParamRatio      = "ratio"
	ParamPlanRows   = "plan_rows"
	ParamActualRows = "actual_rows"
)

// Why a statement contributed no candidate. The collector's own codes (truncated,
// parse_error, ...) come from sqlparse and share the tally.
const (
	ReasonUnknownRelation = "unknown_relation"
	// Dasha's own polling lands here.
	ReasonSystemRelation = "system_relation"
	// Refusing beats guessing: pg_stat_statements does not record a search_path.
	ReasonAmbiguousName   = "ambiguous_name"
	ReasonAmbiguousColumn = "ambiguous_column"
	ReasonUnknownColumn   = "unknown_column"
	// No btree operator class for any candidate column type.
	ReasonUnsupportedType = "unsupported_type"
	// Below min_table_rows a sequential scan is fine.
	ReasonTableTooSmall = "table_too_small"
	// The healthy outcome, and what explains an empty list.
	ReasonAlreadyIndexed = "already_indexed"
	// Parsed and resolved, but nothing an index would help with.
	ReasonNoIndexablePredicate = "no_indexable_predicate"
)

type Warning struct {
	Code   string
	Params map[string]float64
	Names  []string
}

type CoveredQuery struct {
	QueryIDs []int64
	// The queryid each host carries, so a deep link into the per-instance query report
	// gets a pair that exists.
	QueryIDByHost map[string]int64
	Fingerprint   string
	Query         string // sanitized
	WeightPct     float64
	Calls         int64
	// A replica-only statement still deserves the index (it is replicated), but the
	// primary is not where the win lands.
	Hosts []string
}

type Candidate struct {
	Schema  string
	Table   string
	Columns []string
	// Identifiers quoted, no WHERE keyword; empty for a plain index.
	Predicate string
	// A suggestion only: Dasha never executes DDL.
	DDL string
	// Share of analyzed execution time of the covered statements, not a predicted gain.
	WeightPct float64
	Covered   []CoveredQuery
	TableRows int64
	Writes    Writes
	Warnings  []Warning
	Evidence  Evidence
	// False through step 1; the UI and MCP must not hide it: the report is a heuristic
	// until the planner sees it.
	PlannerChecked bool
}

type NotParsed struct {
	ReasonCode string
	Count      int
}

// Shown above the table so an empty candidate list is not read as "everything is fine".
type Summary struct {
	PgssAvailable   bool
	AnalyzedQueries int
	CollapsedGroups int
	NotParsedCount  int
	// Share of analyzed time the emitted candidates touch.
	CoveredTimePct float64
	// The catalog was read only in part: a candidate duplicating an unread index can look new.
	CatalogTruncated bool
	// Sorted.
	Hosts []string
	// No readable pg_stat_statements, so nothing they run reached the report.
	HostsWithoutStats []string
}

type Report struct {
	Candidates []Candidate
	NotParsed  []NotParsed
	Summary    Summary
	// pg_stat_statements is per-instance: an unread host is workload the advisor never saw,
	// so the list is incomplete, not merely shorter.
	UnreachableHosts []string
	DurationMs       int64
}

// Most frequent first, then by code: a stable order.
func notParsedList(counts map[string]int) []NotParsed {
	if len(counts) == 0 {
		return nil
	}

	out := make([]NotParsed, 0, len(counts))
	for code, n := range counts {
		out = append(out, NotParsed{ReasonCode: code, Count: n})
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}

		return out[i].ReasonCode < out[j].ReasonCode
	})

	return out
}
