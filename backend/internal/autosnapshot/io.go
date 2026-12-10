package autosnapshot

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"go.uber.org/zap"

	"github.com/dbulashev/dasha/internal/config"
	"github.com/dbulashev/dasha/internal/pkg/cronsched"
	"github.com/dbulashev/dasha/internal/statio"
	"github.com/dbulashev/dasha/internal/statlock"
	"github.com/dbulashev/dasha/internal/telemetry"
)

// processIOSnapshots runs one pg_stat_io sweep: every cluster×host whose cron
// schedule has fired since its last capture gets a fresh raw cumulative slice,
// and a pg_stat_lock one beside it. Both follow the pg_stat_io schedule.
// Runs on the leader inside the daemon loop.
//
// Unlike hot-objects there is no anchor to seed: the previous snapshot is the
// baseline, so the very first capture is already a full point of the series —
// it simply has nothing before it to measure against.
func (d *Daemon) processIOSnapshots(ctx context.Context, cfg Config) {
	if !cfg.IOEnabled {
		return
	}

	sched, err := cronsched.Parse(cfg.IOSchedule)
	if err != nil {
		d.logger.Warn("io: invalid schedule, falling back to daily",
			zap.String("schedule", cfg.IOSchedule), zap.Error(err))

		sched = nil
	}

	last, err := d.store.LastIOSnapshotAt(ctx)
	if err != nil {
		d.logger.Warn("io: load last snapshot times failed", zap.Error(err))
		tickFailed(ctx)

		return
	}

	cls, err := d.clusters.Get(ctx)
	if err != nil {
		d.logger.Warn("io: get clusters failed", zap.Error(err))
		tickFailed(ctx)

		return
	}

	now := d.nowUTC()

	for _, cl := range cls {
		for _, h := range cl.Hosts {
			host := string(h)
			key := string(cl.Name) + "/" + host

			if !d.dueForCapture(d.lastIOAttempt, sched, last, key, now) {
				continue
			}

			if d.takeIOSnapshotSafe(ctx, cl, host) {
				d.takeLockSnapshotSafe(ctx, cl, host)
			}
		}
	}
}

// takeIOSnapshotSafe bounds one capture with the per-host budget and recovers
// panics, mirroring processClusterSafe. It reports false only when the host
// could not be reached, so the pg_stat_lock capture does not wait out a second
// timeout on it.
func (d *Daemon) takeIOSnapshotSafe(ctx context.Context, cl config.Cluster, host string) (reachable bool) {
	reachable = true

	defer func() {
		if r := recover(); r != nil {
			d.logger.Error("io: recovered panic taking snapshot",
				zap.String("cluster", string(cl.Name)),
				zap.String("host", host),
				zap.Any("panic", r),
				zap.Stack("stack"))
			snapshotFailed(string(cl.Name), snapshotIO)
		}
	}()

	cctx, cancel := context.WithTimeout(ctx, clusterTickBudgetPerHost)
	defer cancel()

	return d.takeIOSnapshot(cctx, string(cl.Name), host)
}

func (d *Daemon) takeIOSnapshot(ctx context.Context, clusterName, host string) (reachable bool) {
	snap, err := d.repo.GetIOSample(ctx, clusterName, host)

	// A host older than PG 16 has no pg_stat_io: a deployment fact, not a
	// failure, so it stays out of the warning stream every tick.
	if errors.Is(err, statio.ErrUnsupportedVersion) {
		d.logger.Debug("io: host has no pg_stat_io, skipping",
			zap.String("cluster", clusterName), zap.String("host", host))

		return true
	}

	if err != nil {
		// Series are per host, so an unreachable host costs only its own
		// interval — the neighbours keep theirs.
		d.logger.Warn("io: sample failed",
			zap.String("cluster", clusterName), zap.String("host", host), zap.Error(err))
		snapshotFailed(clusterName, snapshotIO)

		return !hostUnreachable(ctx, err)
	}

	if err := d.store.InsertIOSnapshot(ctx, clusterName, host, *snap); err != nil {
		d.logger.Warn("io: store snapshot failed",
			zap.String("cluster", clusterName), zap.String("host", host), zap.Error(err))
		snapshotFailed(clusterName, snapshotIO)

		return true
	}

	snapshotStored(snapshotIO)

	d.logger.Debug("io: snapshot stored",
		zap.String("cluster", clusterName),
		zap.String("host", host),
		zap.Int("rows", len(snap.Rows)))

	return true
}

