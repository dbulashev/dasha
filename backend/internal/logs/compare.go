package logs

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/dbulashev/dasha/internal/logs/insights"
	"github.com/dbulashev/dasha/internal/pkg/shortcut"
)

// ScanID replaces the current window: the stored scan is not read again.
type CompareQuery struct {
	PlansQuery
	BaseFrom, BaseTo time.Time
	ScanID           uuid.UUID
}

type ComparedWindow struct {
	From, To time.Time
	Result   ScanResult
}

// Baseline and OnlyInCurrent are nil when the current window found no plan.
// Partial means either window was cut short.
type CompareResult struct {
	Current       ComparedWindow
	Baseline      *ComparedWindow
	Partial       bool
	Regressions   []insights.Regression
	OnlyInCurrent *insights.CurrentOnly
}

type currentSide struct {
	window       ComparedWindow
	rows         []insights.GroupRow
	host         string
	logging      planLogging
	indexesKnown bool
}

func (s *service) Compare(ctx context.Context, q CompareQuery) (CompareResult, error) {
	if !s.insights.IsEnabled() {
		return CompareResult{}, ErrDisabled
	}

	b, err := s.resolve(ctx, q.Cluster, q.Stream)
	if err != nil {
		return CompareResult{}, err
	}

	if err := validateCompare(b, q); err != nil {
		return CompareResult{}, err
	}

	s.logRead(ctx, "log plan compare", q.Cluster, b.sourceName, q.Stream)

	// Both reads share one window's budget: the server closes a connection that
	// outlives it.
	ctx, cancel := withBudget(ctx, s.readBudget())
	defer cancel()

	cur, err := s.currentWindow(ctx, b, q)
	if err != nil {
		return CompareResult{}, err
	}

	res := CompareResult{
		Current:       cur.window,
		Baseline:      nil,
		Partial:       cur.window.Result.Partial,
		Regressions:   nil,
		OnlyInCurrent: nil,
	}

	if len(cur.rows) == 0 {
		return res, nil
	}

	base := q.PlansQuery
	base.From, base.To = q.BaseFrom, q.BaseTo
	// A scan holds the plans of the host it read; a baseline of the whole
	// cluster would carry shapes and indexes that host never saw.
	base.Host = cur.host

	summary, groups, err := s.scanWindow(ctx, b, base, cur.logging)
	if err != nil {
		return CompareResult{}, err
	}

	summary.ScanID = s.saveScan(Scan{ //nolint:exhaustruct
		Kind:    ScanCompare,
		Cluster: q.Cluster,
		Stream:  q.Stream,
		Host:    base.Host,
		From:    base.From,
		To:      base.To,
		Result:  summary,
	}, groups)

	res.Baseline = &ComparedWindow{From: base.From, To: base.To, Result: withoutGroups(summary)}
	res.Partial = cur.window.Result.Partial || summary.Partial

	current, baseline := side(cur.window, cur.rows), side(*res.Baseline, groupRows(groups))

	res.Regressions = pageOfRegressions(
		insights.Compare(current, baseline, cur.indexesKnown),
		planGroupLimit(q.Limit))
	res.OnlyInCurrent = shortcut.Ptr(insights.OnlyInCurrent(current, baseline))

	return res, nil
}

func side(w ComparedWindow, rows []insights.GroupRow) insights.Side {
	return insights.Side{Rows: rows, Length: w.To.Sub(w.From), Partial: w.Result.Partial}
}

func validateCompare(b binding, q CompareQuery) error {
	if err := validateWindow(b.cluster, q.BaseFrom, q.BaseTo, q.Host); err != nil {
		return err
	}

	if err := validateQueryIDRole(b, q.PlansQuery); err != nil {
		return err
	}

	if q.ScanID == uuid.Nil {
		return validateWindow(b.cluster, q.From, q.To, q.Host)
	}

	// The stored scan carries its own window.
	if !q.From.IsZero() || !q.To.IsZero() {
		return fmt.Errorf("%w: 'from' and 'to' cannot be combined with scan_id", ErrInvalid)
	}

	return nil
}

func (s *service) readBudget() time.Duration {
	return time.Duration(s.cfg.TimeoutSeconds) * time.Second
}

