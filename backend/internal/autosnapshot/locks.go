package autosnapshot

import (
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/dbulashev/dasha/internal/dto"
	"github.com/dbulashev/dasha/internal/pkg/sanitize"
)

// Bounds the jsonb size; the longest waits are kept.
const maxLockRows = 100

// Probe settings can reach 20 × 5s; this keeps them from stalling the tick loop or a manual snapshot.
const maxCaptureDuration = 15 * time.Second

type BackgroundPeak struct {
	BlockedCount int       `json:"blocked_count"`
	At           time.Time `json:"at"`
}

// Persisted as snapshots.locks_data (jsonb).
type LockCapture struct {
	Captured       bool               `json:"captured"`
	Probes         int                `json:"probes,omitempty"`
	ProbeInterval  string             `json:"probe_interval,omitempty"`
	HarshestAt     *time.Time         `json:"harshest_at,omitempty"`
	BlockedCount   int                `json:"blocked_count"`
	MaxWaitMs      float64            `json:"max_wait_ms,omitempty"`
	BackgroundPeak *BackgroundPeak    `json:"background_peak,omitempty"`
	Rows           []dto.QueryBlocked `json:"rows,omitempty"`
	Error          string             `json:"error,omitempty"`
}

type blockedProber interface {
	GetQueriesBlocked(ctx context.Context, clusterName, instanceName, databaseName, scope string) ([]dto.QueryBlocked, error)
}

// Best-effort: if every probe fails, Captured=false instead of an error.
// Callers pass dto.ScopeInstance: activity is measured across the host, so
// contention in any of its databases belongs in the result.
func CaptureLocks(
	ctx context.Context,
	repo blockedProber,
	cluster, instance, database, scope string,
	probeCount int,
	interval time.Duration,
) LockCapture {
	if probeCount < 1 {
		probeCount = 1
	}

	budget := min(time.Duration(probeCount)*interval+5*time.Second, maxCaptureDuration)

	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()

	var (
		best      []dto.QueryBlocked
		bestCount int
		bestWait  float64
		haveBest  bool
		lastErr   error
	)

	for i := range probeCount {
		if i > 0 && !sleep(ctx, interval) {
			lastErr = ctx.Err()

			break
		}

		rows, err := repo.GetQueriesBlocked(ctx, cluster, instance, database, scope)
		if err != nil {
			lastErr = err

			continue
		}

		count, wait := scoreBlocked(rows)
		if !haveBest || harsher(count, wait, bestCount, bestWait) {
			best, bestCount, bestWait, haveBest = rows, count, wait, true
		}
	}

	if !haveBest {
		c := LockCapture{Captured: false, Probes: probeCount, ProbeInterval: interval.String()} //nolint:exhaustruct
		if lastErr != nil {
			c.Error = lastErr.Error()
		}

		return c
	}

	slices.SortFunc(best, func(a, b dto.QueryBlocked) int {
		return cmp.Compare(derefF(b.BlockedDurationMs), derefF(a.BlockedDurationMs))
	})

	if len(best) > maxLockRows {
		best = best[:maxLockRows]
	}

	// Same masking as the live blocked endpoint.
	for i := range best {
		best[i].BlockedQuery = sanitize.SQL(best[i].BlockedQuery)
		best[i].CurrentOrRecentQueryInBlockingProcess = sanitize.SQL(best[i].CurrentOrRecentQueryInBlockingProcess)
	}

	now := time.Now().UTC()

	return LockCapture{ //nolint:exhaustruct
		Captured:      true,
		Probes:        probeCount,
		ProbeInterval: interval.String(),
		HarshestAt:    &now,
		BlockedCount:  bestCount,
		MaxWaitMs:     bestWait,
		Rows:          best,
	}
}

// Returns distinct blocked sessions and the max wait in ms.
func scoreBlocked(rows []dto.QueryBlocked) (int, float64) {
	seen := map[int32]struct{}{}

	var maxWait float64

	for _, r := range rows {
		seen[r.BlockedPid] = struct{}{}
		if r.BlockedDurationMs != nil && *r.BlockedDurationMs > maxWait {
			maxWait = *r.BlockedDurationMs
		}
	}

	return len(seen), maxWait
}

func harsher(count int, wait float64, bCount int, bWait float64) bool {
	if count != bCount {
		return count > bCount
	}

	return wait > bWait
}

func sleep(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}

	t := time.NewTimer(d)
	defer t.Stop()

	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func derefF(p *float64) float64 {
	if p == nil {
		return 0
	}

	return *p
}
