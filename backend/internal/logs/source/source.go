// Package source defines the log source contract. Filtering, masking,
// deduplication and pagination stay in the logs service, so every source behaves alike.
package source

import (
	"context"
	"errors"
	"time"

	"github.com/dbulashev/dasha/internal/config"
)

var (
	ErrStream      = errors.New("stream not supported by log source")
	ErrUnavailable = errors.New("log source unavailable for cluster")
	// Also a missing index or credentials the store rejects.
	ErrConfig       = errors.New("log source misconfigured")
	ErrInvalidToken = errors.New("invalid page token")
	// Stopped before the range was exhausted and has no cursor to continue.
	ErrPartial = errors.New("log source stopped early")
)

// Wire values of the service_type API parameter.
const (
	StreamPostgreSQL = config.LogStreamPostgreSQL
	StreamPooler     = config.LogStreamPooler
)

// Token resumes reading right after this record.
type Record struct {
	Timestamp time.Time
	Fields    map[string]string
	Token     string
}

// Values are already validated. Pushdown may only narrow the result: the
// authoritative filtering runs on the Dasha side.
type Filter struct {
	Severities []string
	Host       string
	QueryID    *int64
	// Every wanted record holds at least one word of each group. Built by the
	// backend, never from user input.
	Words [][]string
	// Case-insensitive substrings of the text field, as typed.
	Substrings []string
	// Matched by the store's own rules and not rechecked after reading, so a
	// provider runs all of them or none.
	Terms []string
	// Case-insensitive substrings.
	Database, User string
}

// Why Substrings or Terms did not reach the store.
type TextSkip string

const (
	TextSkipNone        TextSkip = ""
	TextSkipUnsupported TextSkip = "unsupported"
	TextSkipMapping     TextSkip = "mapping"
)

// TextSkip is set only when the input held Substrings or Terms and none of them
// reached the store.
type Narrowed struct {
	Filter
	TextSkip TextSkip
}

type StreamParams struct {
	Cluster  config.Cluster
	Stream   string
	From, To time.Time
	Filter   Filter
	Token    string
}

type CheckResult struct {
	// Resolved upstream location: an index name, a cluster id.
	Target string
	// Records in the probe window; a streaming source stops at its own probe limit.
	Documents int
	// Role to the field name present upstream.
	Found   map[string]string
	Missing []string
	// Mapped field to the type the store indexes it as.
	Types map[string]string
	// Unmasked; the caller masks it before it leaves the backend.
	Sample map[string]string
}

type Provider interface {
	Streams() []string
	// The zero FieldMap means the stream is unknown.
	Fields(stream string) FieldMap
	// Records arrive ordered by timestamp, but the order within one timestamp
	// may differ between reads, so a cursor resumes by skipping the records
	// already delivered at that timestamp, not by position.
	Stream(ctx context.Context, p StreamParams, fn func(Record) bool) error
	// Returns the subset of p.Filter pushed down to the store. A part that could
	// drop a matching record is left out (a phrase on a keyword field matches
	// nothing). Stream applies whatever filter it is handed.
	Narrow(ctx context.Context, p StreamParams) Narrowed
	Check(ctx context.Context, cluster config.Cluster, stream string) (CheckResult, error)
}

// Implemented by providers that run Filter.Terms.
type WordSearcher interface {
	WordSearch() bool
}

// Implemented by providers bound to clusters by their shape rather than by an
// explicit name in the configuration.
type ClusterMatcher interface {
	Matches(cluster config.Cluster) bool
}

func SkipText(in Filter, reason TextSkip) TextSkip {
	if len(in.Substrings) == 0 && len(in.Terms) == 0 {
		return TextSkipNone
	}

	return reason
}
