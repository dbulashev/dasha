package schemalint

import (
	"slices"

	"github.com/dbulashev/dasha/internal/enums"
)

// PG 14, the oldest version in the CI matrix.
const MinSupportedVersion = 140000

// Several checks may share one query; the code is picked while converting rows
// to findings.
type Check struct {
	Code           string
	ObjectType     string
	Query          enums.Query
	MinVersion     int
	DefaultEnabled bool
	RelatedRoute   string
	CollapseParts  bool // roll findings up to the root partitioned table
	// Grant needed beyond the basics; shown when the check is skipped.
	RequiredPrivilege string
}

// Single source of truth for the API, the page and MCP.
var registry = []Check{
	{
		Code:           CodeSequenceExhaustion,
		ObjectType:     ObjectTypeSequence,
		Query:          enums.QuerySchemaLintSequencesUsage,
		MinVersion:     MinSupportedVersion,
		DefaultEnabled: true,
		RelatedRoute:   "/schema-lint",
		// pg_monitor / pg_read_all_stats do not cover last_value: it needs SELECT or
		// USAGE on the sequence, or ownership.
		RequiredPrivilege: "SELECT or USAGE on the sequences (GRANT SELECT ON ALL SEQUENCES IN SCHEMA ... TO <role>)",
	},
	{
		Code:           CodeNoPrimaryKey,
		ObjectType:     ObjectTypeRelation,
		Query:          enums.QuerySchemaLintRelationsWithoutKey,
		MinVersion:     MinSupportedVersion,
		DefaultEnabled: true,
		RelatedRoute:   "/tables",
		CollapseParts:  true,
	},
	{
		Code:           CodeNoUniqueKey,
		ObjectType:     ObjectTypeRelation,
		Query:          enums.QuerySchemaLintRelationsWithoutKey,
		MinVersion:     MinSupportedVersion,
		DefaultEnabled: true,
		RelatedRoute:   "/tables",
		CollapseParts:  true,
	},
	{
		Code:           CodePublicCreatePrivilege,
		ObjectType:     ObjectTypeSchema,
		Query:          enums.QuerySchemaLintPublicCreatePrivileges,
		MinVersion:     MinSupportedVersion,
		DefaultEnabled: true,
		RelatedRoute:   "/schema-lint",
	},
	{
		Code:           CodeUnloggedRelation,
		ObjectType:     ObjectTypeRelation,
		Query:          enums.QuerySchemaLintUnloggedObjects,
		MinVersion:     MinSupportedVersion,
		DefaultEnabled: true,
		RelatedRoute:   "/tables",
		CollapseParts:  true,
	},
	{
		Code:           CodeUnloggedSequence,
		ObjectType:     ObjectTypeSequence,
		Query:          enums.QuerySchemaLintUnloggedObjects,
		MinVersion:     MinSupportedVersion,
		DefaultEnabled: true,
		RelatedRoute:   "/schema-lint",
	},
	{
		Code:           CodeUUIDInNonUUIDType,
		ObjectType:     ObjectTypeAttribute,
		Query:          enums.QuerySchemaLintUuidLikeColumns,
		MinVersion:     MinSupportedVersion,
		DefaultEnabled: true,
		RelatedRoute:   "/tables",
		CollapseParts:  true,
	},
	{
		Code:       CodeRelationWithoutFk,
		ObjectType: ObjectTypeRelation,
		Query:      enums.QuerySchemaLintRelationsWithoutFk,
		MinVersion: MinSupportedVersion,
		// On schemas without foreign keys this fires on every table.
		DefaultEnabled: false,
		RelatedRoute:   "/fk-analysis",
		CollapseParts:  true,
	},
	{
		Code:           CodeRelationWithoutColumns,
		ObjectType:     ObjectTypeRelation,
		Query:          enums.QuerySchemaLintRelationsWithoutColumns,
		MinVersion:     MinSupportedVersion,
		DefaultEnabled: true,
		RelatedRoute:   "/tables",
		CollapseParts:  true,
	},
	{
		Code:           CodeReservedWordInName,
		ObjectType:     ObjectTypeRelation,
		Query:          enums.QuerySchemaLintUnsafeNames,
		MinVersion:     MinSupportedVersion,
		DefaultEnabled: true,
		RelatedRoute:   "/tables",
	},
	{
		Code:           CodeUnsafeCharsInName,
		ObjectType:     ObjectTypeRelation,
		Query:          enums.QuerySchemaLintUnsafeNames,
		MinVersion:     MinSupportedVersion,
		DefaultEnabled: true,
		RelatedRoute:   "/tables",
	},
	// Below: queries shared with their own pages, so the two views cannot drift apart.
	{
		Code:           CodeInvalidConstraint,
		ObjectType:     ObjectTypeConstraint,
		Query:          enums.QueryConstraintsInvalidConstraints,
		MinVersion:     MinSupportedVersion,
		DefaultEnabled: true,
		RelatedRoute:   "/fk-analysis",
		CollapseParts:  true,
	},
	{
		Code:           CodeFkTypeMismatch,
		ObjectType:     ObjectTypeConstraint,
		Query:          enums.QueryFksTypeMismatch,
		MinVersion:     MinSupportedVersion,
		DefaultEnabled: true,
		RelatedRoute:   "/fk-analysis",
		CollapseParts:  true,
	},
	{
		Code:           CodeFkNullable,
		ObjectType:     ObjectTypeConstraint,
		Query:          enums.QueryFksPossibleNulls,
		MinVersion:     MinSupportedVersion,
		DefaultEnabled: true,
		RelatedRoute:   "/fk-analysis",
		CollapseParts:  true,
	},
	{
		// A candidate list for a human to judge, not a defect.
		Code:           CodeFkSimilar,
		ObjectType:     ObjectTypeConstraint,
		Query:          enums.QueryFksPossibleSimilar1,
		MinVersion:     MinSupportedVersion,
		DefaultEnabled: false,
		RelatedRoute:   "/fk-analysis",
		CollapseParts:  true,
	},
	{
		Code:           CodeIndexSimilar,
		ObjectType:     ObjectTypeIndex,
		Query:          enums.QueryIndexesSimilar3,
		MinVersion:     MinSupportedVersion,
		DefaultEnabled: false,
		RelatedRoute:   "/indexes-problems",
		CollapseParts:  true,
	},
	{
		Code:           CodeBtreeOnArray,
		ObjectType:     ObjectTypeIndex,
		Query:          enums.QueryIndexesBtreeOnArray,
		MinVersion:     MinSupportedVersion,
		DefaultEnabled: true,
		RelatedRoute:   "/indexes-problems",
		CollapseParts:  true,
	},
}

