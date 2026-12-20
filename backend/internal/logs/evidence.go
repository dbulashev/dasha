package logs

import (
	"context"
	"fmt"
	"time"

	"go.uber.org/zap"

	"github.com/dbulashev/dasha/internal/logs/insights"
)

// Nothing is pushed down per statement: an ID set is not a store filter, so the
// window is read once and the IDs are matched here.
func (s *service) PlansForQueryIDs(
	ctx context.Context,
	cluster, stream, database string,
	from, to time.Time,
	ids []int64,
) (insights.PlanWindow, error) {
	if !s.insights.IsEnabled() || !s.insights.IndexAdvisorEvidence {
		return insights.PlanWindow{}, ErrDisabled
	}

	if len(ids) == 0 {
		return insights.PlanWindow{}, nil
	}

	b, err := s.resolve(ctx, cluster, stream)
	if err != nil {
		return insights.PlanWindow{}, s.logEvidenceUnavailable(cluster, stream, err)
	}

	// A statement ID does not tell cloned databases apart; plans not scoped to
	// the database are no evidence about it.
	if database == "" || b.fields.Database == "" {
		return insights.PlanWindow{}, s.logEvidenceUnavailable(cluster, stream,
			fmt.Errorf("%w: stream %q carries no database", ErrInvalid, stream))
	}

	q := PlansQuery{ //nolint:exhaustruct
		Cluster:  cluster,
		Stream:   stream,
		From:     from,
		To:       to,
		QueryIDs: ids,
		Database: database,
	}

	if err := validatePlansWindow(b, q); err != nil {
		return insights.PlanWindow{}, s.logEvidenceUnavailable(cluster, stream, err)
	}

	s.logRead(ctx, "log plan evidence", cluster, b.sourceName, stream)

	// No snapshot: the scan feeds another report, nobody comes back to it.
	res, groups, err := s.scanPlans(ctx, b, q, s.planLogging(ctx, b.cluster, q.Host))
	if err != nil {
		return insights.PlanWindow{}, s.logEvidenceUnavailable(cluster, stream, err)
	}

	if res.PlanRecords == 0 {
		s.logger.Info("index advisor plan evidence: no plans in window",
			zap.String("cluster", cluster),
			zap.String("service", stream),
			zap.String("reason", res.EmptyReason),
		)
	}

	return insights.PlanWindow{
		Groups:      groups,
		Partial:     res.Partial,
		PlanRecords: res.PlanRecords,
	}, nil
}

// The report cannot say why evidence is missing, so the reason is logged here.
// ErrDisabled never reaches it.
func (s *service) logEvidenceUnavailable(cluster, stream string, err error) error {
	s.logger.Info("index advisor plan evidence unavailable",
		zap.String("cluster", cluster),
		zap.String("service", stream),
		zap.Error(err),
	)

	return err
}
