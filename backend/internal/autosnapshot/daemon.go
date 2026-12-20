package autosnapshot

import (
	"context"
	"sync"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/dbulashev/dasha/internal/config"
	"github.com/dbulashev/dasha/internal/dto"
	"github.com/dbulashev/dasha/internal/hotobjects"
	"github.com/dbulashev/dasha/internal/statio"
	"github.com/dbulashev/dasha/internal/statlock"
)

type Repo interface {
	GetActiveConnectionCount(ctx context.Context, clusterName, instanceName string) (int, error)
	GetBlockedSessionCount(ctx context.Context, clusterName, instanceName, databaseName string) (int, error)
	GetInstanceInfo(ctx context.Context, clusterName, instanceName string) (dto.InstanceInfo, error)
	GetQueriesReport(ctx context.Context, clusterName, instanceName, databaseName string, excludeUsers []string, queryID *int64) ([]dto.QueryReport, error)
	GetQueriesBlocked(ctx context.Context, clusterName, instanceName, databaseName, scope string) ([]dto.QueryBlocked, error)
	PgssDatabase(ctx context.Context, clusterName, instanceName, databaseName string) (string, error)
	PgssSource(ctx context.Context, clusterName, instanceName, databaseName string) (string, error)
	GetPgssStatsResetTime(ctx context.Context, clusterName, instanceName, databaseName string) (*dto.StatsResetTime, error)
	ResetQueryStats(ctx context.Context, clusterName, instanceName, databaseName string) error
	GetHotSampleTables(ctx context.Context, clusterName, instanceName, databaseName string, schema, object *string) ([]hotobjects.AnchorRow, *time.Time, bool, error)
	GetHotSampleIndexes(ctx context.Context, clusterName, instanceName, databaseName string, schema, object *string) ([]hotobjects.AnchorRow, *time.Time, bool, error)
	GetIOSample(ctx context.Context, clusterName, instanceName string) (*statio.Snapshot, error)
	GetLockSample(ctx context.Context, clusterName, instanceName string) (*statlock.Snapshot, error)
}

type Store interface {
	GetAutosnapshotConfig(ctx context.Context) (Config, error)
	ListClusterOverrides(ctx context.Context) (map[string]map[string]any, error)
	LastAutoSnapshotAt(ctx context.Context) (map[string]time.Time, error)
	InsertTriggerEvent(ctx context.Context, e TriggerEvent) error
	CreateSnapshot(ctx context.Context, clusterName, instance, database string, reports []dto.QueryReport, opts SnapshotOpts) (uuid.UUID, time.Time, error)

	EnqueuePendingSnapshot(ctx context.Context, p PendingSnapshot, dueAt time.Time) error
	ClaimDuePendingSnapshots(ctx context.Context) ([]PendingSnapshot, error)
	DeletePendingSnapshot(ctx context.Context, clusterName, instance string) error

	ComputePartitionSizes(ctx context.Context) ([]PartitionSize, error)
	DropDayPartitions(ctx context.Context, day time.Time) (int, error)

	LastHotSnapshotAt(ctx context.Context) (map[string]time.Time, error)
	GetHotAnchors(ctx context.Context, clusterName, instance, database string) (map[hotobjects.ObjectKey]hotobjects.AnchorRow, error)
	GetLatestHotWindows(ctx context.Context, clusterName, database string, instances []string, since time.Time) (map[string]hotobjects.HostWindow, error)
	InsertHotSnapshotWithAnchors(ctx context.Context, snap hotobjects.Snapshot, anchors map[string][]hotobjects.AnchorRow) (uuid.UUID, error)
	DropHotPartitionsBefore(ctx context.Context, cutoff time.Time) (int, error)

	LastIOSnapshotAt(ctx context.Context) (map[string]time.Time, error)
	InsertIOSnapshot(ctx context.Context, clusterName, instance string, snap statio.Snapshot) error
	InsertLockSnapshot(ctx context.Context, clusterName, instance string, snap statlock.Snapshot) error
	DropIOPartitionsBefore(ctx context.Context, cutoff time.Time) (int, error)

	TruncateInsightsScans(ctx context.Context) error
}

