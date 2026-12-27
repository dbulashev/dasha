package source

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/dbulashev/dasha/internal/config"
)

type FieldMap struct {
	// Timestamp and Host are never in a preset: the delivery agent names them,
	// PostgreSQL writes neither.
	Timestamp string
	Severity  string
	Text      string
	Host      string
	Database  string
	User      string
	PID       string
	// Optional: written only with compute_query_id on, never by a pooler.
	QueryID string
	// Optional; jsonlog omits it for 00000.
	SQLState string
	// Optional; the only place a canceled autovacuum names its table.
	Context string
	// Values pass through sanitize.SQL() before leaving the backend.
	Mask []string
	// In the casing the source stores them.
	Severities []string
	// Field an exact-match filter must use when the store indexes the field as
	// analyzed text.
	KeywordFields map[string]string
	HostMatch     string
}

const (
	HostMatchExact  = "exact"
	HostMatchSuffix = "suffix"
)

func (m FieldMap) Empty() bool {
	return m.Text == ""
}

// Without an override the field is assumed to be indexed as keyword already.
func (m FieldMap) Keyword(field string) string {
	if kw, ok := m.KeywordFields[field]; ok && kw != "" {
		return kw
	}

	return field
}

func (m FieldMap) CanonicalSeverity(raw string) (string, bool) {
	for _, v := range m.Severities {
		if strings.EqualFold(v, raw) {
			return v, true
		}
	}

	return "", false
}

// Must agree with the host filters of the sources. In suffix mode the record holds
// an FQDN that starts with the configured host.
func (m FieldMap) MatchesHost(configured, logged string) bool {
	if logged == configured {
		return true
	}

	return m.HostMatch == HostMatchSuffix && strings.HasPrefix(logged, configured+".")
}

var presets = map[string]FieldMap{
	PresetCSVLog: {
		Severity:   "error_severity",
		Text:       "message",
		Database:   "database_name",
		User:       "user_name",
		PID:        "process_id",
		QueryID:    "query_id",
		SQLState:   "sql_state_code",
		Context:    "context",
		Mask:       []string{"message", "query", "internal_query", "detail", "hint", "context"},
		Severities: pgSeverities,
	},
	PresetJSONLog: {
		Severity:   "error_severity",
		Text:       "message",
		Database:   "dbname",
		User:       "user",
		PID:        "pid",
		QueryID:    "query_id",
		SQLState:   "state_code",
		Context:    "context",
		Mask:       []string{"message", "statement", "internal_query", "detail", "hint", "context"},
		Severities: pgSeverities,
	},
	PresetOdyssey: {
		Severity:   "level",
		Text:       "text",
		Database:   "db",
		User:       "user",
		PID:        "pid",
		Mask:       []string{"text"},
		Severities: []string{"debug", "info", "warning", "error", "fatal"},
	},
	// pgbouncer writes plain text; these are the fields of the reference parser
	// in demo/opensearch/parsers-pg.conf.
	PresetPgBouncer: {
		Severity:   "level",
		Text:       "msg",
		PID:        "pid",
		Mask:       []string{"msg"},
		Severities: []string{"NOISE", "DEBUG", "LOG", "WARNING", "ERROR", "FATAL"},
	},
}

// PresetNone leaves every role to the configuration.
const (
	PresetCSVLog    = "csvlog"
	PresetJSONLog   = "jsonlog"
	PresetOdyssey   = "odyssey"
	PresetPgBouncer = "pgbouncer"
	PresetNone      = "none"
)

var pgSeverities = []string{
	"DEBUG", "LOG", "INFO", "NOTICE", "WARNING", "ERROR", "FATAL", "PANIC",
}

func Preset(name string) (FieldMap, bool) {
	fm, ok := presets[name]
	if !ok {
		return FieldMap{}, false
	}

	fm.Mask = slices.Clone(fm.Mask)
	fm.Severities = slices.Clone(fm.Severities)

	return fm, true
}

