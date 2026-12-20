package indexadvisor

import "time"

// MinTableRows equals the threshold of the indexes/missing signal, so the two
// agree on whether a table is big enough.
const (
	DefaultMaxQueries      = 500
	DefaultMaxQueryBytes   = 100 * 1024
	DefaultMaxCandidates   = 50
	DefaultMaxIndexColumns = 3
	DefaultMinTableRows    = 10000
	DefaultParseCacheSize  = 1000
	DefaultTimeout         = 60 * time.Second
)

// An hour: the log scan is bounded in records, not time, so a wider window on a
// busy cluster spends the budget before reaching the present and returns a partial count.
const DefaultEvidenceWindow = time.Hour

// Past four columns a btree candidate is guesswork: the normalized text of
// pg_stat_statements has no constants, so the selectivity of the key tail is unknown.
const MaxIndexColumnsCeiling = 4

type Config struct {
	// Defaults to true. Exists to turn off the WASM parser if it is expensive on a
	// host, not for safety: the feature is read-only.
	Enabled         *bool         `mapstructure:"enabled"`
	MaxQueries      int           `mapstructure:"max_queries"`
	MaxQueryBytes   int           `mapstructure:"max_query_bytes"`
	MaxCandidates   int           `mapstructure:"max_candidates"`
	MaxIndexColumns int           `mapstructure:"max_index_columns"`
	MinTableRows    int64         `mapstructure:"min_table_rows"`
	ParseCacheSize  int           `mapstructure:"parse_cache_size"`
	Timeout         time.Duration `mapstructure:"timeout"`
	// Whether plans are read at all is log_insights.index_advisor_evidence.
	EvidenceWindow time.Duration `mapstructure:"evidence_window"`
}

func (c Config) IsEnabled() bool { return c.Enabled == nil || *c.Enabled }

func (c Config) WithDefaults() Config {
	if c.MaxQueries <= 0 {
		c.MaxQueries = DefaultMaxQueries
	}

	if c.MaxQueryBytes <= 0 {
		c.MaxQueryBytes = DefaultMaxQueryBytes
	}

	if c.MaxCandidates <= 0 {
		c.MaxCandidates = DefaultMaxCandidates
	}

	if c.MaxIndexColumns <= 0 {
		c.MaxIndexColumns = DefaultMaxIndexColumns
	}

	if c.MaxIndexColumns > MaxIndexColumnsCeiling {
		c.MaxIndexColumns = MaxIndexColumnsCeiling
	}

	if c.MinTableRows <= 0 {
		c.MinTableRows = DefaultMinTableRows
	}

	if c.ParseCacheSize <= 0 {
		c.ParseCacheSize = DefaultParseCacheSize
	}

	if c.Timeout <= 0 {
		c.Timeout = DefaultTimeout
	}

	if c.EvidenceWindow <= 0 {
		c.EvidenceWindow = DefaultEvidenceWindow
	}

	return c
}
