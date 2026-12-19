// Package hotobjects stores daily activity deltas as an exact top-N per class
// plus a tail histogram, like MCV list + histogram in pg_stats.
package hotobjects

import (
	"time"

	"github.com/google/uuid"
)

type Kind string

const (
	KindTable Kind = "t"
	KindIndex Kind = "i"
)

// Each class keeps its own top.
type Class string

const (
	ClassReads  Class = "reads"
	ClassWrites Class = "writes"
	ClassIO     Class = "io"
)

var TableClasses = []Class{ClassReads, ClassWrites, ClassIO}

// No writes: PostgreSQL keeps no per-index write counters.
var IndexClasses = []Class{ClassReads, ClassIO}

// Keyed by pg_stat column; holds cumulatives (anchors) or deltas (snapshots).
type Counters map[string]int64

// Cumulative sample that deltas are computed against; overwritten on every snapshot.
type AnchorRow struct {
	Instance   string
	Kind       Kind
	Schema     string
	Object     string
	TableName  string // for indexes: the table the index belongs to
	CapturedAt time.Time
	StatsReset *time.Time
	SizeBytes  int64
	// Fingerprint of the leaf partitions summed into this row; a delta needs
	// the anchor's signature to match, otherwise the sums are not comparable.
	PartSig  string
	Counters Counters
	// QuietSince is when snapshots began confirming no writes on this host;
	// nil for indexes and on a standby.
	QuietSince *time.Time
}

type HostWindow struct {
	From     time.Time `json:"from"`
	To       time.Time `json:"to"`
	Complete bool      `json:"complete"`
	// A change between snapshots invalidates the interval.
	StatsReset *time.Time `json:"stats_reset,omitempty"`
	// ObservedSince is when this host's unbroken primary observation began; nil on a standby.
	ObservedSince *time.Time `json:"observed_since,omitempty"`
}

// Tail (objects outside the top) of one kind within one class.
type Histogram struct {
	// 10th..90th percentiles of RankKey; the UI draws them as bars.
	Deciles []float64 `json:"deciles"`
	// P95, P99: activity is long-tailed, and above P90 deciles have no resolution.
	Upper []float64 `json:"upper"`
	Count int       `json:"count"`
	Sum   int64     `json:"sum"`
	Max   int64     `json:"max"`
}

// Writes has no index part.
type KindHistogram struct {
	Tables  *Histogram `json:"tables,omitempty"`
	Indexes *Histogram `json:"indexes,omitempty"`
}

// sum(top)/sum(all), 0..1.
type KindRatio struct {
	Tables  float64 `json:"tables"`
	Indexes float64 `json:"indexes"`
}

type HostDelta struct {
	Complete bool `json:"complete"`
	// Reads on a standby are invisible in the primary's counters.
	InRecovery bool     `json:"in_recovery"`
	Delta      Counters `json:"delta"`
}

// Delta is the sum over hosts with a valid delta.
type TopEntry struct {
	Rank      int
	Kind      Kind
	Class     Class
	Schema    string
	Object    string
	TableName string
	SizeBytes int64
	Delta     Counters
	PerHost   map[string]HostDelta
}

type Snapshot struct {
	ID           uuid.UUID
	ClusterName  string
	Database     string
	CapturedAt   time.Time
	Windows      map[string]HostWindow
	HostsMissing []string
	Coverage     map[Class]KindRatio
	Histograms   map[Class]KindHistogram
	Top          []TopEntry
}

type HistoryEntry struct {
	CapturedAt time.Time
	Class      Class
	Rank       int
	SizeBytes  int64
	Delta      Counters
}

// Struct key, not schema+"."+object: "a.b"+"c" and "a"+"b.c" would collide.
type ObjectRef struct {
	Schema string
	Object string
}

// Longest complete host window: the base for per-day rates.
func (s *Snapshot) WindowDays() float64 {
	var maxDays float64

	for _, w := range s.Windows {
		if !w.Complete {
			continue
		}

		if d := w.To.Sub(w.From).Hours() / 24; d > maxDays {
			maxDays = d
		}
	}

	return maxDays
}

func (s *Snapshot) Histogram(kind Kind, class Class) *Histogram {
	h := s.Histograms[class]
	if kind == KindIndex {
		return h.Indexes
	}

	return h.Tables
}

func (s *Snapshot) CoverageFor(kind Kind, class Class) float64 {
	c := s.Coverage[class]
	if kind == KindIndex {
		return c.Indexes
	}

	return c.Tables
}
