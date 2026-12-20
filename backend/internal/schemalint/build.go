package schemalint

import (
	"cmp"
	"math"
	"slices"
	"strings"
)

// Ceiling an int4 owner column imposes regardless of the sequence's maxvalue.
const int4Max = math.MaxInt32

type SequenceRow struct {
	Schema          string
	Object          string
	LastValue       int64
	LastValueKnown  bool
	MaxValue        int64
	MinValue        int64
	FreePct         float64
	OwnedBy         string
	OwnedColumnType string
}

// Every row is a table without a primary key; the query filters the rest out.
type RelationKeyRow struct {
	Schema         string
	Object         string
	HasUnique      bool
	UniqueNullable bool
}

type SchemaPrivilegeRow struct {
	Schema string
	Owner  string
}

type UnloggedRow struct {
	Schema  string
	Object  string
	RelKind string
}

type ColumnRow struct {
	Schema     string
	Object     string
	Column     string
	ColumnType string
}

type RelationRow struct {
	Schema string
	Object string
}

// A name that needs quoting, is a reserved keyword, or both.
type NameRow struct {
	Schema   string
	Object   string
	RelKind  string
	Reserved bool
}

type ConstraintRow struct {
	Schema           string
	Object           string
	Constraint       string
	ReferencedSchema string
	ReferencedTable  string
}

// A defect stated as two objects of one relation, e.g. two similar indexes.
type PairRow struct {
	Schema string
	Object string
	First  string
	Second string
}

type ObjectRef struct {
	Schema string
	Object string
}

type Inputs struct {
	ServerVersionNum int
	Sequences        []SequenceRow
	RelationKeys     []RelationKeyRow
	SchemaPrivileges []SchemaPrivilegeRow
	Unlogged         []UnloggedRow
	UUIDLikeColumns  []ColumnRow
	WithoutFk        []RelationRow
	WithoutColumns   []RelationRow
	UnsafeNames      []NameRow
	InvalidConstrs   []ConstraintRow
	FkTypeMismatch   []PairRow
	FkNullable       []PairRow
	FkSimilar        []PairRow
	IndexSimilar     []PairRow
	BtreeOnArray     []PairRow
	PartitionRoots   map[ObjectRef]ObjectRef
	Skipped          []Skip
	Truncated        bool
}

func BuildReport(in Inputs, cfg Config) Report {
	findings := make([]Finding, 0, len(in.Sequences)+len(in.RelationKeys)+len(in.Unlogged))

	findings = append(findings, fromSequences(in.Sequences, cfg)...)
	findings = append(findings, fromRelationKeys(in.RelationKeys, cfg)...)
	findings = append(findings, fromSchemaPrivileges(in.SchemaPrivileges, in.ServerVersionNum, cfg)...)
	findings = append(findings, fromUnlogged(in.Unlogged, cfg)...)
	findings = append(findings, fromUUIDLikeColumns(in.UUIDLikeColumns, cfg)...)
	findings = append(findings, fromRelations(in.WithoutFk, CodeRelationWithoutFk, cfg)...)
	findings = append(findings, fromRelations(in.WithoutColumns, CodeRelationWithoutColumns, cfg)...)
	findings = append(findings, fromUnsafeNames(in.UnsafeNames, cfg)...)
	findings = append(findings, fromInvalidConstraints(in.InvalidConstrs, cfg)...)
	findings = append(findings, fromPairs(in.FkTypeMismatch, CodeFkTypeMismatch, LevelWarning, cfg)...)
	findings = append(findings, fromPairs(in.FkNullable, CodeFkNullable, LevelNotice, cfg)...)
	findings = append(findings, fromPairs(in.FkSimilar, CodeFkSimilar, LevelNotice, cfg)...)
	findings = append(findings, fromPairs(in.IndexSimilar, CodeIndexSimilar, LevelNotice, cfg)...)
	findings = append(findings, fromPairs(in.BtreeOnArray, CodeBtreeOnArray, LevelNotice, cfg)...)

	findings = collapsePartitions(findings, in.PartitionRoots)
	findings = applySuppression(findings, cfg)
	sortFindings(findings)

	skipped := append([]Skip(nil), in.Skipped...)
	skipped = append(skipped, sequencePrivilegeSkip(in.Sequences, cfg)...)
	sortSkips(skipped)

	return Report{
		Findings:  findings,
		Skipped:   skipped,
		Summary:   summarize(findings),
		Truncated: in.Truncated,
	}
}

func enabledCheck(code string, cfg Config) (Check, bool) {
	chk, ok := lookup(code)
	if !ok || !cfg.enabled(chk) {
		return Check{}, false
	}

	return chk, true
}

