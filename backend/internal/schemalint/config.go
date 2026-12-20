package schemalint

import (
	"path/filepath"
	"slices"
	"time"
)

// Default sequence thresholds, in percent of values still free.
const (
	DefaultSequenceErrorPct   = 5.0
	DefaultSequenceWarningPct = 10.0
	DefaultSequenceNoticePct  = 20.0
)

// TTL of the worst-sequence number for the health score, which is polled from
// the home page and costs a read of every sequence in every database.
// Sequences drain over days, so 15 minutes of staleness hides nothing.
const DefaultSequenceCacheTTL = 15 * time.Minute

type Config struct {
	DisabledChecks     []string           `mapstructure:"disabled_checks"`
	EnabledChecks      []string           `mapstructure:"enabled_checks"`
	IgnoreSchemas      []string           `mapstructure:"ignore_schemas"`
	SequenceThresholds map[string]float64 `mapstructure:"sequence_thresholds"`
	SequenceCacheTTL   time.Duration      `mapstructure:"sequence_cache_ttl"`
}

// disabled_checks wins over enabled_checks, so a silenced check never reappears.
func (c Config) enabled(chk Check) bool {
	if slices.Contains(c.DisabledChecks, chk.Code) {
		return false
	}

	if slices.Contains(c.EnabledChecks, chk.Code) {
		return true
	}

	return chk.DefaultEnabled
}

// System schemas are already excluded in SQL.
func (c Config) ignoredSchema(schema string) bool {
	for _, mask := range c.IgnoreSchemas {
		if ok, err := filepath.Match(mask, schema); err == nil && ok {
			return true
		}
	}

	return false
}

func (c Config) sequenceThreshold(l Level) float64 {
	if v, ok := c.SequenceThresholds[string(l)]; ok {
		return v
	}

	switch l {
	case LevelError:
		return DefaultSequenceErrorPct
	case LevelWarning:
		return DefaultSequenceWarningPct
	case LevelNotice:
		return DefaultSequenceNoticePct
	default:
		return DefaultSequenceNoticePct
	}
}

// For the health-score rule, so both sides agree at the boundary. Headroom only:
// the int4-owner escalation of fromSequences is not applied. A nil map means defaults.
func LevelForFreePct(freePct float64, thresholds map[string]float64) (Level, bool) {
	return Config{SequenceThresholds: thresholds}.sequenceLevel(freePct) //nolint:exhaustruct
}

// false when the sequence has enough room to not be worth reporting.
func (c Config) sequenceLevel(freePct float64) (Level, bool) {
	switch {
	case freePct < c.sequenceThreshold(LevelError):
		return LevelError, true
	case freePct < c.sequenceThreshold(LevelWarning):
		return LevelWarning, true
	case freePct < c.sequenceThreshold(LevelNotice):
		return LevelNotice, true
	default:
		return "", false
	}
}

func (c Config) SequenceCacheTTLOrDefault() time.Duration {
	if c.SequenceCacheTTL <= 0 {
		return DefaultSequenceCacheTTL
	}

	return c.SequenceCacheTTL
}
