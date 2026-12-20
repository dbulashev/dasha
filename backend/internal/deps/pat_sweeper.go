package deps

import (
	"context"
	"time"

	"go.uber.org/zap"

	"github.com/dbulashev/dasha/internal/storage"
	"github.com/dbulashev/dasha/internal/telemetry"
)

const (
	// An idle token stops authenticating at the cutoff anyway (ResolveAPIToken
	// checks it); the sweep only records the revocation for the audit and the UI.
	patSweepInterval = 6 * time.Hour

	patSweepTimeout = 30 * time.Second
)

// A nil storage means PAT auth is disabled. Failures are retried on the next tick.
func RunIdleTokenSweeper(ctx context.Context, st *storage.Storage, logger *zap.Logger) {
	if st == nil {
		return
	}

	sweep := func() {
		sweepCtx, cancel := context.WithTimeout(ctx, patSweepTimeout)
		defer cancel()

		// Without the migration there is no api_tokens table; do not log an error
		// on every sweep for a feature the deployment does not use.
		ready, err := st.CheckAPITokens(sweepCtx)
		if err != nil {
			telemetry.JobFailed(ctx, telemetry.JobPATSweeper)
			logger.Warn("idle token sweep failed", zap.Error(err))

			return
		}

		if !ready {
			return
		}

		revoked, err := st.RevokeIdleAPITokens(sweepCtx)
		telemetry.JobDone(ctx, telemetry.JobPATSweeper, err)

		if err != nil {
			logger.Warn("idle token sweep failed", zap.Error(err))

			return
		}

		if revoked > 0 {
			logger.Info("revoked idle personal access tokens",
				zap.Int64("count", revoked),
				zap.Int("idle_days", storage.IdleRevokeDays),
			)
		}
	}

	sweep()

	ticker := time.NewTicker(patSweepInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			sweep()
		}
	}
}
