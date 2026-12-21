package piicatalog

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/robfig/cron/v3"
	"go.uber.org/zap"

	"github.com/dbulashev/dasha/internal/config"
	"github.com/dbulashev/dasha/internal/pkg/cronsched"
	"github.com/dbulashev/dasha/internal/telemetry"
)

type Store interface {
	ListPIIStatus(ctx context.Context) (map[Key]Status, error)
	// Compares set hashes and, on a difference, replaces the stored set and the
	// status in one transaction. Reports whether the set changed.
	ApplyPIISnapshot(ctx context.Context, k Key, snap Snapshot) (bool, error)
	RecordPIIFailure(ctx context.Context, k Key, attemptAt time.Time, errMsg string) error
	// Deletes databases not attempted since cutoff.
	PIIRetention(ctx context.Context, cutoff time.Time) (int64, error)
}

var errStoreSnapshot = errors.New("a snapshot was not stored or its collection panicked") //nolint:gochecknoglobals

const (
	tickInterval       = 60 * time.Second
	clusterConcurrency = 4
	retentionInterval  = 24 * time.Hour
)

type Runner struct {
	cfg       config.PIICatalogConfig
	sched     cron.Schedule
	clusters  config.Clusters
	collector *Collector
	store     Store
	logger    *zap.Logger
	clock     func() time.Time

	lastRetention time.Time
}

func NewRunner(
	cfg config.PIICatalogConfig,
	clusters config.Clusters,
	repo Repo,
	store Store,
	logger *zap.Logger,
) (*Runner, error) {
	sched, err := cronsched.Parse(cfg.Schedule)
	if err != nil {
		return nil, fmt.Errorf("pii_catalog.schedule: invalid cron expression %q: %w", cfg.Schedule, err)
	}

	return &Runner{
		cfg:       cfg,
		sched:     sched,
		clusters:  clusters,
		collector: NewCollector(repo, cfg.ExcludeSchemas, cfg.StatementTimeout, logger),
		store:     store,
		logger:    logger,
		clock:     time.Now,
	}, nil
}

// Due-ness comes from the persisted last_attempt_at, so a restart or leader
// change does not trigger an extra sweep.
func (r *Runner) Run(ctx context.Context) {
	r.logger.Info("pii_catalog: runner started", zap.String("schedule", r.cfg.Schedule))

	ticker := time.NewTicker(tickInterval)
	defer ticker.Stop()

	for {
		r.runOnce(ctx)

		select {
		case <-ctx.Done():
			r.logger.Info("pii_catalog: runner stopped")

			return
		case <-ticker.C:
		}
	}
}

// Truncated to the storage precision: attempt times are compared after a round trip.
func (r *Runner) now() time.Time {
	return r.clock().UTC().Truncate(time.Microsecond)
}

// Only Dasha's own failures (storage, cluster list, panic) fail the job run;
// a database that cannot be collected is recorded in its status instead.
// An idle tick records nothing, or the gauge shows only that the ticker is alive.
func (r *Runner) runOnce(ctx context.Context) {
	worked, err := r.sweep(ctx)
	if worked || err != nil {
		telemetry.JobDone(ctx, telemetry.JobPIICatalog, err)
	}
}

func (r *Runner) sweep(ctx context.Context) (bool, error) {
	now := r.now()

	status, err := r.store.ListPIIStatus(ctx)
	if err != nil {
		r.logger.Warn("pii_catalog: list status failed", zap.Error(err))

		return false, fmt.Errorf("list status: %w", err)
	}

	cls, err := r.clusters.Get(ctx)
	if err != nil {
		r.logger.Warn("pii_catalog: get clusters failed", zap.Error(err))

		return false, fmt.Errorf("get clusters: %w", err)
	}

	sem := make(chan struct{}, clusterConcurrency)

	var (
		wg     sync.WaitGroup
		failed atomic.Bool
		worked bool
	)

	for _, cl := range cls {
		due := r.dueDatabases(cl, status, now)
		if len(due) == 0 {
			continue
		}

		select {
		case <-ctx.Done():
		case sem <- struct{}{}:
			worked = true

			wg.Go(func() {
				defer func() { <-sem }()

				if !r.collectClusterSafe(ctx, cl, due, now) {
					failed.Store(true)
				}
			})
		}
	}

	wg.Wait()

	if ctx.Err() == nil {
		ran, err := r.maybeRunRetention(ctx, now)
		if err != nil {
			return true, err
		}

		worked = worked || ran
	}

	if failed.Load() {
		return worked, errStoreSnapshot
	}

	return worked, nil
}

