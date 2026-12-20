package indexadvisor

import (
	"time"

	"github.com/dbulashev/dasha/internal/explain"
	"github.com/dbulashev/dasha/internal/logs/insights"
)

const seqScanNode = "Seq Scan"

// NotSearched is about Dasha, not the database: merging it into NotFound would
// turn a missing log source into an argument against the index.
type EvidenceState string

const (
	EvidenceNotSearched EvidenceState = "not_searched"
	EvidenceNotFound    EvidenceState = "not_found"
	EvidenceFound       EvidenceState = "found"
)

// Times and rows are from the slowest sampled plan per shape, never multiplied by
// how often the shape ran.
type Evidence struct {
	State        EvidenceState
	Plans        int
	SeqScanNodes int
	ActualTimeMs float64
	RowsRemoved  float64
	From, To     time.Time
	// The window was read only in part: every count is a lower bound.
	Partial bool
}

// Matched by queryid, not by aliases or column names in node conditions.
func AttachEvidence(rep *Report, w insights.PlanWindow, from, to time.Time) {
	// A window with no plans says nothing (auto_explain may not be writing): candidates
	// keep not_searched instead of turning silence into not_found.
	if len(w.Groups) == 0 && w.PlanRecords == 0 {
		return
	}

	byID := groupsByQueryID(w.Groups)
	ambiguous := ambiguousTables(rep.Candidates)

	for i := range rep.Candidates {
		c := &rep.Candidates[i]
		groups := matchGroups(byID, c)

		c.Evidence = evidenceOf(c, groups, ambiguous, w.Partial, from, to)

		if warn, ok := staleStatistics(c, groups, ambiguous); ok {
			c.Warnings = append(c.Warnings, warn)
		}
	}
}

// Table names held in more than one schema. A plan logged without VERBOSE has no
// schema; crediting such a node to every candidate would invent evidence.
func ambiguousTables(candidates []Candidate) map[string]bool {
	schema := make(map[string]string, len(candidates))
	out := map[string]bool{}

	for i := range candidates {
		c := &candidates[i]

		if s, ok := schema[c.Table]; ok {
			if s != c.Schema {
				out[c.Table] = true
			}

			continue
		}

		schema[c.Table] = c.Schema
	}

	return out
}

func groupsByQueryID(groups []insights.PlanGroup) map[int64][]insights.PlanGroup {
	out := make(map[int64][]insights.PlanGroup, len(groups))

	for _, g := range groups {
		if !g.HasQueryID {
			continue
		}

		out[g.QueryID] = append(out[g.QueryID], g)
	}

	return out
}

// Ord is unique within a scan, so a shape reached through two covered statements
// is counted once.
func matchGroups(byID map[int64][]insights.PlanGroup, c *Candidate) []insights.PlanGroup {
	var out []insights.PlanGroup

	seen := map[int]bool{}

	for _, q := range c.Covered {
		for _, id := range q.QueryIDs {
			for _, g := range byID[id] {
				if seen[g.Ord] {
					continue
				}

				seen[g.Ord] = true

				out = append(out, g)
			}
		}
	}

	return out
}

func evidenceOf(
	c *Candidate,
	groups []insights.PlanGroup,
	ambiguous map[string]bool,
	partial bool,
	from, to time.Time,
) Evidence {
	ev := Evidence{ //nolint:exhaustruct
		State:   EvidenceNotFound,
		From:    from,
		To:      to,
		Partial: partial,
	}

	undecided := false

	for i := range groups {
		g := &groups[i]

		scans := seqScansOn(&g.Sample, c.Schema, c.Table, ambiguous)
		undecided = undecided || scans.undecided

		if scans.nodes == 0 {
			continue
		}

		ev.Plans += g.Count
		ev.SeqScanNodes += scans.nodes
		ev.ActualTimeMs += scans.timeMs
		ev.RowsRemoved += scans.rowsRemoved
	}

	switch {
	case ev.Plans > 0:
		ev.State = EvidenceFound
	case partial || undecided:
		// not_found claims every plan was read and none matched; a partial window or a
		// name held in two schemas does not support that.
		ev.State = EvidenceNotSearched
	}

	return ev
}

type seqScans struct {
	nodes       int
	timeMs      float64
	rowsRemoved float64
	// A scan of a bare table name that the report holds in two schemas: the scan is
	// real, whose it is unknown.
	undecided bool
}

// A node logged without ANALYZE still counts: the scan happened, only its cost is
// unknown (auto_explain.log_analyze = off).
func seqScansOn(p *explain.Plan, schema, table string, ambiguous map[string]bool) seqScans {
	var out seqScans

	p.Walk(func(_ []int, n *explain.Node) bool {
		if n.Type != seqScanNode || n.Relation != table {
			return true
		}

		if !relationIs(n, schema, table, ambiguous) {
			out.undecided = out.undecided || n.Schema == ""

			return true
		}

		out.nodes++

		if n.Actual == nil {
			return true
		}

		out.timeMs += n.Actual.TotalTime * n.Actual.Loops

		if n.RowsRemovedByFilter != nil {
			out.rowsRemoved += *n.RowsRemovedByFilter * n.Actual.Loops
		}

		return true
	})

	return out
}

// Without VERBOSE a plan has no schema and the bare name matches, unless the report
// holds that name in several schemas.
func relationIs(n *explain.Node, schema, table string, ambiguous map[string]bool) bool {
	if n.Relation != table {
		return false
	}

	if n.Schema == "" {
		return !ambiguous[table]
	}

	return n.Schema == schema
}

// Key order and predicate came from pg_stats; a planner that already misestimates
// the candidate's own table reads the same wrong numbers.
func staleStatistics(
	c *Candidate, groups []insights.PlanGroup, ambiguous map[string]bool,
) (Warning, bool) {
	var worst, planRows, actualRows float64

	for i := range groups {
		g := &groups[i]

		for _, f := range g.Findings {
			if f.Code != explain.RuleRowMisestimate {
				continue
			}

			n := g.Sample.NodeAt(f.Path)
			if n == nil || !relationIs(n, c.Schema, c.Table, ambiguous) {
				continue
			}

			if ratio := floatParam(f.Params, explain.ParamRatio); ratio > worst {
				worst = ratio
				planRows = floatParam(f.Params, explain.ParamPlanRows)
				actualRows = floatParam(f.Params, explain.ParamActualRows)
			}
		}
	}

	if worst == 0 {
		return Warning{}, false
	}

	return Warning{
		Code:  WarnStaleStatistics,
		Names: nil,
		Params: map[string]float64{
			ParamRatio:      worst,
			ParamPlanRows:   planRows,
			ParamActualRows: actualRows,
		},
	}, true
}

func floatParam(params map[string]any, key string) float64 {
	v, _ := params[key].(float64)

	return v
}