const (
	RoleTimestamp = "timestamp"
	RoleSeverity  = "severity"
	RoleText      = "text"
	RoleHost      = "host"
	RoleDatabase  = "database"
	RoleUser      = "user"
	RolePID       = "pid"
	RoleQueryID   = "query_id"
	RoleSQLState  = "sql_state"
	RoleContext   = "context"
)

func (m FieldMap) Roles() map[string]string {
	roles := make(map[string]string, 10)

	for role, field := range map[string]string{
		RoleTimestamp: m.Timestamp,
		RoleSeverity:  m.Severity,
		RoleText:      m.Text,
		RoleHost:      m.Host,
		RoleDatabase:  m.Database,
		RoleUser:      m.User,
		RolePID:       m.PID,
		RoleQueryID:   m.QueryID,
		RoleSQLState:  m.SQLState,
		RoleContext:   m.Context,
	} {
		if field != "" {
			roles[role] = field
		}
	}

	return roles
}

func FieldMapFromConfig(c config.LogFieldMapConfig) (FieldMap, error) {
	fm := FieldMap{}

	if c.Preset != "" && c.Preset != PresetNone {
		p, ok := Preset(c.Preset)
		if !ok {
			return FieldMap{}, fmt.Errorf("%w: unknown field map preset %q", ErrConfig, c.Preset)
		}

		fm = p
	}

	for _, o := range []struct {
		dst *string
		src string
	}{
		{&fm.Timestamp, c.Timestamp},
		{&fm.Severity, c.Severity},
		{&fm.Text, c.Text},
		{&fm.Host, c.Host},
		{&fm.Database, c.Database},
		{&fm.User, c.User},
		{&fm.PID, c.PID},
		{&fm.QueryID, c.QueryID},
		{&fm.SQLState, c.SQLState},
		{&fm.Context, c.Context},
		{&fm.HostMatch, c.HostMatch},
	} {
		if o.src != "" {
			*o.dst = o.src
		}
	}

	if len(c.Mask) > 0 {
		fm.Mask = slices.Clone(c.Mask)
	}

	if len(c.Severities) > 0 {
		fm.Severities = slices.Clone(c.Severities)
	}

	fm.KeywordFields = maps.Clone(c.KeywordFields)

	if fm.HostMatch == "" {
		fm.HostMatch = HostMatchExact
	}

	if fm.HostMatch != HostMatchExact && fm.HostMatch != HostMatchSuffix {
		return FieldMap{}, fmt.Errorf("%w: host_match %q (want exact|suffix)", ErrConfig, fm.HostMatch)
	}

	var missing []string

	for role, field := range map[string]string{
		RoleTimestamp: fm.Timestamp,
		RoleSeverity:  fm.Severity,
		RoleText:      fm.Text,
		RoleHost:      fm.Host,
	} {
		if field == "" {
			missing = append(missing, role)
		}
	}

	if len(missing) > 0 {
		slices.Sort(missing)

		return FieldMap{}, fmt.Errorf("%w: field map has no %s", ErrConfig, strings.Join(missing, ", "))
	}

	if len(fm.Severities) == 0 {
		return FieldMap{}, fmt.Errorf("%w: field map lists no severity values", ErrConfig)
	}

	fm.Mask = resolveMask(fm)

	return fm, nil
}

// The text field is always masked, and a bare entry also covers the same field
// beside the text field: text "pg.message" masks "pg.detail" as well as "detail".
func resolveMask(fm FieldMap) []string {
	prefix := ""
	if i := strings.LastIndex(fm.Text, "."); i >= 0 {
		prefix = fm.Text[:i+1]
	}

	out := make([]string, 0, len(fm.Mask)+1)
	seen := make(map[string]struct{}, len(fm.Mask)+1)

	add := func(field string) {
		if _, dup := seen[field]; field == "" || dup {
			return
		}

		seen[field] = struct{}{}
		out = append(out, field)
	}

	add(fm.Text)

	for _, field := range fm.Mask {
		add(field)

		if prefix != "" && !strings.Contains(field, ".") {
			add(prefix + field)
		}
	}

	return out
}
