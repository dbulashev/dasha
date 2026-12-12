package autosnapshot

import (
	"context"
	"time"

	"go.uber.org/zap"

	"github.com/dbulashev/dasha/internal/telemetry"
)

const (
	retentionInterval = 24 * time.Hour
	// A failed insights truncate is retried within the day.
	insightsRetentionRetry = time.Hour
)

// maybeRunRetention drops the oldest day-triples while the total size of all
// partitioned tables exceeds cfg.RetentionBytes. Partitions younger than
// cfg.RetentionMinDays are always kept. Runs at most once per retentionInterval.
func (d *Daemon) maybeRunRetention(ctx context.Context, cfg Config) {
	if cfg.RetentionBytes <= 0 {
		return
	}

	d.mu.Lock()
	if !d.lastRetry.IsZero() && time.Since(d.lastRetry) < retentionInterval {
		d.mu.Unlock()
		return
	}
	d.lastRetry = time.Now().UTC()
	d.mu.Unlock()

	sizes, err := d.store.ComputePartitionSizes(ctx)
	if err != nil {
		d.logger.Warn("compute partition sizes failed", zap.Error(err))
		telemetry.JobFailed(ctx, telemetry.JobAutosnapshotRetention)

		return
	}

	var total int64
	for _, s := range sizes {
		total += s.TotalSize
	}

	if total <= cfg.RetentionBytes {
		telemetry.JobOK(ctx, telemetry.JobAutosnapshotRetention)

		return
	}

	cutoff := time.Now().UTC().AddDate(0, 0, -cfg.RetentionMinDays)

	var (
		droppedDays  int
		freedBytes   int64
		startingSize = total
		failed       bool
	)

	for _, s := range sizes {
		if total <= cfg.RetentionBytes {
			break
		}

		if !s.Day.Before(cutoff) {
			break
		}

		dropped, err := d.store.DropDayPartitions(ctx, s.Day)
		partitionsRetired(partitionsSnapshots, dropped)

		if err != nil {
			d.logger.Warn("drop day partitions failed",
				zap.String("day", s.Day.Format("2006-01-02")),
				zap.Error(err))

			failed = true

			continue
		}

		total -= s.TotalSize
		freedBytes += s.TotalSize
		droppedDays++
	}

	if failed {
		telemetry.JobFailed(ctx, telemetry.JobAutosnapshotRetention)
	} else {
		telemetry.JobOK(ctx, telemetry.JobAutosnapshotRetention)
	}

	if droppedDays > 0 {
		d.logger.Info("autosnapshot retention ran",
			zap.Int("dropped_day_triplets", droppedDays),
			zap.Int64("freed_bytes", freedBytes),
			zap.Int64("size_before", startingSize),
			zap.Int64("size_after", total),
			zap.Int64("retention_bytes", cfg.RetentionBytes))
	}
}

// maybeRunInsightsRetention empties the log-insights snapshots whole: a snapshot
// lives anywhere from nothing to retentionInterval. Runs at most once per
// retentionInterval, the first time on start.
func (d *Daemon) maybeRunInsightsRetention(ctx context.Context) {
	d.mu.Lock()
	if !d.lastInsightsRetention.IsZero() && time.Since(d.lastInsightsRetention) < retentionInterval {
		d.mu.Unlock()

		return
	}
	d.lastInsightsRetention = time.Now().UTC()
	d.mu.Unlock()

	err := d.store.TruncateInsightsScans(ctx)
	telemetry.JobDone(ctx, telemetry.JobInsightsRetention, err)

	if err != nil {
		d.logger.Warn("log insights retention failed", zap.Error(err))

		// Back-dated so the next tick after insightsRetentionRetry runs it again.
		d.mu.Lock()
		d.lastInsightsRetention = time.Now().UTC().Add(insightsRetentionRetry - retentionInterval)
		d.mu.Unlock()
	}
}
