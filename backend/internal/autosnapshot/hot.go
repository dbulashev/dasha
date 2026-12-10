package autosnapshot

import (
	"context"
	"time"

	"go.uber.org/zap"

	"github.com/dbulashev/dasha/internal/config"
	"github.com/dbulashev/dasha/internal/hotobjects"
	"github.com/dbulashev/dasha/internal/pkg/cronsched"
	"github.com/dbulashev/dasha/internal/telemetry"
)

// processHotSnapshots runs one hot-objects sweep: every cluster×database whose
// cron schedule has fired since its last capture gets a fresh delta snapshot.
// Runs on the leader inside the daemon loop.
func (d *Daemon) processHotSnapshots(ctx context.Context, cfg Config) {
	if !cfg.HotEnabled {
		return
	}

	// A 5-field cron covers both shapes users need: a fixed time of day
	// ("0 3 * * *") and a frequency ("*/30 * * * *"). An unparsable value
	// falls back to daily rather than silently disabling the capture.
	sched, err := cronsched.Parse(cfg.HotSchedule)
	if err != nil {
		d.logger.Warn("hot: invalid schedule, falling back to daily",
			zap.String("schedule", cfg.HotSchedule), zap.Error(err))

		sched = nil
	}

	last, err := d.store.LastHotSnapshotAt(ctx)
	if err != nil {
		d.logger.Warn("hot: load last snapshot times failed", zap.Error(err))
		tickFailed(ctx)

		return
	}

	cls, err := d.clusters.Get(ctx)
	if err != nil {
		d.logger.Warn("hot: get clusters failed", zap.Error(err))
		tickFailed(ctx)

		return
	}

	now := time.Now().UTC()

	for _, cl := range cls {
		for _, db := range cl.Databases {
			key := string(cl.Name) + "/" + string(db)

			if !d.dueForCapture(d.lastHotAttempt, sched, last, key, now) {
				continue
			}

			d.takeHotSnapshotSafe(ctx, cfg, cl, string(db))
		}
	}
}

// takeHotSnapshotSafe bounds one capture with the per-host budget and recovers
// panics, mirroring processClusterSafe.
func (d *Daemon) takeHotSnapshotSafe(ctx context.Context, cfg Config, cl config.Cluster, database string) {
	defer func() {
		if r := recover(); r != nil {
			d.logger.Error("hot: recovered panic taking snapshot",
				zap.String("cluster", string(cl.Name)),
				zap.String("database", database),
				zap.Any("panic", r),
				zap.Stack("stack"))
			snapshotFailed(string(cl.Name), snapshotHot)
		}
	}()

	hosts := max(len(cl.Hosts), 1)

	cctx, cancel := context.WithTimeout(ctx, time.Duration(hosts)*clusterTickBudgetPerHost)
	defer cancel()

	d.takeHotSnapshot(cctx, cfg, cl, database)
}