type Daemon struct {
	clusters config.Clusters
	repo     Repo
	store    Store
	logger   *zap.Logger
	// nil means time.Now.
	clock func() time.Time

	mu                    sync.Mutex
	hosts                 map[hostKey]*hostState
	lastAuto              map[hostKey]time.Time
	lastHotAttempt        map[string]time.Time
	lastIOAttempt         map[string]time.Time
	lastRetry             time.Time
	lastHotRetention      time.Time
	lastIORetention       time.Time
	lastInsightsRetention time.Time
}

type hostKey struct {
	Cluster  string
	Instance string
}

func (d *Daemon) nowUTC() time.Time {
	if d.clock == nil {
		return time.Now().UTC()
	}

	return d.clock().UTC()
}

type hostState struct {
	windowSamples       []activitySample
	lastInRecovery      *bool
	aboveThresholdSince *time.Time
	lastAboveAt         *time.Time // measures how long the current dip lasts
	lastProbeAt         *time.Time
	lastProbeAbove      bool
	spikeObserved       time.Duration
	spikeAboveFor       time.Duration
	spikePeak           int
	lastBelowBaselineAt *time.Time      // throttles below-baseline events
	lockPeak            *BackgroundPeak // worst blocked-session count during a forming spike
	inSpike             bool            // spike snapshot taken, not yet resolved
	recoveryBelowSince  *time.Time      // debounce for the activity_drop snapshot
	spikeThreshold      float64         // frozen at onset: recovery is judged against it, not the inflated live one
}

type activitySample struct {
	at    time.Time
	count int
}

type spikeStep int

const (
	spikeAborted spikeStep = iota // a dip outlasted the grace window, or nothing was forming
	spikeStarted                  // this probe opened a new candidate
	spikeForming                  // above the threshold, or a tolerated dip
)

// Calibrated on recorded load ramps that dip under the threshold for about a
// minute every one or two minutes.
const (
	// Genuine spikes measured 0.75-0.8 coverage, flapping load at most 0.5.
	minSpikeCoverage = 0.7
	// A single dip may last spike_duration/dipGraceDivisor; at 2m over a 30s poll
	// that absorbs two consecutive low probes.
	dipGraceDivisor = 2
	// A candidate not fired within this many spike_durations restarts. Below 2 it
	// cannot recover coverage after a ragged start; higher makes the reported peak
	// stale. Raise only if minSpikeCoverage nears 1.0 or poll_interval nears spike_duration.
	staleCandidateFactor = 4
)

// A dip within the grace window does not abort the candidate: real load is
// saw-toothed. Coverage, checked at fire time, filters flapping load.
func (s *hostState) advanceSpike(now time.Time, count int, threshold float64, spikeDuration time.Duration) spikeStep {
	if s.aboveThresholdSince != nil && now.Sub(*s.aboveThresholdSince) > staleCandidateFactor*spikeDuration {
		s.resetSpike()
	}

	if float64(count) < threshold {
		if s.aboveThresholdSince == nil || s.lastAboveAt == nil || now.Sub(*s.lastAboveAt) > spikeDuration/dipGraceDivisor {
			s.resetSpike()

			return spikeAborted
		}

		s.recordProbe(now, false)

		return spikeForming
	}

	s.lastAboveAt = &now
	s.recordProbe(now, true)

	if count > s.spikePeak {
		s.spikePeak = count
	}

	if s.aboveThresholdSince == nil {
		s.aboveThresholdSince = &now

		return spikeStarted
	}

	return spikeForming
}

// A probe's state holds until the next one.
func (s *hostState) recordProbe(now time.Time, above bool) {
	if s.lastProbeAt != nil {
		gap := now.Sub(*s.lastProbeAt)
		s.spikeObserved += gap

		if s.lastProbeAbove {
			s.spikeAboveFor += gap
		}
	}

	s.lastProbeAt = &now
	s.lastProbeAbove = above
}

