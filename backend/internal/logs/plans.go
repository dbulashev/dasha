package logs

import (
	"context"
	"fmt"
	"time"

	"github.com/dbulashev/dasha/internal/logs/insights"
	"github.com/dbulashev/dasha/internal/logs/source"
)

const (
	defaultPlanGroups = 10
	maxPlanGroups     = 100
)

type PlansQuery struct {
	Cluster    string
	Stream     string
	From, To   time.Time
	QueryID    int64
	HasQueryID bool
	// Unlike QueryID it never reaches the store: an ID set is not a filter any
	// of them runs.
	QueryIDs []int64
	// Databases cloned from one template share the relation OIDs a statement ID
	// is built from, so the ID alone does not tell them apart.
	Database string
	Host     string
	// Limit caps the groups the answer carries; the snapshot keeps them all.
	Limit int
}

// What the store returns is filtered again here: a push-down may only narrow.
func (s *service) Plans(ctx context.Context, q PlansQuery) (ScanResult, error) {
	if !s.insights.IsEnabled() {
		return ScanResult{}, ErrDisabled
	}

	b, err := s.resolve(ctx, q.Cluster, q.Stream)
	if err != nil {
		return ScanResult{}, err
	}

	if err := validatePlansWindow(b, q); err != nil {
		return ScanResult{}, err
	}

	s.logRead(ctx, "log plans", q.Cluster, b.sourceName, q.Stream)

	res, groups, err := s.scanPlans(ctx, b, q, s.planLogging(ctx, b.cluster, q.Host))
	if err != nil {
		return ScanResult{}, err
	}

	res.ScanID = s.saveScan(Scan{ //nolint:exhaustruct
		Kind:    ScanPlans,
		Cluster: q.Cluster,
		Stream:  q.Stream,
		Host:    q.Host,
		From:    q.From,
		To:      q.To,
		Result:  res,
	}, groups)

	return res, nil
}

func validatePlansWindow(b binding, q PlansQuery) error {
	if err := validateWindow(b.cluster, q.From, q.To, q.Host); err != nil {
		return err
	}

	return validateQueryIDRole(b, q)
}

// Without query_id a scan of the whole window would only come back empty.
func validateQueryIDRole(b binding, q PlansQuery) error {
	if (q.HasQueryID || len(q.QueryIDs) > 0) && b.fields.QueryID == "" {
		return fmt.Errorf("%w: stream %q carries no query_id", ErrInvalid, q.Stream)
	}

	return nil
}

// Returns the top groups in the summary and the whole ranking for the snapshot.
// logging comes from the caller: a comparison reads two windows off one diagnosis.
func (s *service) scanPlans(
	ctx context.Context,
	b binding,
	q PlansQuery,
	logging planLogging,
) (ScanResult, []insights.PlanGroup, error) {
	params := source.StreamParams{ //nolint:exhaustruct
		Cluster: b.cluster,
		Stream:  q.Stream,
		From:    q.From,
		To:      q.To,
		Filter:  planFilter(q, logging.Levels, b.fields),
	}

	params.Filter = narrow(ctx, b.provider, params).Filter

	scanCtx, cancel := context.WithTimeout(ctx, time.Duration(s.cfg.TimeoutSeconds)*time.Second)
	defer cancel()

	fm := b.fields
	wanted := wantedPlan(q)

	// Every plan record is charged at the plan cap, not only the ones of the
	// requested statement: what makes a record large is the plan in it.
	limits := s.scanBudget(func(rec source.Record) bool {
		_, ok := insights.Detect(rec.Fields[fm.Text], "")

		return ok
	})

	var covered, plansCovered Span

	planRecords := 0
	plans := s.newPlans()

	st, scanErr := s.scan(scanCtx, b, params, limits, func(rec source.Record) bool {
		if q.Database == "" || rec.Fields[fm.Database] == q.Database {
			if pr, ok := insights.Detect(rec.Fields[fm.Text], rec.Fields[fm.QueryID]); ok {
				planRecords++

				if wanted(pr) {
					plans.Add(pr, rec.Timestamp)
				}
			}
		}

		covered.add(rec.Timestamp)

		if !plans.Exhausted() {
			plansCovered.add(rec.Timestamp)
		}

		return true
	})

	summary := plans.Summary(planContext(logging))

	reasons, err := partialReasons(st, scanErr, limits, summary.BudgetExhausted)
	if err != nil {
		return ScanResult{}, nil, err
	}

	res := ScanResult{ //nolint:exhaustruct
		Scanned:        st.Records,
		Partial:        len(reasons) > 0,
		PartialReasons: reasons,
		Covered:        covered,
		PlansCovered:   plansCovered,
		NarrowedBy:     narrowedBy(params.Filter),
		Plans:          summary,
		PlanRecords:    planRecords,
		EmptyReason:    emptyReason(st, scanErr != nil, summary),
		Configuration:  logging.Config,
	}

	ranked := summary.Groups
	res.Plans.Groups = insights.TopGroups(ranked, planGroupLimit(q.Limit))

	return res, ranked, nil
}

// The push-down may let more through, and an ID set is not pushed down at all.
func wantedPlan(q PlansQuery) func(insights.PlanRecord) bool {
	switch {
	case q.HasQueryID:
		return func(pr insights.PlanRecord) bool { return pr.HasQueryID && pr.QueryID == q.QueryID }
	case len(q.QueryIDs) > 0:
		ids := make(map[int64]struct{}, len(q.QueryIDs))
		for _, id := range q.QueryIDs {
			ids[id] = struct{}{}
		}

		return func(pr insights.PlanRecord) bool {
			if !pr.HasQueryID {
				return false
			}

			_, ok := ids[pr.QueryID]

			return ok
		}
	default:
		return func(insights.PlanRecord) bool { return true }
	}
}

// An unread level narrows nothing: a guess would answer empty on a cluster that
// logs plans at another level.
func planFilter(q PlansQuery, levels []string, fm source.FieldMap) source.Filter {
	f := source.Filter{ //nolint:exhaustruct
		Host:       q.Host,
		Words:      [][]string{searchPresets[presetPlan].Words},
		Severities: planSeverities(levels, fm),
	}

	if q.HasQueryID {
		id := q.QueryID
		f.QueryID = &id
	}

	return f
}

func planGroupLimit(limit int) int {
	if limit <= 0 {
		return defaultPlanGroups
	}

	return min(limit, maxPlanGroups)
}
