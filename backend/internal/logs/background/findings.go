package background

import (
	"cmp"
	"math"
	"slices"
	"strconv"
	"time"
)

const (
	CodeMaxWALSizeLow        = "max_wal_size_low"
	CodeAutovacuumCanceled   = "autovacuum_canceled"
	CodeDeadNotRemovable     = "dead_not_removable"
	CodeVacuumLong           = "vacuum_long"
	CodeRepeatedIndexScans   = "repeated_index_scans"
	CodeCheckpointsByCommand = "checkpoints_by_command"
)

const (
	minWALCheckpoints       = 10
	minWALPercent           = 20 // of wal and time checkpoints
	intervalPercentile      = 10
	maxAdvisedGB            = 100
	minRequestedCheckpoints = 10
	minRequestedPercent     = 20 // of all checkpoints
	minCanceled             = 3
	minNotRemovable         = 10_000
	minNotRemovablePercent  = 20 // of remaining tuples
	// Tables vacuumed at almost the same time share a cutoff without any long transaction.
	minCutoffHeld   = 10 * time.Minute
	minLongVacuum   = time.Hour
	maxTables       = 10
	mbPerGB         = 1024
	severityLog     = "LOG"
	severityError   = "ERROR"
	searchIndexScan = "index scans: "
)

type TableValue struct {
	Table string
	Value float64
}

// Tables holds the first maxTables of TablesTotal. SearchMessage and
// SearchSeverity find the records in the log search.
type Finding struct {
	Code           string
	Host           string
	FirstSeen      time.Time
	LastSeen       time.Time
	Params         map[string]any
	Tables         []TableValue
	TablesTotal    int
	SearchMessage  string
	SearchSeverity string
}

type rule struct {
	code string
	find func(h *hostStats, s *Settings) []Finding
}

// Findings are reported in this order.
var rules = []rule{
	{CodeMaxWALSizeLow, findMaxWALSizeLow},
	{CodeAutovacuumCanceled, findAutovacuumCanceled},
	{CodeDeadNotRemovable, findDeadNotRemovable},
	{CodeVacuumLong, findVacuumLong},
	{CodeRepeatedIndexScans, findRepeatedIndexScans},
	{CodeCheckpointsByCommand, findCheckpointsByCommand},
}

func FindingCodes() []string {
	out := make([]string, 0, len(rules))
	for _, r := range rules {
		out = append(out, r.code)
	}

	return out
}

func (v vacuum) holdsDead() bool {
	return v.notRemovable >= minNotRemovable && atLeastPercent(v.notRemovable, v.remain, minNotRemovablePercent)
}

func (v vacuum) isLong() bool {
	return v.elapsed >= minLongVacuum
}

func (v vacuum) repeatsIndexScans() bool {
	return v.indexScans > 1
}

func findMaxWALSizeLow(h *hostStats, s *Settings) []Finding {
	var (
		wal, timed int
		seen       span
		intervals  []time.Duration
		prev       time.Time
	)

	for _, c := range h.checkpoints {
		if c.at.Before(h.walSizeChanged) {
			continue
		}

		switch c.cause {
		case causeWAL:
			wal++
			seen.add(c.at)

			if d := c.at.Sub(prev); !prev.IsZero() && d > 0 {
				intervals = append(intervals, d)
			}
		case causeTime:
			timed++
		case causeRequested, causeOther:
		}

		prev = c.at
	}

	if wal < minWALCheckpoints || !atLeastPercent(wal, wal+timed, minWALPercent) {
		return nil
	}

	params := map[string]any{"wal": wal, "time": timed}

	interval, ok := lowPercentile(intervals)
	if ok {
		params["interval_s"] = interval.Seconds()
	}

	if s != nil {
		params["max_wal_size_mb"] = s.MaxWALSizeMB
		params["checkpoint_timeout_s"] = s.CheckpointTimeoutS

		if gb, known := advisedGB(*s, interval); ok && known {
			params["advised_gb"] = gb
		}
	}

	return []Finding{newFinding(seen, params, nil, checkpointPrefix)}
}

// Nearest-rank.
func lowPercentile(intervals []time.Duration) (time.Duration, bool) {
	if len(intervals) == 0 {
		return 0, false
	}

	slices.Sort(intervals)

	rank := (len(intervals)*intervalPercentile + 99) / 100

	return intervals[rank-1], true
}

// A checkpoint by WAL volume starts after a constant share of max_wal_size, so
// the size is as many times too small as the interval is shorter than the timeout.
func advisedGB(s Settings, interval time.Duration) (int, bool) {
	if s.MaxWALSizeMB <= 0 || s.CheckpointTimeoutS <= 0 || interval <= 0 {
		return 0, false
	}

	current := float64(s.MaxWALSizeMB) / mbPerGB
	gb := math.Ceil(float64(s.MaxWALSizeMB) * float64(s.CheckpointTimeoutS) / interval.Seconds() / mbPerGB)

	// Not above the current value: the settings changed after the checkpoints were logged.
	if gb > maxAdvisedGB || gb <= current {
		return 0, false
	}

	return int(gb), true
}

