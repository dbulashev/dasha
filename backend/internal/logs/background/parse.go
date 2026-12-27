// Package background turns checkpoint and autovacuum log records into findings.
// Pure functions; it reaches no log source.
package background

import (
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	checkpointPrefix = "checkpoint starting:"
	walSizePrefix    = `parameter "max_wal_size" `
	canceledPrefix   = "canceling autovacuum task"
)

// The order breaks ties between checkpoints logged at the same instant.
type cause int

const (
	causeWAL cause = iota
	causeTime
	causeRequested
	causeOther
)

// First match wins: time is added to any checkpoint that is also due by schedule.
var causeWords = []struct {
	word  string
	cause cause
}{
	{"shutdown", causeOther},
	{"end-of-recovery", causeOther},
	{"wal", causeWAL},
	{"time", causeTime},
}

func parseCause(text string) cause {
	flags := strings.Fields(strings.TrimPrefix(text, checkpointPrefix))

	for _, w := range causeWords {
		for _, f := range flags {
			if f == w.word {
				return w.cause
			}
		}
	}

	return causeRequested
}

// A session that tries to SET max_wal_size logs an ERROR with the same beginning.
func isWALSizeChange(text string) bool {
	rest, ok := strings.CutPrefix(text, walSizePrefix)

	return ok && (strings.HasPrefix(rest, "changed to ") || strings.HasPrefix(rest, "removed from configuration file"))
}

func isVacuum(text string) bool {
	return strings.HasPrefix(text, "automatic vacuum") || strings.HasPrefix(text, "automatic aggressive vacuum")
}

// PostgreSQL 14 labels the cutoff "oldest xmin".
type cutoff struct {
	label string
	xid   uint32
}

type vacuum struct {
	at           time.Time
	table        string
	indexScans   int
	remain       int64
	notRemovable int64
	cutoff       cutoff
	elapsed      time.Duration
}

// The cutoff is computed when the vacuum starts, the record is written when it ends.
func (v vacuum) start() time.Time {
	return v.at.Add(-v.elapsed)
}

var (
	// The space after the number keeps a table name that holds `": index scans: 7` whole.
	vacuumHeadRe = regexp.MustCompile(`(?s) of table "(.+?)": index scans: (\d+)\s`)
	tuplesRe     = regexp.MustCompile(`tuples: \d+ removed, (\d+) remain, (\d+) are dead but not yet removable`)
	cutoffRe     = regexp.MustCompile(`(removable cutoff|oldest xmin): (\d+)`)
	elapsedRe    = regexp.MustCompile(`(?s).*elapsed: (\d+\.\d+) s`)
)

func parseVacuum(at time.Time, text string) (vacuum, bool) {
	head := vacuumHeadRe.FindStringSubmatchIndex(text)
	if head == nil {
		return vacuum{}, false
	}

	// Names may hold anything, so the other fields are searched after the header.
	body := text[head[1]:]

	tuples := tuplesRe.FindStringSubmatch(body)
	cut := cutoffRe.FindStringSubmatch(body)
	elapsed := elapsedRe.FindStringSubmatch(body)

	if tuples == nil || cut == nil || elapsed == nil {
		return vacuum{}, false
	}

	scans, errScans := strconv.Atoi(text[head[4]:head[5]])
	remain, errRemain := strconv.ParseInt(tuples[1], 10, 64)
	notRemovable, errDead := strconv.ParseInt(tuples[2], 10, 64)
	xid, errXID := strconv.ParseUint(cut[2], 10, 32)
	took, errElapsed := time.ParseDuration(elapsed[1] + "s")

	for _, err := range []error{errScans, errRemain, errDead, errXID, errElapsed} {
		if err != nil {
			return vacuum{}, false
		}
	}

	return vacuum{
		at: at,
		// A substring would keep the whole record in memory.
		table:        strings.Clone(text[head[2]:head[3]]),
		indexScans:   scans,
		remain:       remain,
		notRemovable: notRemovable,
		cutoff:       cutoff{label: strings.Clone(cut[1]), xid: uint32(xid)},
		elapsed:      took,
	}, true
}

// Matches over the whole context, not by line: a table name may hold a line break.
var canceledRe = regexp.MustCompile(`(?m)^\s*(?:(automatic analyze of table |processing work entry for relation )|` +
	`automatic vacuum of table "((?s:.+?))"\s*$)`)

// The table is empty when the context does not name it. ok is false for a
// canceled autoanalyze or work entry (BRIN summarization).
func canceledTable(context string) (table string, ok bool) {
	m := canceledRe.FindStringSubmatch(context)

	switch {
	case m == nil:
		return "", true
	case m[1] != "":
		return "", false
	default:
		return strings.Clone(m[2]), true
	}
}
