// Package sqlparse extracts tables and column usages from pg_stat_statements texts.
// Names are reported as written: resolving them needs a search_path, which only
// the caller with the catalog has.
package sqlparse

type Kind string

const (
	KindSelect  Kind = "select"
	KindInsert  Kind = "insert"
	KindUpdate  Kind = "update"
	KindDelete  Kind = "delete"
	KindMerge   Kind = "merge"
	KindUtility Kind = "utility"
	KindOther   Kind = "other"
)

type Role string

const (
	RoleEquality Role = "equality"
	RoleRange    Role = "range"
	RoleJoin     Role = "join"
	RoleOrder    Role = "order"
	RoleGroup    Role = "group"
	// RoleIsNull is apart from equality: its selectivity is null_frac, not 1/n_distinct.
	RoleIsNull Role = "is_null"
)

// Schema is empty for an unqualified name; the parser has no search_path.
type Ref struct {
	Schema string
	Name   string
	Alias  string
}

// Ref is empty for a bare column with several tables in scope; the caller
// resolves it through the catalog.
type Usage struct {
	Ref    Ref
	Column string
	Role   Role
	Desc   bool // ORDER BY direction; meaningful only for RoleOrder
	Seq    int  // position within ORDER BY / GROUP BY
}

type Statement struct {
	Kind        Kind
	Fingerprint string
	Tables      []Ref
	Usages      []Usage
	Written     []Ref    // targets of INSERT/UPDATE/DELETE/MERGE
	Unsupported []string // reason codes for what was recognized but skipped
}

// Reason codes go to the UI and MCP as codes; the wording lives in the frontend i18n bundle.
const (
	ReasonEmpty                 = "empty"
	ReasonTooLong               = "too_long"
	ReasonTruncated             = "truncated"
	ReasonInsufficientPrivilege = "insufficient_privilege"
	ReasonParseError            = "parse_error"
	// A function or cast on the column: a plain btree index on it would not be used.
	ReasonExpressionPredicate = "expression_predicate"
	// OR columns only help when every branch is indexed, which is not evaluated.
	ReasonOrPredicate = "or_predicate"
)

// Implementations are safe for concurrent use.
type Parser interface {
	Parse(sql string) (Statement, error)
	Fingerprint(sql string) (string, error)
}