func fromSequences(rows []SequenceRow, cfg Config) []Finding {
	chk, ok := enabledCheck(CodeSequenceExhaustion, cfg)
	if !ok {
		return nil
	}

	var out []Finding

	for _, r := range rows {
		// Reported as a skip by sequencePrivilegeSkip, not as healthy.
		if !r.LastValueKnown {
			continue
		}

		freePct, maxValue := effectiveHeadroom(r)

		level, found := cfg.sequenceLevel(freePct)
		if !found {
			continue
		}

		// An int4 owner column cannot be widened without a maintenance window.
		if isInt4(r.OwnedColumnType) {
			level = raise(level)
		}

		usedPct := 100 - freePct
		lastValue := r.LastValue
		out = append(out, Finding{
			Code:       chk.Code,
			Level:      level,
			ObjectType: chk.ObjectType,
			Schema:     r.Schema,
			Object:     r.Object,
			Params: Params{
				UsedPct:         &usedPct,
				LastValue:       &lastValue,
				MaxValue:        &maxValue,
				OwnedBy:         r.OwnedBy,
				OwnedColumnType: r.OwnedColumnType,
			},
			RelatedRoute: chk.RelatedRoute,
		})
	}

	return out
}

// Largest consumed share, 0..1. Sequences with hidden last_value are excluded:
// counting them as empty would turn a missing privilege into a healthy metric.
func WorstSequenceUsage(rows []SequenceRow, cfg Config) (float64, bool) {
	var (
		worst float64
		known bool
	)

	for _, r := range rows {
		if !r.LastValueKnown || cfg.ignoredSchema(r.Schema) {
			continue
		}

		known = true

		freePct, _ := effectiveHeadroom(r)
		if used := (100 - freePct) / 100; used > worst {
			worst = used
		}
	}

	return worst, known
}

// A bigint sequence owned by an int4 column overflows the column at 2147483647
// while its own maxvalue still looks nearly untouched.
func effectiveHeadroom(r SequenceRow) (freePct float64, maxValue int64) {
	if !isInt4(r.OwnedColumnType) || r.MaxValue <= int4Max {
		return r.FreePct, r.MaxValue
	}

	span := float64(int4Max) - float64(r.MinValue)
	if span <= 0 {
		return r.FreePct, r.MaxValue
	}

	free := 100 * (float64(int4Max) - float64(r.LastValue)) / span

	return math.Max(free, 0), int4Max
}

func isInt4(columnType string) bool {
	switch strings.ToLower(strings.TrimSpace(columnType)) {
	case "integer", "int4", "int":
		return true
	default:
		return false
	}
}

// Without it, sequences with unreadable last_value would look 100% free.
func sequencePrivilegeSkip(rows []SequenceRow, cfg Config) []Skip {
	if _, ok := enabledCheck(CodeSequenceExhaustion, cfg); !ok {
		return nil
	}

	var hidden int

	for _, r := range rows {
		if !r.LastValueKnown && !cfg.ignoredSchema(r.Schema) {
			hidden++
		}
	}

	if hidden == 0 {
		return nil
	}

	return []Skip{{
		Code:   CodeSequenceExhaustion,
		Reason: SkipInsufficientPrivileges,
		Count:  hidden,
	}}
}

func fromRelationKeys(rows []RelationKeyRow, cfg Config) []Finding {
	noPK, pkEnabled := enabledCheck(CodeNoPrimaryKey, cfg)
	noUnique, uniqueEnabled := enabledCheck(CodeNoUniqueKey, cfg)

	var out []Finding

	for _, r := range rows {
		chk, enabled := noUnique, uniqueEnabled
		if r.HasUnique {
			chk, enabled = noPK, pkEnabled
		}

		if !enabled {
			continue
		}

		out = append(out, Finding{
			Code:       chk.Code,
			Level:      LevelError,
			ObjectType: chk.ObjectType,
			Schema:     r.Schema,
			Object:     r.Object,
			// Only with a unique index present: none of them can serve as REPLICA IDENTITY.
			Params:       Params{UniqueNullable: r.HasUnique && r.UniqueNullable},
			RelatedRoute: chk.RelatedRoute,
		})
	}

	return out
}

func fromSchemaPrivileges(rows []SchemaPrivilegeRow, serverVersionNum int, cfg Config) []Finding {
	chk, ok := enabledCheck(CodePublicCreatePrivilege, cfg)
	if !ok {
		return nil
	}

	// Before PG 15 the open public schema is the factory default, not the owner's choice.
	level := LevelError
	if serverVersionNum > 0 && serverVersionNum < 150000 {
		level = LevelWarning
	}

	out := make([]Finding, 0, len(rows))

	for _, r := range rows {
		out = append(out, Finding{
			Code:         chk.Code,
			Level:        level,
			ObjectType:   chk.ObjectType,
			Schema:       r.Schema,
			Object:       r.Schema,
			Params:       Params{Owner: r.Owner},
			RelatedRoute: chk.RelatedRoute,
		})
	}

	return out
}

