package autosnapshot

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"go.uber.org/zap"

	"github.com/dbulashev/dasha/internal/dto"
)

type fakeLeaderStorage struct {
	attempts  int
	grantFrom int
}

func (f *fakeLeaderStorage) TryAcquireLeaderLock(context.Context) (*pgx.Conn, bool, error) {
	f.attempts++

	return nil, f.attempts >= f.grantFrom, nil
}

func (f *fakeLeaderStorage) UpdateLeaderHeartbeat(context.Context, string) error { return nil }

// The leader gauge is process-wide, so the tests touching it do not run in
// parallel.

func TestLeaderTelemetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := NewLeader(&fakeLeaderStorage{attempts: 0, grantFrom: 2}, zap.NewNop())
		leaderGauge.Set(1)

		done := make(chan error, 1)

		go func() { done <- l.Acquire(t.Context()) }()

		synctest.Wait()

		if got := testutil.ToFloat64(leaderGauge); got != 0 {
			t.Errorf("leader = %v while waiting for the lock, want 0", got)
		}

		time.Sleep(leaderRetryInterval)

		if err := <-done; err != nil {
			t.Fatalf("Acquire: %v", err)
		}

		if got := testutil.ToFloat64(leaderGauge); got != 1 {
			t.Errorf("leader = %v after Acquire, want 1", got)
		}

		if err := l.heartbeat(t.Context()); err != nil {
			t.Fatalf("heartbeat: %v", err)
		}

		if got, want := testutil.ToFloat64(heartbeatTimestamp), float64(time.Now().Unix()); got != want {
			t.Errorf("heartbeat timestamp = %v, want %v", got, want)
		}

		l.Release()

		if got := testutil.ToFloat64(leaderGauge); got != 0 {
			t.Errorf("leader = %v after Release, want 0", got)
		}
	})
}

func TestStandaloneLeaderTelemetry(t *testing.T) {
	leaderGauge.Set(0)

	NewLeader(&fakeLeaderStorage{attempts: 0, grantFrom: 0}, zap.NewNop()).Standalone()

	if got := testutil.ToFloat64(leaderGauge); got != 1 {
		t.Errorf("leader = %v without leader election, want 1", got)
	}
}

type tickFakeStore struct {
	Store
	configErr error
}

func (f *tickFakeStore) GetAutosnapshotConfig(context.Context) (Config, error) {
	// Without it the loop drops to the 5s floor after the first tick.
	return Config{PollInterval: defaultPollInterval}, f.configErr //nolint:exhaustruct
}

func (f *tickFakeStore) TruncateInsightsScans(context.Context) error { return nil }

func TestTickTelemetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &tickFakeStore{Store: nil, configErr: nil}
		d := &Daemon{ //nolint:exhaustruct
			store:  store,
			logger: zap.NewNop(),
			hosts:  map[hostKey]*hostState{},
		}

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)

		go func() { done <- d.loop(ctx) }()

		errorsBefore := testutil.ToFloat64(tickErrors)

		time.Sleep(defaultPollInterval)
		synctest.Wait()

		if got, want := testutil.ToFloat64(lastTickTimestamp), float64(time.Now().Unix()); got != want {
			t.Errorf("last tick = %v, want %v", got, want)
		}

		store.configErr = errors.New("storage down")

		time.Sleep(defaultPollInterval)
		synctest.Wait()

		if got := testutil.ToFloat64(tickErrors) - errorsBefore; got != 1 {
			t.Errorf("tick errors grew by %v, want 1", got)
		}

		if got, want := testutil.ToFloat64(lastTickTimestamp), float64(time.Now().Unix()); got != want {
			t.Errorf("last tick after a failed tick = %v, want %v", got, want)
		}

		cancel()

		if err := <-done; err != nil {
			t.Fatalf("loop: %v", err)
		}
	})
}

type lastCaptureFakeStore struct {
	Store
}

func (lastCaptureFakeStore) LastHotSnapshotAt(context.Context) (map[string]time.Time, error) {
	return nil, errors.New("storage down")
}

