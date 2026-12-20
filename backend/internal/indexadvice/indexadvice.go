// Package indexadvice decides whether an index is safe to drop.
//
// idx_scan is not replicated, so every host must be read and an unreachable one
// blocks a drop. idx_scan counts since the last stats reset, so the unit is
// scans per day over a known window.
package indexadvice

import (
	"fmt"
	"strings"

	"github.com/dbulashev/dasha/internal/dto"
)

type Verdict string

const (
	VerdictDropCandidate Verdict = "drop_candidate"
	VerdictUsed          Verdict = "used"
	// Scanned too rarely to tell recent use from historical.
	VerdictStaleEvidence    Verdict = "stale_evidence"
	VerdictInsufficientData Verdict = "insufficient_data"
	// A host is unreachable or nothing reported the index.
	VerdictUnknown Verdict = "unknown"
)

// MinWindowDays is a floor, not proof: a monthly report can be an index's only user.
const (
	DefaultMinWindowDays   = 7.0
	DefaultUsedScansPerDay = 0.1
)

type Thresholds struct {
	MinWindowDays   float64
	UsedScansPerDay float64
}

func (t Thresholds) withDefaults() Thresholds {
	if t.MinWindowDays <= 0 {
		t.MinWindowDays = DefaultMinWindowDays
	}

	if t.UsedScansPerDay <= 0 {
		t.UsedScansPerDay = DefaultUsedScansPerDay
	}

	return t
}

type ReasonCode string

const (
	ReasonUnreachableHosts  ReasonCode = "unreachable_hosts"
	ReasonNoEvidence        ReasonCode = "no_evidence"
	ReasonUsedOnReplicaOnly ReasonCode = "used_on_replica_only"
	ReasonUsed              ReasonCode = "used"
	ReasonWindowTooShort    ReasonCode = "window_too_short"
	ReasonFewScans          ReasonCode = "few_scans"
	ReasonNeverScanned      ReasonCode = "never_scanned"
)

type NoteCode string

const (
	// The window is only a lower bound taken from postmaster uptime.
	NoteStatsResetNever NoteCode = "stats_reset_never"
	NotePartitioned     NoteCode = "partitioned"
)

type HostRate struct {
	Instance    string  `json:"instance"`
	ScansPerDay float64 `json:"scans_per_day"`
}

// Which fields are set depends on the Reason code.
type ReasonParams struct {
	Hosts         []string   `json:"hosts,omitempty"`
	UsedOn        []HostRate `json:"used_on,omitempty"`
	WindowDays    float64    `json:"window_days,omitempty"`
	MinWindowDays float64    `json:"min_window_days,omitempty"`
	TotalScans    int64      `json:"total_scans,omitempty"`
	HostCount     int        `json:"host_count,omitempty"`
	// Not serialized: duplicates IndexReport.Partitions.
	Partitions int `json:"-"`
}

type Reason struct {
	Code   ReasonCode   `json:"code"`
	Notes  []NoteCode   `json:"notes,omitempty"`
	Params ReasonParams `json:"params"`
}

func (r Reason) Text() string {
	parts := make([]string, 0, 1+len(r.Notes))
	parts = append(parts, r.baseText())

	for _, n := range r.Notes {
		parts = append(parts, r.noteText(n))
	}

	return strings.Join(parts, " ")
}

func (r Reason) baseText() string {
	p := r.Params

	switch r.Code {
	case ReasonUnreachableHosts:
		return fmt.Sprintf(
			"cannot judge: %s unreachable. idx_scan is per-instance and is not replicated, "+
				"so an index idle on the hosts we did read may be serving reads on the one we did not.",
			strings.Join(p.Hosts, ", "))

	case ReasonNoEvidence:
		return "no host reported this index."

	case ReasonUsedOnReplicaOnly:
		return fmt.Sprintf(
			"keep: idle on the primary but used on %s. Replica scan counters are not "+
				"replicated back — dropping it would break replica reads.",
			hostRates(p.UsedOn))

	case ReasonUsed:
		return "keep: used on " + hostRates(p.UsedOn) + "."

	case ReasonWindowTooShort:
		return fmt.Sprintf(
			"the shortest statistics window is %.1f day(s), below the %.0f-day minimum — "+
				"wait until it covers a full business cycle (a monthly report can be the only user of an index).",
			p.WindowDays, p.MinWindowDays)

	case ReasonFewScans:
		return fmt.Sprintf(
			"%d scan(s) over %.0f day(s) — too few to call it used, but they may be recent: "+
				"the counter cannot say WHEN. Run pg_stat_reset() and re-check after a full business cycle.",
			p.TotalScans, p.WindowDays)

	case ReasonNeverScanned:
		return fmt.Sprintf("zero scans on all %d host(s) over %.0f day(s).", p.HostCount, p.WindowDays)

	default:
		return unknownCode("reason", string(r.Code))
	}
}

