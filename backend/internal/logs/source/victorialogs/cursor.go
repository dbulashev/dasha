package victorialogs

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"time"

	"github.com/dbulashev/dasha/internal/logs/source"
)

// The cursor travels as a query parameter.
const maxTokenBytes = 4096

// Resumes at the last delivered timestamp, skipping records already handed out
// there. A VictoriaLogs record has no id, so its content hash stands in.
type cursor struct {
	TS     time.Time `json:"ts"`
	Hashes []string  `json:"h"`
}

func encodeCursor(c cursor) (string, error) {
	raw, err := json.Marshal(c)
	if err != nil {
		return "", fmt.Errorf("encode cursor: %w", err)
	}

	return base64.RawURLEncoding.EncodeToString(raw), nil
}

func decodeCursor(token string) (cursor, error) {
	if token == "" {
		return cursor{}, nil //nolint:exhaustruct
	}

	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return cursor{}, fmt.Errorf("%w: malformed page token", source.ErrInvalidToken) //nolint:exhaustruct
	}

	var c cursor
	if err := json.Unmarshal(raw, &c); err != nil {
		return cursor{}, fmt.Errorf("%w: malformed page token", source.ErrInvalidToken) //nolint:exhaustruct
	}

	return c, nil
}

// A token carried over from a wider range must not lift the caller's bound.
func resumeAt(c cursor, to time.Time) time.Time {
	if c.TS.IsZero() || c.TS.After(to) {
		return to
	}

	return c.TS
}

// Length-prefixed, so a separator byte inside a key or value cannot shift a boundary.
func hashRecord(fields map[string]string) string {
	h := sha256.New()

	for _, k := range sortedKeys(fields) {
		_, _ = fmt.Fprintf(h, "%d:%s%d:%s", len(k), k, len(fields[k]), fields[k])
	}

	return base64.RawURLEncoding.EncodeToString(h.Sum(nil)[:8])
}

// The skip list is a multiset: two identical records at one timestamp are two records.
type boundary struct {
	ts     time.Time
	hashes []string
	// Unmatched skip-list entries within the current batch; the list is re-read on every request.
	remaining map[string]int
}

func newBoundary(c cursor) boundary {
	return boundary{ts: c.TS, hashes: c.Hashes, remaining: map[string]int{}}
}

func (b *boundary) beginBatch() {
	b.remaining = make(map[string]int, len(b.hashes))
	for _, h := range b.hashes {
		b.remaining[h]++
	}
}

func (b *boundary) seen(ts time.Time, hash string) bool {
	if !ts.Equal(b.ts) || b.remaining[hash] == 0 {
		return false
	}

	b.remaining[hash]--

	return true
}

func (b *boundary) add(ts time.Time, hash string) {
	if !ts.Equal(b.ts) {
		b.ts = ts
		b.hashes = nil
		b.remaining = map[string]int{}
	}

	b.hashes = append(b.hashes, hash)
}