func (r *Runner) dueDatabases(cl config.Cluster, status map[Key]Status, now time.Time) []string {
	var due []string

	seen := make(map[string]struct{}, len(cl.Databases))

	for _, db := range cl.Databases {
		if _, dup := seen[string(db)]; dup {
			continue
		}

		seen[string(db)] = struct{}{}

		s, ok := status[Key{Cluster: string(cl.Name), Database: string(db)}]
		if !ok || s.LastAttemptAt == nil || cronsched.Due(r.sched, *s.LastAttemptAt, now) {
			due = append(due, string(db))
		}
	}

	return due
}

// Guards the host probing; per-database panics are caught in collectDatabaseSafe.
func (r *Runner) collectClusterSafe(
	ctx context.Context, cl config.Cluster, databases []string, attemptAt time.Time,
) (stored bool) {
	stored = true

	defer func() {
		if rec := recover(); rec != nil {
			r.logger.Error("pii_catalog: recovered panic processing cluster",
				zap.String("cluster", string(cl.Name)), zap.Any("panic", rec), zap.Stack("stack"))

			stored = false
		}
	}()

	hosts := r.collector.orderHosts(ctx, cl)

	for _, db := range databases {
		if ctx.Err() != nil {
			return stored
		}

		if !r.collectDatabaseSafe(ctx, string(cl.Name), hosts, db, attemptAt) {
			stored = false
		}
	}

	return stored
}

// collectDatabaseSafe reports false when Dasha itself failed: the snapshot was
// not stored or the collection panicked.
func (r *Runner) collectDatabaseSafe(
	ctx context.Context, cluster string, hosts []string, database string, attemptAt time.Time,
) bool {
	k := Key{Cluster: cluster, Database: database}

	defer func() {
		if rec := recover(); rec != nil {
			r.logger.Error("pii_catalog: recovered panic collecting database",
				zap.String("cluster", cluster), zap.String("database", database),
				zap.Any("panic", rec), zap.Stack("stack"))

			_ = r.recordFailure(ctx, k, attemptAt, "internal error")
		}
	}()

	budget := time.Duration(max(len(hosts), 1)) * (r.cfg.StatementTimeout + attemptSlack)

	dctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()

	start := time.Now()

	snap, err := r.collector.collect(dctx, cluster, hosts, database, attemptAt)
	if err != nil {
		if ctx.Err() != nil {
			return true
		}

		r.logger.Warn("pii_catalog: collect failed",
			zap.String("cluster", cluster), zap.String("database", database), zap.Error(err))
		// The status write failing is Dasha's fault, the database's error is not.
		return r.recordFailure(ctx, k, attemptAt, err.Error()) == nil
	}

	// A storage failure is not recorded as an attempt: the database stays due
	// and is retried on the next tick.
	changed, err := r.store.ApplyPIISnapshot(ctx, k, snap)
	if err != nil {
		r.logger.Warn("pii_catalog: store snapshot failed",
			zap.String("cluster", cluster), zap.String("database", database), zap.Error(err))

		return false
	}

	r.logger.Info("pii_catalog: collected",
		zap.String("cluster", cluster),
		zap.String("database", database),
		zap.String("source_instance", snap.SourceInstance),
		zap.Int("columns", len(snap.Columns)),
		zap.Int("server_version", snap.ServerVersion),
		zap.Bool("changed", changed),
		zap.Duration("duration", time.Since(start)))

	return true
}

func (r *Runner) recordFailure(ctx context.Context, k Key, attemptAt time.Time, msg string) error {
	err := r.store.RecordPIIFailure(ctx, k, attemptAt, msg)
	if err != nil {
		r.logger.Warn("pii_catalog: record failure failed",
			zap.String("cluster", k.Cluster), zap.String("database", k.Database), zap.Error(err))
	}

	return err //nolint:wrapcheck
}

func (r *Runner) maybeRunRetention(ctx context.Context, now time.Time) (bool, error) {
	if !r.lastRetention.IsZero() && now.Sub(r.lastRetention) < retentionInterval {
		return false, nil
	}

	r.lastRetention = now

	orphans, err := r.store.PIIRetention(ctx, now.AddDate(0, 0, -r.cfg.RetentionDays))
	if err != nil {
		r.logger.Warn("pii_catalog: retention failed", zap.Error(err))

		return true, fmt.Errorf("retention: %w", err)
	}

	r.logger.Info("pii_catalog: retention done", zap.Int64("orphan_databases", orphans))

	return true, nil
}