func (r Reason) noteText(n NoteCode) string {
	switch n {
	case NoteStatsResetNever:
		return "Note: pg_stat_reset() was never called, so this window is only a lower bound taken " +
			"from postmaster uptime — the counters may span much longer (they survive a clean restart), or the " +
			"statistics may have been lost on a crash. Call pg_stat_reset() to establish a window you can trust."

	case NotePartitioned:
		return fmt.Sprintf(
			"This is a partitioned index: the scans of its %d per-partition child indexes are summed here, "+
				"and a DROP must target this parent — PostgreSQL refuses to drop a child and points here instead, "+
				"which removes the index from EVERY partition. A cold partition with zero scans is partition "+
				"pruning working, not a dead index.",
			r.Params.Partitions)

	default:
		return unknownCode("note", string(n))
	}
}

// Loud instead of "" so a code without a sentence is visible in the API and UI;
// no panic, so one index does not fail the whole report.
func unknownCode(kind, code string) string {
	return fmt.Sprintf("(unknown %s code %q — this is a bug in dasha, please report it)", kind, code)
}

func hostRates(hs []HostRate) string {
	out := make([]string, 0, len(hs))
	for _, h := range hs {
		out = append(out, fmt.Sprintf("%s (%.1f scans/day)", h.Instance, h.ScansPerDay))
	}

	return strings.Join(out, ", ")
}

type HostUsage struct {
	Instance    string  `json:"instance"`
	InRecovery  bool    `json:"in_recovery"`
	IndexScans  int64   `json:"index_scans"`
	WindowDays  float64 `json:"window_days"`
	ScansPerDay float64 `json:"scans_per_day"`
	// False when stats were never reset: the window is then postmaster uptime
	// and understates the real one.
	StatsResetKnown bool `json:"stats_reset_known"`
}

type IndexReport struct {
	Schema string `json:"schema"`
	Table  string `json:"table"`
	Index  string `json:"index"`
	// For a partitioned index, Index is the parent (only it can be dropped)
	// and Partitions counts the children summed into it.
	Partitioned bool    `json:"partitioned"`
	Partitions  int     `json:"partitions,omitempty"`
	SizeBytes   int64   `json:"size_bytes"`
	Verdict     Verdict `json:"verdict"`
	// The UI localizes Reason; ReasonText is the same in English for API and MCP.
	Reason      Reason      `json:"reason"`
	ReasonText  string      `json:"reason_text"`
	PerInstance []HostUsage `json:"per_instance"`
}

// Below an hour the per-day rate is meaningless.
const minWindowFloor = 1.0 / 24.0

func scansPerDay(scans int64, windowDays float64) float64 {
	return float64(scans) / max(windowDays, minWindowFloor)
}

// For a partitioned index: the sum over its children on this host.
type hostAgg struct {
	scans      int64
	size       int64
	windowDays float64
	inRecovery bool
	statsKnown bool
}

type rootAgg struct {
	schema, table, index string
	partitioned          bool
	children             map[string]struct{}
	hosts                map[string]*hostAgg
	hostOrder            []string
}

