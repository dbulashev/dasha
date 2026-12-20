package sqlparse

import (
	"regexp"
	"strings"
)

// pg_stat_statements turns `timestamptz '2024-01-01'` into `timestamptz $1`, which
// does not parse: a type name may precede only a string constant.
// The type list is closed: `LIMIT $1`, `LIKE $1`, `AT TIME ZONE $1` have the same shape.
var (
	intervalParam = regexp.MustCompile(`(?i)\binterval(\s*\(\s*\d+\s*\))?\s+(\$\d+)` +
		`((?:\s+(?:year|month|day|hour|minute|second)\b(?:\s*\(\s*\d+\s*\))?` +
		`(?:\s+to\s+(?:month|hour|minute|second)\b(?:\s*\(\s*\d+\s*\))?)?)?)`)

	typedParam = regexp.MustCompile(`(?i)\b((?:[a-z_][a-z0-9_$]*\s*\.\s*)?\b(?:` +
		`timestamptz|timetz|` +
		`timestamp(?:\s*\(\s*\d+\s*\))?(?:\s+with(?:out)?\s+time\s+zone)?|` +
		`time(?:\s*\(\s*\d+\s*\))?(?:\s+with(?:out)?\s+time\s+zone)?|` +
		`double\s+precision|national\s+char(?:acter)?(?:\s+varying)?|` +
		`char(?:acter)?(?:\s+varying)?|bit(?:\s+varying)?|varbit|varchar|bpchar|nchar|` +
		`numeric|decimal|dec|float8|float4|float|real|integer|int8|int4|int2|int|` +
		`smallint|bigint|boolean|bool|date|text|uuid|jsonb|json|bytea|inet|cidr|` +
		`macaddr8|macaddr|money|xml|name|oid|regclass|tsvector|tsquery|citext|hstore` +
		`)(?:\s*\(\s*\d+\s*(?:,\s*\d+\s*)?\))?)\s+(\$\d+)\b`)
)

// `timestamptz $1` becomes `$1::timestamptz`, `interval $1 day` becomes
// `CAST($1 AS interval day)`. The cast lands on the parameter, so the plan is unchanged.
func RestoreParamCasts(sql string) string {
	if !strings.Contains(sql, "$") {
		return sql
	}

	out := intervalParam.ReplaceAllString(sql, `CAST(${2} AS interval${1}${3})`)

	return typedParam.ReplaceAllString(out, `${2}::${1}`)
}