// In report order.
func Registry() []Check {
	return slices.Clone(registry)
}

func lookup(code string) (Check, bool) {
	for _, c := range registry {
		if c.Code == code {
			return c, true
		}
	}

	return Check{}, false
}

type QueryPlan struct {
	Query enums.Query
	Codes []string
}

// One query serves every check reading the same rows; it runs while at least
// one of its checks is enabled.
func Plan(cfg Config, serverVersionNum int) ([]QueryPlan, []Skip) {
	var (
		plans []QueryPlan
		skips []Skip
	)

	index := make(map[enums.Query]int, len(registry))

	for _, chk := range registry {
		switch {
		case !cfg.enabled(chk):
			skips = append(skips, Skip{Code: chk.Code, Reason: SkipDisabled})
			continue
		case serverVersionNum > 0 && serverVersionNum < chk.MinVersion:
			skips = append(skips, Skip{Code: chk.Code, Reason: SkipUnsupportedVersion})
			continue
		}

		if i, ok := index[chk.Query]; ok {
			plans[i].Codes = append(plans[i].Codes, chk.Code)
			continue
		}

		index[chk.Query] = len(plans)
		plans = append(plans, QueryPlan{Query: chk.Query, Codes: []string{chk.Code}})
	}

	return plans, skips
}

func RequiredPrivilege(code string) string {
	chk, ok := lookup(code)
	if !ok {
		return ""
	}

	return chk.RequiredPrivilege
}