func fromUnlogged(rows []UnloggedRow, cfg Config) []Finding {
	relation, relationEnabled := enabledCheck(CodeUnloggedRelation, cfg)
	sequence, sequenceEnabled := enabledCheck(CodeUnloggedSequence, cfg)

	var out []Finding

	for _, r := range rows {
		chk, enabled := relation, relationEnabled
		if r.RelKind == "S" {
			chk, enabled = sequence, sequenceEnabled
		}

		if !enabled {
			continue
		}

		out = append(out, Finding{
			Code:         chk.Code,
			Level:        LevelWarning,
			ObjectType:   chk.ObjectType,
			Schema:       r.Schema,
			Object:       r.Object,
			RelatedRoute: chk.RelatedRoute,
		})
	}

	return out
}

func fromUUIDLikeColumns(rows []ColumnRow, cfg Config) []Finding {
	chk, ok := enabledCheck(CodeUUIDInNonUUIDType, cfg)
	if !ok {
		return nil
	}

	out := make([]Finding, 0, len(rows))

	for _, r := range rows {
		out = append(out, Finding{
			Code:       chk.Code,
			Level:      LevelNotice,
			ObjectType: chk.ObjectType,
			Schema:     r.Schema,
			Object:     r.Object,
			Params: Params{
				Column:     r.Column,
				ColumnType: r.ColumnType,
			},
			RelatedRoute: chk.RelatedRoute,
		})
	}

	return out
}

func fromRelations(rows []RelationRow, code string, cfg Config) []Finding {
	chk, ok := enabledCheck(code, cfg)
	if !ok {
		return nil
	}

	out := make([]Finding, 0, len(rows))

	for _, r := range rows {
		out = append(out, Finding{
			Code:         chk.Code,
			Level:        LevelNotice,
			ObjectType:   chk.ObjectType,
			Schema:       r.Schema,
			Object:       r.Object,
			RelatedRoute: chk.RelatedRoute,
		})
	}

	return out
}

// A name that is both a keyword and unquotable is reported once, as the keyword:
// statements then parse as something else.
func fromUnsafeNames(rows []NameRow, cfg Config) []Finding {
	reserved, reservedEnabled := enabledCheck(CodeReservedWordInName, cfg)
	unsafe, unsafeEnabled := enabledCheck(CodeUnsafeCharsInName, cfg)

	var out []Finding

	for _, r := range rows {
		chk, enabled, level := unsafe, unsafeEnabled, LevelNotice
		if r.Reserved {
			chk, enabled, level = reserved, reservedEnabled, LevelWarning
		}

		if !enabled {
			continue
		}

		// This check spans relkinds; the tables route is wrong for an index or a
		// sequence, so such findings go without a route.
		objectType := objectTypeForRelKind(r.RelKind, chk.ObjectType)

		route := chk.RelatedRoute
		if objectType != chk.ObjectType {
			route = ""
		}

		out = append(out, Finding{
			Code:         chk.Code,
			Level:        level,
			ObjectType:   objectType,
			Schema:       r.Schema,
			Object:       r.Object,
			RelatedRoute: route,
		})
	}

	return out
}

// Views and materialized views stay relations: they are addressed like tables.
func objectTypeForRelKind(relKind, fallback string) string {
	switch relKind {
	case "i", "I":
		return ObjectTypeIndex
	case "S":
		return ObjectTypeSequence
	default:
		return fallback
	}
}

func fromInvalidConstraints(rows []ConstraintRow, cfg Config) []Finding {
	chk, ok := enabledCheck(CodeInvalidConstraint, cfg)
	if !ok {
		return nil
	}

	out := make([]Finding, 0, len(rows))

	for _, r := range rows {
		referenced := r.ReferencedTable
		if r.ReferencedSchema != "" && referenced != "" {
			referenced = r.ReferencedSchema + "." + referenced
		}

		out = append(out, Finding{
			Code:       chk.Code,
			Level:      LevelWarning,
			ObjectType: chk.ObjectType,
			Schema:     r.Schema,
			Object:     r.Object,
			Params: Params{
				Constraint:   r.Constraint,
				ReferencedBy: referenced,
			},
			RelatedRoute: chk.RelatedRoute,
		})
	}

	return out
}