func (d *Daemon) takeHotSnapshot(ctx context.Context, cfg Config, cl config.Cluster, database string) {
	clusterName := string(cl.Name)
	capturedAt := time.Now().UTC()

	var (
		inputs  []hotobjects.BuildInput
		missing []string
	)

	for _, h := range cl.Hosts {
		host := string(h)

		tables, reset, inRecovery, err := d.repo.GetHotSampleTables(ctx, clusterName, host, database, nil, nil)
		if err != nil {
			d.logger.Warn("hot: sample tables failed",
				zap.String("cluster", clusterName), zap.String("host", host), zap.Error(err))
			missing = append(missing, host)

			continue
		}

		indexes, _, _, err := d.repo.GetHotSampleIndexes(ctx, clusterName, host, database, nil, nil)
		if err != nil {
			d.logger.Warn("hot: sample indexes failed",
				zap.String("cluster", clusterName), zap.String("host", host), zap.Error(err))
			missing = append(missing, host)

			continue
		}

		anchors, err := d.store.GetHotAnchors(ctx, clusterName, host, database)
		if err != nil {
			// Without the baseline the host cannot contribute deltas, and
			// overwriting its anchors would silently shorten the next window —
			// treat it as missing and leave the anchors alone.
			d.logger.Warn("hot: read anchors failed",
				zap.String("cluster", clusterName), zap.String("host", host), zap.Error(err))
			missing = append(missing, host)

			continue
		}

		inputs = append(inputs, hotobjects.BuildInput{
			Sample: hotobjects.HostSample{
				Instance:   host,
				CapturedAt: capturedAt,
				StatsReset: reset,
				InRecovery: inRecovery,
				Rows:       append(tables, indexes...),
			},
			Anchors: anchors,
		})
	}

	if len(inputs) == 0 {
		d.logger.Warn("hot: no host sampled, skipping snapshot",
			zap.String("cluster", clusterName), zap.String("database", database))
		snapshotFailed(clusterName, snapshotHot)

		return
	}

	if !d.attachPrevWindows(ctx, cfg, clusterName, database, capturedAt, inputs) {
		snapshotFailed(clusterName, snapshotHot)

		return
	}

	snap := hotobjects.BuildSnapshot(clusterName, database, capturedAt, inputs, missing, cfg.HotTopN)

	// The snapshot and every host's anchor advance commit together: on failure
	// nothing is stored and the next tick retries from the same baseline, so no
	// interval is lost or (via a stored snapshot with stale anchors) counted twice.
	anchors := make(map[string][]hotobjects.AnchorRow, len(inputs))
	for _, in := range inputs {
		anchors[in.Sample.Instance] = hotobjects.AdvanceQuiet(in, capturedAt)
	}

	if _, err := d.store.InsertHotSnapshotWithAnchors(ctx, snap, anchors); err != nil {
		d.logger.Warn("hot: store snapshot failed",
			zap.String("cluster", clusterName), zap.String("database", database), zap.Error(err))
		snapshotFailed(clusterName, snapshotHot)

		return
	}

	snapshotStored(snapshotHot)

	d.logger.Info("hot: snapshot stored",
		zap.String("cluster", clusterName),
		zap.String("database", database),
		zap.Int("hosts", len(inputs)),
		zap.Int("hosts_missing", len(missing)),
		zap.Int("top_entries", len(snap.Top)))
}

// attachPrevWindows fills each input's PrevWindow. A failed read skips the
// capture: building without it would restart every host's observation count.
func (d *Daemon) attachPrevWindows(
	ctx context.Context,
	cfg Config,
	clusterName, database string,
	capturedAt time.Time,
	inputs []hotobjects.BuildInput,
) bool {
	instances := make([]string, 0, len(inputs))
	for _, in := range inputs {
		instances = append(instances, in.Sample.Instance)
	}

	since := capturedAt.AddDate(0, 0, -cfg.HotRetentionDays)

	prev, err := d.store.GetLatestHotWindows(ctx, clusterName, database, instances, since)
	if err != nil {
		d.logger.Warn("hot: read previous windows failed, skipping snapshot",
			zap.String("cluster", clusterName), zap.String("database", database), zap.Error(err))

		return false
	}

	for i := range inputs {
		if w, ok := prev[inputs[i].Sample.Instance]; ok {
			inputs[i].PrevWindow = &w
		}
	}

	return true
}

// maybeRunHotRetention drops hot-objects partitions older than
// cfg.HotRetentionDays. Age-based and independent from the size-based pgss
// retention; runs at most once per retentionInterval.
func (d *Daemon) maybeRunHotRetention(ctx context.Context, cfg Config) {
	if cfg.HotRetentionDays <= 0 {
		return
	}

	d.mu.Lock()
	if !d.lastHotRetention.IsZero() && time.Since(d.lastHotRetention) < retentionInterval {
		d.mu.Unlock()

		return
	}
	d.lastHotRetention = time.Now().UTC()
	d.mu.Unlock()

	cutoff := time.Now().UTC().AddDate(0, 0, -cfg.HotRetentionDays)

	dropped, err := d.store.DropHotPartitionsBefore(ctx, cutoff)
	partitionsRetired(partitionsHot, dropped)
	telemetry.JobDone(ctx, telemetry.JobHotRetention, err)

	if err != nil {
		d.logger.Warn("hot: retention failed", zap.Error(err))
	}
}