func findAutovacuumCanceled(h *hostStats, _ *Settings) []Finding {
	var (
		total, unnamed int
		seen           span
		tables         = map[string]float64{}
	)

	for table, c := range h.canceled {
		if c.count < minCanceled {
			continue
		}

		if table == "" {
			unnamed = c.count
		} else {
			tables[table] = float64(c.count)
		}

		total += c.count
		seen.add(c.seen.first)
		seen.add(c.seen.last)
	}

	if total == 0 {
		return nil
	}

	f := newFinding(seen, map[string]any{"canceled": total, "without_table": unnamed}, tables, canceledPrefix)
	f.SearchSeverity = severityError

	return []Finding{f}
}

func findDeadNotRemovable(h *hostStats, _ *Settings) []Finding {
	type group struct {
		cutoff cutoff
		starts span
		seen   span
		tables map[string]float64
	}

	groups := map[cutoff]*group{}

	for _, v := range h.vacuums {
		if !v.holdsDead() {
			continue
		}

		g := groups[v.cutoff]
		if g == nil {
			g = &group{cutoff: v.cutoff, tables: map[string]float64{}} //nolint:exhaustruct
			groups[v.cutoff] = g
		}

		g.starts.add(v.start())
		g.seen.add(v.at)
		g.tables[v.table] = max(g.tables[v.table], float64(v.notRemovable))
	}

	held := make([]*group, 0, len(groups))

	for _, g := range groups {
		if g.starts.last.Sub(g.starts.first) >= minCutoffHeld {
			held = append(held, g)
		}
	}

	slices.SortFunc(held, func(a, b *group) int {
		return cmp.Or(
			a.starts.first.Compare(b.starts.first),
			cmp.Compare(a.cutoff.xid, b.cutoff.xid),
			cmp.Compare(a.cutoff.label, b.cutoff.label),
		)
	})

	out := make([]Finding, 0, len(held))

	for _, g := range held {
		out = append(out, newFinding(g.seen, map[string]any{
			"cutoff":    g.cutoff.xid,
			"held_from": g.starts.first,
			"held_to":   g.starts.last,
		}, g.tables, g.cutoff.label+": "+strconv.FormatUint(uint64(g.cutoff.xid), 10)))
	}

	return out
}

func findVacuumLong(h *hostStats, _ *Settings) []Finding {
	return findVacuums(h, vacuum.isLong, func(v vacuum) float64 {
		return float64(v.elapsed.Milliseconds())
	})
}

func findRepeatedIndexScans(h *hostStats, _ *Settings) []Finding {
	return findVacuums(h, vacuum.repeatsIndexScans, func(v vacuum) float64 {
		return float64(v.indexScans)
	})
}

func findVacuums(h *hostStats, match func(vacuum) bool, value func(vacuum) float64) []Finding {
	var seen span

	tables := map[string]float64{}

	for _, v := range h.vacuums {
		if match(v) {
			seen.add(v.at)
			tables[v.table] = max(tables[v.table], value(v))
		}
	}

	if len(tables) == 0 {
		return nil
	}

	return []Finding{newFinding(seen, nil, tables, searchIndexScan)}
}

func findCheckpointsByCommand(h *hostStats, _ *Settings) []Finding {
	requested := h.countCauses()[causeRequested]
	total := len(h.checkpoints)

	if requested < minRequestedCheckpoints || !atLeastPercent(requested, total, minRequestedPercent) {
		return nil
	}

	var seen span

	for _, c := range h.checkpoints {
		if c.cause == causeRequested {
			seen.add(c.at)
		}
	}

	return []Finding{newFinding(seen, map[string]any{"requested": requested, "total": total}, nil, checkpointPrefix)}
}

func newFinding(seen span, params map[string]any, tables map[string]float64, search string) Finding {
	return Finding{ //nolint:exhaustruct
		FirstSeen:      seen.first,
		LastSeen:       seen.last,
		Params:         params,
		Tables:         topTables(tables),
		TablesTotal:    len(tables),
		SearchMessage:  search,
		SearchSeverity: severityLog,
	}
}

func topTables(values map[string]float64) []TableValue {
	out := make([]TableValue, 0, len(values))
	for table, value := range values {
		out = append(out, TableValue{Table: table, Value: value})
	}

	slices.SortFunc(out, func(a, b TableValue) int {
		return cmp.Or(cmp.Compare(b.Value, a.Value), cmp.Compare(a.Table, b.Table))
	})

	return out[:min(len(out), maxTables)]
}

func atLeastPercent[T int | int64](part, whole T, percent T) bool {
	return part*100 >= whole*percent
}