// Weighted by time, not probe count: a host's probes drift off poll_interval when
// work before it in the tick varies. At even spacing both give the same share.
func (s *hostState) spikeCoverage(pollInterval time.Duration) float64 {
	if s.lastProbeAt == nil {
		return 0
	}

	above := s.spikeAboveFor
	if s.lastProbeAbove {
		above += pollInterval
	}

	return float64(above) / float64(s.spikeObserved+pollInterval)
}

// Counters, activity peak and lock peak share the candidate's lifetime; carrying
// any of them into the next candidate would misreport it.
func (s *hostState) resetSpike() {
	s.aboveThresholdSince = nil
	s.lastAboveAt = nil
	s.lastProbeAt = nil
	s.lastProbeAbove = false
	s.spikeObserved = 0
	s.spikeAboveFor = 0
	s.spikePeak = 0
	s.lockPeak = nil
}

func NewDaemon(
	clusters config.Clusters,
	repo Repo,
	store Store,
	logger *zap.Logger,
) *Daemon {
	registerDaemonMetrics()

	return &Daemon{
		clusters:       clusters,
		repo:           repo,
		store:          store,
		logger:         logger,
		hosts:          map[hostKey]*hostState{},
		lastHotAttempt: map[string]time.Time{},
		lastIOAttempt:  map[string]time.Time{},
	}
}

// Leadership, when enabled, is acquired by the caller before Run.
func (d *Daemon) Run(ctx context.Context) error {
	last, err := d.store.LastAutoSnapshotAt(ctx)
	if err != nil {
		d.logger.Warn("load last auto snapshot times failed", zap.Error(err))
		last = map[string]time.Time{}
	}

	d.lastAuto = d.seedDebounce(ctx, last)

	return d.loop(ctx)
}

// Each host inherits the cluster's latest time: a conservative restart seed.
func (d *Daemon) seedDebounce(ctx context.Context, perCluster map[string]time.Time) map[hostKey]time.Time {
	out := map[hostKey]time.Time{}

	cls, err := d.clusters.Get(ctx)
	if err != nil {
		d.logger.Warn("seed debounce: get clusters failed", zap.Error(err))

		return out
	}

	for _, cl := range cls {
		t, ok := perCluster[string(cl.Name)]
		if !ok {
			continue
		}

		for _, h := range cl.Hosts {
			out[hostKey{Cluster: string(cl.Name), Instance: string(h)}] = t
		}
	}

	return out
}

func (d *Daemon) loop(ctx context.Context) error {
	interval := defaultPollInterval

	timer := time.NewTimer(interval)
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			d.logger.Info("autosnapshot: shutdown")
			return nil
		case <-timer.C:
		}

		start := time.Now()

		cfg, err := d.store.GetAutosnapshotConfig(ctx)
		if err != nil {
			d.logger.Warn("read config failed", zap.Error(err))
			tickFailed(ctx)
			observeTick(start)
			timer.Reset(untilNextTick(interval, time.Since(start)))

			continue
		}

		interval = effectivePollInterval(cfg.PollInterval)

		if cfg.Enabled {
			d.tick(ctx, cfg)
			d.processPending(ctx, cfg)
		}

		// Gated by their own flags: useful even with pgss auto-snapshots disabled.
		d.processHotSnapshots(ctx, cfg)
		d.processIOSnapshots(ctx, cfg)

		d.maybeRunRetention(ctx, cfg)
		d.maybeRunHotRetention(ctx, cfg)
		d.maybeRunIORetention(ctx, cfg)
		d.maybeRunInsightsRetention(ctx)

		observeTick(start)
		timer.Reset(untilNextTick(interval, time.Since(start)))
	}
}