// hostUnreachable tells a failed connection or a spent host budget from a
// failed query on a live host. A child deadline alone (a busy pool, a slow
// query) does not count: a dead host fails the shorter connect timeout first.
func hostUnreachable(ctx context.Context, err error) bool {
	var connErr *pgconn.ConnectError

	return errors.As(err, &connErr) || ctx.Err() != nil
}

// takeLockSnapshotSafe has its own budget and recover, so a pg_stat_lock
// failure never costs the pg_stat_io capture of the same tick, nor the reverse
// unless the host is down altogether.
func (d *Daemon) takeLockSnapshotSafe(ctx context.Context, cl config.Cluster, host string) {
	defer func() {
		if r := recover(); r != nil {
			d.logger.Error("locks stat: recovered panic taking snapshot",
				zap.String("cluster", string(cl.Name)),
				zap.String("host", host),
				zap.Any("panic", r),
				zap.Stack("stack"))
			snapshotFailed(string(cl.Name), snapshotLocks)
		}
	}()

	cctx, cancel := context.WithTimeout(ctx, clusterTickBudgetPerHost)
	defer cancel()

	d.takeLockSnapshot(cctx, string(cl.Name), host)
}

func (d *Daemon) takeLockSnapshot(ctx context.Context, clusterName, host string) {
	snap, err := d.repo.GetLockSample(ctx, clusterName, host)

	if errors.Is(err, statlock.ErrUnsupportedVersion) {
		d.logger.Debug("locks stat: host has no pg_stat_lock, skipping",
			zap.String("cluster", clusterName), zap.String("host", host))

		return
	}

	if err != nil {
		d.logger.Warn("locks stat: sample failed",
			zap.String("cluster", clusterName), zap.String("host", host), zap.Error(err))
		snapshotFailed(clusterName, snapshotLocks)

		return
	}

	if err := d.store.InsertLockSnapshot(ctx, clusterName, host, *snap); err != nil {
		d.logger.Warn("locks stat: store snapshot failed",
			zap.String("cluster", clusterName), zap.String("host", host), zap.Error(err))
		snapshotFailed(clusterName, snapshotLocks)

		return
	}

	snapshotStored(snapshotLocks)

	d.logger.Debug("locks stat: snapshot stored",
		zap.String("cluster", clusterName),
		zap.String("host", host),
		zap.Int("rows", len(snap.Rows)))
}

// maybeRunIORetention drops pg_stat_io and pg_stat_lock partitions older than
// cfg.IORetentionDays. Age-based and independent from both the size-based pgss
// retention and the hot-objects one; runs at most once per retentionInterval.
func (d *Daemon) maybeRunIORetention(ctx context.Context, cfg Config) {
	if cfg.IORetentionDays <= 0 {
		return
	}

	d.mu.Lock()
	if !d.lastIORetention.IsZero() && time.Since(d.lastIORetention) < retentionInterval {
		d.mu.Unlock()

		return
	}
	d.lastIORetention = time.Now().UTC()
	d.mu.Unlock()

	cutoff := time.Now().UTC().AddDate(0, 0, -cfg.IORetentionDays)

	dropped, err := d.store.DropIOPartitionsBefore(ctx, cutoff)
	partitionsRetired(partitionsIO, dropped)
	telemetry.JobDone(ctx, telemetry.JobIORetention, err)

	if err != nil {
		d.logger.Warn("io: retention failed", zap.Error(err))
	}
}
