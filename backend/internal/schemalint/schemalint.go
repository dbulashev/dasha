// Package schemalint turns catalog rows into schema findings; it has no
// database access, the repository reads the rows.
package schemalint

// Three levels only: a fourth would compete with the HIGH/MEDIUM/LOW scale of
// health-score recommendations.
type Level string

const (
	LevelError   Level = "error"
	LevelWarning Level = "warning"
	LevelNotice  Level = "notice"
)

const (
	ObjectTypeSequence   = "sequence"
	ObjectTypeRelation   = "relation"
	ObjectTypeSchema     = "schema"
	ObjectTypeAttribute  = "attribute"
	ObjectTypeConstraint = "constraint"
	ObjectTypeIndex      = "index"
)

// Texts live in the frontend i18n bundle under schemaLint.checks.<code>.*.
const (
	CodeSequenceExhaustion     = "sequence_exhaustion"
	CodeNoPrimaryKey           = "no_primary_key"
	CodeNoUniqueKey            = "no_unique_key"
	CodePublicCreatePrivilege  = "public_create_privilege"
	CodeUnloggedRelation       = "unlogged_relation"
	CodeUnloggedSequence       = "unlogged_sequence"
	CodeUUIDInNonUUIDType      = "uuid_in_non_uuid_type"
	CodeRelationWithoutFk      = "relation_without_fk"
	CodeRelationWithoutColumns = "relation_without_columns"
	CodeReservedWordInName     = "reserved_word_in_name"
	CodeUnsafeCharsInName      = "unsafe_chars_in_name"
	CodeInvalidConstraint      = "invalid_constraint"
	CodeFkTypeMismatch         = "fk_type_mismatch"
	CodeFkNullable             = "fk_nullable"
	CodeFkSimilar              = "fk_similar"
	CodeIndexSimilar           = "index_similar"
	CodeBtreeOnArray           = "btree_on_array"
)

type Finding struct {
	Code         string
	Level        Level
	ObjectType   string
	Schema       string
	Object       string
	Params       Params
	RelatedRoute string
}

// Values quoted by the finding's text; which fields are set depends on Code.
type Params struct {
	UsedPct         *float64
	LastValue       *int64
	MaxValue        *int64
	OwnedBy         string // table.column owning a sequence
	OwnedColumnType string // an int4 owner raises the level one step
	Owner           string // schema owner, for public_create_privilege
	Column          string // attribute the finding is about, when it is not the whole relation
	ColumnType      string // declared type of that attribute
	Constraint      string
	ReferencedBy    string // schema.table on the other side of a foreign key
	Index           string
	OtherObject     string // the second object of a pair (similar index, similar key)
	Partitions      int    // >0 when children were collapsed into this row
	UniqueNullable  bool   // a unique index exists but is nullable → not a replica identity
}

type SkipReason string

const (
	SkipInsufficientPrivileges SkipReason = "insufficient_privileges"
	SkipUnsupportedVersion     SkipReason = "unsupported_version"
	SkipDisabled               SkipReason = "disabled"
	SkipError                  SkipReason = "error"
)

// A check that did not run or could not see everything; reported so a missing
// check never reads as a clean result.
type Skip struct {
	Code   string
	Reason SkipReason
	// Technical marker only (SQLSTATE or "timeout"); prose lives in the frontend i18n.
	Detail string
	// Objects the check could not look at, when known.
	Count int
}

type DatabaseSummary struct {
	Database string
	Error    int
	Warning  int
	Notice   int
	// Zero findings with non-zero Skipped is an unchecked schema, not a clean one.
	Skipped int
	// The database could not be read at all; not the same as zero findings.
	Failed bool
}

type Report struct {
	Findings   []Finding
	Skipped    []Skip
	Summary    map[Level]int
	Truncated  bool
	DurationMs int64
}

// Checks without a result for any reason other than being disabled.
func (r Report) NotRun() int {
	n := 0

	for _, s := range r.Skipped {
		if s.Reason != SkipDisabled {
			n++
		}
	}

	return n
}

func levelRank(l Level) int {
	switch l {
	case LevelError:
		return 0
	case LevelWarning:
		return 1
	case LevelNotice:
		return 2
	default:
		return 3
	}
}

func raise(l Level) Level {
	switch l {
	case LevelNotice:
		return LevelWarning
	case LevelWarning, LevelError:
		return LevelError
	default:
		return l
	}
}
