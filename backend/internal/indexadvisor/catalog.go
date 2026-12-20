// Package indexadvisor decides which indexes a database is missing, from its
// pg_stat_statements workload and catalog. It performs no I/O.
package indexadvisor

import (
	"slices"

	"github.com/dbulashev/dasha/internal/sqlparse"
)

type RelKey struct {
	Schema string
	Name   string
}

func (k RelKey) String() string { return k.Schema + "." + k.Name }

type Relation struct {
	RelKey
	// relkind: 'r' ordinary, 'p' partitioned, 'm' materialized view.
	Kind string
	// reltuples, summed over the partitions for a partitioned root: the root's own is zero.
	Rows  int64
	Pages int64
	// Zero when not a partition. An index belongs on the root, not on the partition a statement named.
	Root RelKey
	// The direct parent; equals Root only in a single-level tree. The DDL attaches level by level.
	Parent RelKey
}

func (r Relation) IsPartition() bool { return r.Root.Name != "" }

type Column struct {
	Name     string
	DataType string
	// False for types with no default btree operator class (arrays, json).
	BtreeIndexable bool
	// False when pg_stats has no row (never analyzed, or not visible): NDistinct and NullFrac mean nothing.
	StatsKnown bool
	NDistinct  float64
	NullFrac   float64
}

type Index struct {
	Name   string
	Method string
	Unique bool
	// An invalid index serves no query, so a candidate repeating it is not a duplicate.
	Primary bool
	Valid   bool
	// A partial index still covers a candidate with the same predicate.
	Partial    bool
	Expression bool
	// Columns of an "a IS NULL" predicate, sorted; nil otherwise.
	NullPredicate []string
	// Key columns in order, without the INCLUDE tail, which cannot serve a predicate.
	Columns []string
}

type Writes struct {
	Inserted int64
	Updated  int64
	Deleted  int64
	SeqScans int64
	IdxScans int64
}

type Catalog struct {
	Relations map[RelKey]Relation
	Columns   map[RelKey][]Column
	Indexes   map[RelKey][]Index
	Writes    map[RelKey]Writes
	// pg_stat_statements stores no search_path, so a bare name may be any schema's;
	// more than one entry means the caller must not guess.
	ByName map[string][]RelKey
	// A catalog query hit its row cap: an unread index makes a duplicate candidate look new.
	Truncated bool
}

func NewCatalog() Catalog {
	return Catalog{
		Relations: make(map[RelKey]Relation),
		Columns:   make(map[RelKey][]Column),
		Indexes:   make(map[RelKey][]Index),
		Writes:    make(map[RelKey]Writes),
		ByName:    make(map[string][]RelKey),
	}
}

func (c *Catalog) AddRelation(r Relation) {
	if _, exists := c.Relations[r.RelKey]; !exists {
		c.ByName[r.Name] = append(c.ByName[r.Name], r.RelKey)
	}

	c.Relations[r.RelKey] = r
}

func (c *Catalog) AddColumn(key RelKey, col Column) {
	c.Columns[key] = append(c.Columns[key], col)
}

func (c *Catalog) AddIndex(key RelKey, idx Index) {
	c.Indexes[key] = append(c.Indexes[key], idx)
}

// Summed across hosts: pg_stat_user_tables is per-instance and not replicated,
// so a table read entirely on a replica looks untouched on the primary.
func (c *Catalog) AddWrites(key RelKey, w Writes) {
	cur := c.Writes[key]

	cur.Inserted += w.Inserted
	cur.Updated += w.Updated
	cur.Deleted += w.Deleted
	cur.SeqScans += w.SeqScans
	cur.IdxScans += w.IdxScans

	c.Writes[key] = cur
}

// A relation read in half is worse than one never read: its missing indexes
// make a duplicate candidate look new.
func (c *Catalog) Forget(key RelKey) {
	delete(c.Relations, key)
	delete(c.Columns, key)
	delete(c.Indexes, key)
	delete(c.Writes, key)

	kept := slices.DeleteFunc(c.ByName[key.Name], func(k RelKey) bool { return k == key })
	if len(kept) == 0 {
		delete(c.ByName, key.Name)

		return
	}

	c.ByName[key.Name] = kept
}

type WorkloadEntry struct {
	QueryIDs []int64
	// Each queryid with the host it was read on. Hosts may resolve one statement to
	// different queryids, so pairing the two deduplicated lists could name a pair that exists nowhere.
	QueryIDByHost map[string]int64
	Fingerprint   string
	Query         string // sanitized, safe to return to a client
	Calls         int64
	TotalTimeMs   float64
	Rows          int64
	Stmt          sqlparse.Statement
	Hosts         []string
}

type Workload struct {
	Entries []WorkloadEntry
	// Counts by reason code. No candidates next to a full NotParsed does not mean the schema is fine.
	NotParsed map[string]int
	Collected int
	// False when pg_stat_statements could not be read at all, as opposed to read and empty.
	Available bool
	Hosts     []string
	// Instances that answered without a readable pg_stat_statements: their load is invisible, not zero.
	NoStats []string
	// Reported, never dropped: pg_stat_statements is not replicated, so a statement
	// absent from the answering hosts may be the whole load of an unreachable one.
	Unreachable []string
}

func (w *Workload) CountNotParsed(reason string) {
	if w.NotParsed == nil {
		w.NotParsed = make(map[string]int)
	}

	w.NotParsed[reason]++
}

// Entries are appended, not combined: collapse folds them by fingerprint.
// Available is an OR: one host with the extension makes the report possible.
func (w *Workload) Merge(other Workload) {
	w.Entries = append(w.Entries, other.Entries...)
	w.Collected += other.Collected
	w.Available = w.Available || other.Available
	w.Hosts = append(w.Hosts, other.Hosts...)
	w.NoStats = append(w.NoStats, other.NoStats...)
	w.Unreachable = append(w.Unreachable, other.Unreachable...)

	for code, n := range other.NotParsed {
		if w.NotParsed == nil {
			w.NotParsed = make(map[string]int, len(other.NotParsed))
		}

		w.NotParsed[code] += n
	}
}