func (lastCaptureFakeStore) LastIOSnapshotAt(context.Context) (map[string]time.Time, error) {
	return nil, errors.New("storage down")
}

// Not parallel: tickErrors has no labels, a parallel test would skew the delta.
func TestHotIOTickErrors(t *testing.T) {
	d := &Daemon{ //nolint:exhaustruct
		store:  lastCaptureFakeStore{Store: nil},
		logger: zap.NewNop(),
		hosts:  map[hostKey]*hostState{},
	}
	cfg := Config{HotEnabled: true, HotSchedule: "0 3 * * *", IOEnabled: true, IOSchedule: "0 3 * * *"} //nolint:exhaustruct

	before := testutil.ToFloat64(tickErrors)

	d.processHotSnapshots(t.Context(), cfg)
	d.processIOSnapshots(t.Context(), cfg)

	if got := testutil.ToFloat64(tickErrors) - before; got != 2 {
		t.Errorf("tick errors grew by %v, want 2", got)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	before = testutil.ToFloat64(tickErrors)

	d.processHotSnapshots(ctx, cfg)

	if got := testutil.ToFloat64(tickErrors) - before; got != 0 {
		t.Errorf("tick errors grew by %v on shutdown, want 0", got)
	}
}

func TestSnapshotErrorTelemetry(t *testing.T) {
	t.Parallel()

	const cluster = "tel-io"

	refused := errors.New("connection refused")
	repo := &ioFakeRepo{err: refused, lockErr: refused}      //nolint:exhaustruct
	d := newIOTestDaemon(repo, &ioFakeStore{}, zap.NewNop()) //nolint:exhaustruct
	kinds := []string{snapshotIO, snapshotLocks}
	before := make(map[string]float64, len(kinds))

	for _, kind := range kinds {
		before[kind] = testutil.ToFloat64(snapshotErrors.WithLabelValues(cluster, kind))
	}

	d.takeIOSnapshot(context.Background(), cluster, "h1")
	d.takeLockSnapshot(context.Background(), cluster, "h1")

	for _, kind := range kinds {
		if got := testutil.ToFloat64(snapshotErrors.WithLabelValues(cluster, kind)) - before[kind]; got != 1 {
			t.Errorf("snapshot errors{kind=%q} grew by %v, want 1", kind, got)
		}
	}
}

func TestSnapshotPanicTelemetry(t *testing.T) {
	t.Parallel()

	const cluster = "tel-panic"

	repo := &fakeRepo{report: func(context.Context) ([]dto.QueryReport, error) {
		panic("boom")
	}}
	d := newTestDaemon(repo, zap.NewNop())
	cl := oneHostCluster()
	cl.Name = cluster
	p := PendingSnapshot{ClusterName: cluster, Instance: "h1", Database: "db1", Reason: "auto:deferred"}
	before := testutil.ToFloat64(snapshotErrors.WithLabelValues(cluster, snapshotActivity))

	d.takePendingSafe(context.Background(), validConfig(), cl, p)

	if got := testutil.ToFloat64(snapshotErrors.WithLabelValues(cluster, snapshotActivity)) - before; got != 1 {
		t.Errorf("snapshot errors{kind=activity} grew by %v, want 1", got)
	}
}

type ioRetentionFakeStore struct {
	Store
	dropped int
}

func (f *ioRetentionFakeStore) DropIOPartitionsBefore(context.Context, time.Time) (int, error) {
	return f.dropped, nil
}

func TestRetentionTelemetry(t *testing.T) {
	t.Parallel()

	before := testutil.ToFloat64(partitionsDropped.WithLabelValues(partitionsIO))

	d := newIOTestDaemon(nil, &ioRetentionFakeStore{Store: nil, dropped: 4}, zap.NewNop())
	d.maybeRunIORetention(t.Context(), Config{IORetentionDays: 7}) //nolint:exhaustruct

	if got := testutil.ToFloat64(partitionsDropped.WithLabelValues(partitionsIO)) - before; got != 4 {
		t.Errorf("io partitions dropped grew by %v, want 4", got)
	}
}