// Counted from tick start: triggers expect samples poll_interval apart.
func untilNextTick(interval, elapsed time.Duration) time.Duration {
	return max(interval-elapsed, 0)
}

const defaultPollInterval = 30 * time.Second

func effectivePollInterval(cfg time.Duration) time.Duration {
	if cfg < 5*time.Second {
		return 5 * time.Second
	}

	return cfg
}

func (d *Daemon) tick(ctx context.Context, cfg Config) {
	overrides, err := d.store.ListClusterOverrides(ctx)
	if err != nil {
		d.logger.Warn("list cluster overrides failed", zap.Error(err))
		tickFailed(ctx)
		overrides = map[string]map[string]any{}
	}

	cls, err := d.clusters.Get(ctx)
	if err != nil {
		d.logger.Warn("get clusters failed", zap.Error(err))
		tickFailed(ctx)

		return
	}

	for _, cl := range cls {
		effective := cfg.EffectiveFor(overrides[string(cl.Name)])
		d.processClusterSafe(ctx, cfg, effective, cl)
	}
}

func (d *Daemon) processClusterSafe(ctx context.Context, cfg Config, effective TriggerDefaults, cl config.Cluster) {
	defer func() {
		if r := recover(); r != nil {
			d.logger.Error("autosnapshot: recovered panic processing cluster",
				zap.String("cluster", string(cl.Name)),
				zap.Any("panic", r),
				zap.Stack("stack"))
			tickFailed(ctx)
		}
	}()

	cctx, cancel := context.WithTimeout(ctx, clusterTickTimeout(cfg, len(cl.Hosts)))
	defer cancel()

	d.processCluster(cctx, cfg, effective, cl)
}

// Per-host slack on top of lock-probe sleeps.
const clusterTickBudgetPerHost = 30 * time.Second

// Must exceed legitimate work so it trips only on a real hang.
func clusterTickTimeout(cfg Config, hosts int) time.Duration {
	if hosts < 1 {
		hosts = 1
	}

	per := clusterTickBudgetPerHost
	if cfg.CaptureLocks {
		per += time.Duration(cfg.LockProbeCount) * cfg.LockProbeInterval
	}

	return time.Duration(hosts) * per
}

func (d *Daemon) processPending(ctx context.Context, cfg Config) {
	// Resolve clusters first: ClaimDuePendingSnapshots deletes the jobs, so a
	// failed lookup must not follow it.
	cls, err := d.clusters.Get(ctx)
	if err != nil {
		d.logger.Warn("pending: get clusters failed", zap.Error(err))
		tickFailed(ctx)

		return
	}

	byName := make(map[string]config.Cluster, len(cls))
	for _, cl := range cls {
		byName[string(cl.Name)] = cl
	}

	pending, err := d.store.ClaimDuePendingSnapshots(ctx)
	if err != nil {
		d.logger.Warn("claim pending snapshots failed", zap.Error(err))
		tickFailed(ctx)

		return
	}

	for _, p := range pending {
		cl, ok := byName[p.ClusterName]
		if !ok {
			continue // cluster removed since enqueue
		}

		d.takePendingSafe(ctx, cfg, cl, p)
	}
}

// Deferred snapshots never capture locks, so the base per-host budget applies.
func (d *Daemon) takePendingSafe(ctx context.Context, cfg Config, cl config.Cluster, p PendingSnapshot) {
	defer func() {
		if r := recover(); r != nil {
			d.logger.Error("autosnapshot: recovered panic taking deferred snapshot",
				zap.String("cluster", p.ClusterName),
				zap.String("instance", p.Instance),
				zap.Any("panic", r),
				zap.Stack("stack"))
		}
	}()

	cctx, cancel := context.WithTimeout(ctx, clusterTickBudgetPerHost)
	defer cancel()

	trigCtx := map[string]any{"trigger": "deferred", "host": p.Instance}
	_ = d.takeSnapshot(cctx, cfg, cl, p.Instance, p.Database, TriggerDeferred, p.Reason, trigCtx, nil)
}