func withBudget(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if d <= 0 {
		return ctx, func() {}
	}

	return context.WithTimeout(ctx, d)
}

// Half the budget, so the baseline keeps a share whatever the current window
// spends.
func (s *service) scanWindow(
	ctx context.Context,
	b binding,
	q PlansQuery,
	logging planLogging,
) (ScanResult, []insights.PlanGroup, error) {
	ctx, cancel := withBudget(ctx, s.readBudget()/2)
	defer cancel()

	return s.scanPlans(ctx, b, q, logging)
}

func (s *service) currentWindow(ctx context.Context, b binding, q CompareQuery) (currentSide, error) {
	if q.ScanID != uuid.Nil {
		return s.storedWindow(ctx, b, q)
	}

	logging := s.planLogging(ctx, b.cluster, q.Host)

	res, groups, err := s.scanWindow(ctx, b, q.PlansQuery, logging)
	if err != nil {
		return currentSide{}, err
	}

	res.ScanID = s.saveScan(Scan{ //nolint:exhaustruct
		Kind:    ScanCompare,
		Cluster: q.Cluster,
		Stream:  q.Stream,
		Host:    q.Host,
		From:    q.From,
		To:      q.To,
		Result:  res,
	}, groups)

	return currentSide{
		window:       ComparedWindow{From: q.From, To: q.To, Result: withoutGroups(res)},
		rows:         groupRows(groups),
		host:         q.Host,
		logging:      logging,
		indexesKnown: true,
	}, nil
}

func (s *service) storedWindow(ctx context.Context, b binding, q CompareQuery) (currentSide, error) {
	store, err := s.snapshotStore()
	if err != nil {
		return currentSide{}, err
	}

	if err := s.awaitSnapshot(ctx, q.ScanID); err != nil {
		return currentSide{}, err
	}

	// No groups in the summary: all of them are read below.
	scan, err := store.GetInsightsScan(ctx, q.ScanID, 0)
	if err != nil {
		return currentSide{}, err
	}

	if err := scanCovers(q, scan); err != nil {
		return currentSide{}, err
	}

	rows, err := store.AllInsightsGroups(ctx, q.ScanID)
	if err != nil {
		return currentSide{}, err
	}

	return currentSide{
		window:       ComparedWindow{From: scan.From, To: scan.To, Result: scan.Result},
		rows:         ofStatement(rows, q.PlansQuery),
		host:         scan.Host,
		logging:      s.planLogging(ctx, b.cluster, scan.Host),
		indexesKnown: recordsIndexes(rows),
	}, nil
}

// A nil list knows no indexes, an empty one is a plan that read none; neither is
// an index the window lost.
func recordsIndexes(rows []insights.GroupRow) bool {
	return slices.ContainsFunc(rows, func(r insights.GroupRow) bool { return r.Indexes != nil })
}

func scanCovers(q CompareQuery, scan Scan) error {
	if scan.Cluster != q.Cluster || scan.Stream != q.Stream {
		return fmt.Errorf("%w: scan %s read %s/%s", ErrInvalid, q.ScanID, scan.Cluster, scan.Stream)
	}

	if q.Host != "" && q.Host != scan.Host {
		return fmt.Errorf("%w: scan %s covers host %q", ErrInvalid, q.ScanID, scan.Host)
	}

	return nil
}

// The stored scan may have read every statement of the window.
func ofStatement(rows []insights.GroupRow, q PlansQuery) []insights.GroupRow {
	if !q.HasQueryID {
		return rows
	}

	kept := make([]insights.GroupRow, 0, len(rows))

	for _, r := range rows {
		if r.HasQueryID && r.QueryID == q.QueryID {
			kept = append(kept, r)
		}
	}

	return kept
}

// The trees stay in the snapshot: in two summaries they would double the answer.
func withoutGroups(res ScanResult) ScanResult {
	res.Plans.Groups = nil

	return res
}

func groupRows(groups []insights.PlanGroup) []insights.GroupRow {
	rows := make([]insights.GroupRow, 0, len(groups))
	for _, g := range groups {
		rows = append(rows, g.Row())
	}

	return rows
}

func pageOfRegressions(rs []insights.Regression, limit int) []insights.Regression {
	if len(rs) > limit {
		return rs[:limit]
	}

	return rs
}