// The first name addresses the finding, so two pairs on one table stay two rows
// through the partition rollup.
func fromPairs(rows []PairRow, code string, level Level, cfg Config) []Finding {
	chk, ok := enabledCheck(code, cfg)
	if !ok {
		return nil
	}

	out := make([]Finding, 0, len(rows))

	for _, r := range rows {
		params := Params{OtherObject: r.Second}
		if chk.ObjectType == ObjectTypeIndex {
			params.Index = r.First
		} else {
			params.Constraint = r.First
		}

		out = append(out, Finding{
			Code:         chk.Code,
			Level:        level,
			ObjectType:   chk.ObjectType,
			Schema:       r.Schema,
			Object:       r.Object,
			Params:       params,
			RelatedRoute: chk.RelatedRoute,
		})
	}

	return out
}

func collapsePartitions(findings []Finding, roots map[ObjectRef]ObjectRef) []Finding {
	if len(findings) == 0 {
		return findings
	}

	// Two columns or constraints of one table are two defects, not one.
	type groupKey struct {
		code   string
		root   ObjectRef
		within string
	}

	var (
		out    = make([]Finding, 0, len(findings))
		groups = make(map[groupKey]int, len(findings))
	)

	for _, f := range findings {
		chk, ok := lookup(f.Code)
		if !ok || !chk.CollapseParts {
			out = append(out, f)
			continue
		}

		self := ObjectRef{Schema: f.Schema, Object: f.Object}

		root, isChild := roots[self]
		if !isChild {
			root = self
		}

		key := groupKey{
			code:   f.Code,
			root:   root,
			within: f.Params.Column + "\x00" + f.Params.Constraint + "\x00" + f.Params.Index,
		}

		idx, seen := groups[key]
		if !seen {
			f.Schema, f.Object = root.Schema, root.Object
			if isChild {
				f.Params.Partitions = 1
			}

			groups[key] = len(out)
			out = append(out, f)

			continue
		}

		out[idx] = mergePartitionFinding(out[idx], f, isChild)
	}

	return out
}

// Keeps the worst child's numbers, so the partition closest to breaking is not hidden.
func mergePartitionFinding(base, child Finding, childIsPartition bool) Finding {
	partitions := base.Params.Partitions
	if childIsPartition {
		partitions++
	}

	// One nullable unique index in the tree is enough for the whole table.
	uniqueNullable := base.Params.UniqueNullable || child.Params.UniqueNullable

	out := base
	if worseThan(child, base) {
		out = child
		out.Schema, out.Object = base.Schema, base.Object
	}

	out.Params.Partitions = partitions
	out.Params.UniqueNullable = uniqueNullable

	return out
}

func worseThan(a, b Finding) bool {
	if levelRank(a.Level) != levelRank(b.Level) {
		return levelRank(a.Level) < levelRank(b.Level)
	}

	return deref(a.Params.UsedPct) > deref(b.Params.UsedPct)
}

func deref(v *float64) float64 {
	if v == nil {
		return 0
	}

	return *v
}

func applySuppression(findings []Finding, cfg Config) []Finding {
	if len(cfg.IgnoreSchemas) == 0 {
		return findings
	}

	out := findings[:0]

	for _, f := range findings {
		if cfg.ignoredSchema(f.Schema) {
			continue
		}

		out = append(out, f)
	}

	return out
}

// Pagination over an unstable order would repeat and drop rows.
func sortFindings(findings []Finding) {
	slices.SortFunc(findings, func(a, b Finding) int {
		if c := cmp.Compare(levelRank(a.Level), levelRank(b.Level)); c != 0 {
			return c
		}

		if c := cmp.Compare(a.Code, b.Code); c != 0 {
			return c
		}

		if c := cmp.Compare(a.Schema, b.Schema); c != 0 {
			return c
		}

		if c := cmp.Compare(a.Object, b.Object); c != 0 {
			return c
		}

		// Several findings of one check can share an object: one per column,
		// constraint or index.
		if c := cmp.Compare(a.Params.Column, b.Params.Column); c != 0 {
			return c
		}

		if c := cmp.Compare(a.Params.Constraint, b.Params.Constraint); c != 0 {
			return c
		}

		if c := cmp.Compare(a.Params.Index, b.Params.Index); c != 0 {
			return c
		}

		// One index can be similar to two others.
		return cmp.Compare(a.Params.OtherObject, b.Params.OtherObject)
	})
}

func sortSkips(skips []Skip) {
	slices.SortFunc(skips, func(a, b Skip) int {
		if c := cmp.Compare(a.Code, b.Code); c != 0 {
			return c
		}

		return cmp.Compare(string(a.Reason), string(b.Reason))
	})
}

func summarize(findings []Finding) map[Level]int {
	summary := map[Level]int{LevelError: 0, LevelWarning: 0, LevelNotice: 0}
	for _, f := range findings {
		summary[f.Level]++
	}

	return summary
}