// Children of a partitioned index are summed into the top-level parent: a cold
// partition shows zero scans by design, and only the parent can be dropped,
// which removes the index from hot partitions too.
func Report(scans dto.IndexClusterScans, th Thresholds) []IndexReport {
	th = th.withDefaults()

	type key struct{ Schema, Index string }

	order := make([]key, 0, len(scans.Samples))
	roots := make(map[key]*rootAgg, len(scans.Samples))

	for _, hs := range scans.Samples {
		s := hs.Sample
		k := key{s.RootSchema, s.RootIndex}

		r, ok := roots[k]
		if !ok {
			r = &rootAgg{
				schema:      s.RootSchema,
				table:       s.RootTable,
				index:       s.RootIndex,
				partitioned: s.IsPartitioned,
				children:    make(map[string]struct{}),
				hosts:       make(map[string]*hostAgg),
				hostOrder:   nil,
			}
			roots[k] = r
			order = append(order, k)
		}

		r.children[s.Schema+"."+s.Index] = struct{}{}

		h, ok := r.hosts[hs.Instance]
		if !ok {
			// Window and recovery state are per host: a database has one stats_reset.
			h = &hostAgg{ //nolint:exhaustruct
				windowDays: s.WindowDays,
				inRecovery: s.InRecovery,
				statsKnown: s.StatsReset != nil,
			}
			r.hosts[hs.Instance] = h
			r.hostOrder = append(r.hostOrder, hs.Instance)
		}

		h.scans += s.IndexScans
		h.size += s.SizeBytes
	}

	out := make([]IndexReport, 0, len(order))

	for _, k := range order {
		r := roots[k]

		hosts := make([]HostUsage, 0, len(r.hostOrder))

		var size int64

		for _, inst := range r.hostOrder {
			h := r.hosts[inst]

			// Size differs per host (bloat); a DROP reclaims the largest.
			size = max(size, h.size)

			hosts = append(hosts, HostUsage{
				Instance:        inst,
				InRecovery:      h.inRecovery,
				IndexScans:      h.scans,
				WindowDays:      h.windowDays,
				ScansPerDay:     scansPerDay(h.scans, h.windowDays),
				StatsResetKnown: h.statsKnown,
			})
		}

		verdict, reason := decide(hosts, scans.Unreachable, th)

		// Text() quotes the child count, so set it before rendering.
		partitions := 0

		if r.partitioned {
			partitions = len(r.children)
			reason.Params.Partitions = partitions
			reason.Notes = append(reason.Notes, NotePartitioned)
		}

		out = append(out, IndexReport{
			Schema:      r.schema,
			Table:       r.table,
			Index:       r.index,
			Partitioned: r.partitioned,
			Partitions:  partitions,
			SizeBytes:   size,
			Verdict:     verdict,
			Reason:      reason,
			ReasonText:  reason.Text(),
			PerInstance: hosts,
		})
	}

	return out
}

func decide(hosts []HostUsage, unreachable []string, th Thresholds) (Verdict, Reason) {
	if len(unreachable) > 0 {
		return VerdictUnknown, reasonOf(ReasonUnreachableHosts, ReasonParams{Hosts: unreachable}) //nolint:exhaustruct
	}

	if len(hosts) == 0 {
		return VerdictUnknown, reasonOf(ReasonNoEvidence, ReasonParams{}) //nolint:exhaustruct
	}

	var (
		usedOn      []HostRate
		usedOnPrim  bool
		totalScans  int64
		windowGuess bool // stats_reset is NULL on some host
		minWindow   = hosts[0].WindowDays
	)

	for _, h := range hosts {
		totalScans += h.IndexScans
		minWindow = min(minWindow, h.WindowDays)

		if !h.StatsResetKnown {
			windowGuess = true
		}

		if h.ScansPerDay > th.UsedScansPerDay {
			usedOn = append(usedOn, HostRate{Instance: h.Instance, ScansPerDay: h.ScansPerDay})

			if !h.InRecovery {
				usedOnPrim = true
			}
		}
	}

	// stats_reset is NULL until pg_stat_reset(), which is the common case; uptime is
	// only a lower bound since counters survive a clean restart. "used" needs no note.
	withWindowNote := func(r Reason) Reason {
		if windowGuess {
			r.Notes = append(r.Notes, NoteStatsResetNever)
		}

		return r
	}

	switch {
	case len(usedOn) > 0 && !usedOnPrim:
		return VerdictUsed, reasonOf(ReasonUsedOnReplicaOnly, ReasonParams{UsedOn: usedOn}) //nolint:exhaustruct

	case len(usedOn) > 0:
		return VerdictUsed, reasonOf(ReasonUsed, ReasonParams{UsedOn: usedOn}) //nolint:exhaustruct

	case minWindow < th.MinWindowDays:
		return VerdictInsufficientData, withWindowNote(reasonOf(ReasonWindowTooShort, ReasonParams{ //nolint:exhaustruct
			WindowDays: minWindow, MinWindowDays: th.MinWindowDays,
		}))

	case totalScans > 0:
		return VerdictStaleEvidence, reasonOf(ReasonFewScans, ReasonParams{ //nolint:exhaustruct
			TotalScans: totalScans, WindowDays: minWindow,
		})

	default:
		return VerdictDropCandidate, withWindowNote(reasonOf(ReasonNeverScanned, ReasonParams{ //nolint:exhaustruct
			HostCount: len(hosts), WindowDays: minWindow,
		}))
	}
}

func reasonOf(code ReasonCode, p ReasonParams) Reason {
	return Reason{Code: code, Notes: nil, Params: p}
}
