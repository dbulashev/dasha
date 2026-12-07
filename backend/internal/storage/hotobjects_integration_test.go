//go:build integration

package storage

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/dbulashev/dasha/internal/hotobjects"
	"github.com/dbulashev/dasha/internal/testinfra"
)

// newHotTestStorage returns a Storage with the hot-objects tables and the
// current day's partitions created.
func newHotTestStorage(t *testing.T) *Storage {
	t.Helper()

	pool := testinfra.IsolateEmptyPool(t)
	ctx := t.Context()

	for _, ddl := range []string{createHotAnchorSQL, createHotSnapshotSQL, createHotSnapshotIdxSQL, createHotTopSQL, createHotTopObjectIdxSQL} {
		_, err := pool.Exec(ctx, ddl)
		require.NoError(t, err, "hot DDL")
	}

	s := &Storage{pool: pool, ddlPool: pool, logger: zap.NewNop()}

	require.NoError(t, s.ensureHotPartitions(ctx, time.Now().UTC()))

	return s
}

func TestHotAnchors_UpsertReadPrune(t *testing.T) {
	s := newHotTestStorage(t)
	ctx := t.Context()

	now := time.Now().UTC()
	reset := now.Add(-24 * time.Hour)

	rows := []hotobjects.AnchorRow{
		{Instance: "h1", Kind: hotobjects.KindTable, Schema: "public", Object: "orders",
			CapturedAt: now, StatsReset: &reset, SizeBytes: 1000,
			Counters: hotobjects.Counters{"seq_tup_read": 10, "n_tup_ins": 5}},
		{Instance: "h1", Kind: hotobjects.KindIndex, Schema: "public", Object: "orders_pkey", TableName: "orders",
			CapturedAt: now, StatsReset: &reset, SizeBytes: 500,
			Counters: hotobjects.Counters{"idx_tup_read": 7}},
	}

	require.NoError(t, s.UpsertHotAnchors(ctx, "c1", "h1", "db", now, rows))

	got, err := s.GetHotAnchors(ctx, "c1", "h1", "db")
	require.NoError(t, err)
	require.Len(t, got, 2)

	a := got[hotobjects.Key(hotobjects.KindTable, "public", "orders")]
	assert.EqualValues(t, 10, a.Counters["seq_tup_read"])
	assert.EqualValues(t, 1000, a.SizeBytes)

	// Second upsert without the index: the index anchor must be pruned
	// (object disappeared from the target DB).
	later := now.Add(time.Hour)
	rows[0].Counters["seq_tup_read"] = 25

	require.NoError(t, s.UpsertHotAnchors(ctx, "c1", "h1", "db", later, rows[:1]))

	got, err = s.GetHotAnchors(ctx, "c1", "h1", "db")
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.EqualValues(t, 25, got[hotobjects.Key(hotobjects.KindTable, "public", "orders")].Counters["seq_tup_read"])

	// Per-object lookup across hosts.
	require.NoError(t, s.UpsertHotAnchors(ctx, "c1", "h2", "db", later, rows[:1]))

	byObj, err := s.GetHotAnchorsForObject(ctx, "c1", "db", hotobjects.KindTable, "public", "orders")
	require.NoError(t, err)
	assert.Len(t, byObj, 2)
}

func testSnapshot(capturedAt time.Time) hotobjects.Snapshot {
	return hotobjects.Snapshot{
		ClusterName: "c1",
		Database:    "db",
		CapturedAt:  capturedAt,
		Windows: map[string]hotobjects.HostWindow{
			"h1": {From: capturedAt.Add(-24 * time.Hour), To: capturedAt, Complete: true},
		},
		HostsMissing: nil,
		Coverage: map[hotobjects.Class]hotobjects.KindRatio{
			hotobjects.ClassReads: {Tables: 0.97, Indexes: 0.9},
		},
		Histograms: map[hotobjects.Class]hotobjects.KindHistogram{
			hotobjects.ClassReads: {Tables: &hotobjects.Histogram{
				Deciles: []float64{1, 2, 3, 4, 5, 6, 7, 8, 9}, Count: 40, Sum: 100, Max: 9,
			}},
		},
		Top: []hotobjects.TopEntry{
			{Rank: 1, Kind: hotobjects.KindTable, Class: hotobjects.ClassReads,
				Schema: "public", Object: "orders", SizeBytes: 1000,
				Delta:   hotobjects.Counters{"seq_tup_read": 500},
				PerHost: map[string]hotobjects.HostDelta{"h1": {Complete: true, Delta: hotobjects.Counters{"seq_tup_read": 500}}}},
			{Rank: 2, Kind: hotobjects.KindTable, Class: hotobjects.ClassReads,
				Schema: "public", Object: "users", SizeBytes: 800,
				Delta:   hotobjects.Counters{"seq_tup_read": 200},
				PerHost: map[string]hotobjects.HostDelta{"h1": {Complete: true, Delta: hotobjects.Counters{"seq_tup_read": 200}}}},
		},
	}
}

func TestHotSnapshot_InsertReadTopHistory(t *testing.T) {
	s := newHotTestStorage(t)
	ctx := t.Context()

	now := time.Now().UTC()

	id, err := s.InsertHotSnapshot(ctx, testSnapshot(now))
	require.NoError(t, err)

	// Latest snapshot.
	snap, err := s.GetHotSnapshot(ctx, "c1", "db", nil)
	require.NoError(t, err)
	require.NotNil(t, snap)
	assert.Equal(t, id, snap.ID)
	assert.InDelta(t, 0.97, snap.Coverage[hotobjects.ClassReads].Tables, 1e-9)
	require.NotNil(t, snap.Histograms[hotobjects.ClassReads].Tables)
	assert.Equal(t, 40, snap.Histograms[hotobjects.ClassReads].Tables.Count)

	// Unknown database → nil, not an error.
	none, err := s.GetHotSnapshot(ctx, "c1", "nope", nil)
	require.NoError(t, err)
	assert.Nil(t, none)

	// Top page.
	top, err := s.GetHotTop(ctx, snap.ID, snap.CapturedAt, hotobjects.KindTable, hotobjects.ClassReads, 10, 0)
	require.NoError(t, err)
	require.Len(t, top, 2)
	assert.Equal(t, "orders", top[0].Object)
	assert.EqualValues(t, 500, top[0].Delta["seq_tup_read"])
	assert.True(t, top[0].PerHost["h1"].Complete)

	// Ranks map.
	ranks, err := s.GetHotRanks(ctx, snap.ID, snap.CapturedAt, hotobjects.KindTable, hotobjects.ClassReads)
	require.NoError(t, err)
	assert.Equal(t, map[hotobjects.ObjectRef]int{
		{Schema: "public", Object: "orders"}: 1,
		{Schema: "public", Object: "users"}:  2,
	}, ranks)

	// Object history.
	hist, err := s.GetHotObjectHistory(ctx, "c1", "db", hotobjects.KindTable, "public", "orders",
		now.Add(-time.Hour), now.Add(time.Hour))
	require.NoError(t, err)
	require.Len(t, hist, 1)
	assert.Equal(t, hotobjects.ClassReads, hist[0].Class)
	assert.Equal(t, 1, hist[0].Rank)

	// Dates list + debounce map.
	dates, err := s.ListHotSnapshotDates(ctx, "c1", "db", 10)
	require.NoError(t, err)
	assert.Len(t, dates, 1)

	last, err := s.LastHotSnapshotAt(ctx)
	require.NoError(t, err)
	assert.Contains(t, last, "c1/db")
}

func TestHotSnapshot_InsertWithAnchors(t *testing.T) {
	s := newHotTestStorage(t)
	ctx := t.Context()

	now := time.Now().UTC()
	reset := now.Add(-24 * time.Hour)

	anchors := map[string][]hotobjects.AnchorRow{
		"h1": {
			{Instance: "h1", Kind: hotobjects.KindTable, Schema: "public", Object: "orders",
				CapturedAt: now, StatsReset: &reset, SizeBytes: 1000,
				Counters: hotobjects.Counters{"seq_tup_read": 500}},
		},
	}

	// Snapshot and anchors land in one atomic call.
	id, err := s.InsertHotSnapshotWithAnchors(ctx, testSnapshot(now), anchors)
	require.NoError(t, err)

	snap, err := s.GetHotSnapshot(ctx, "c1", "db", nil)
	require.NoError(t, err)
	require.NotNil(t, snap)
	assert.Equal(t, id, snap.ID)

	got, err := s.GetHotAnchors(ctx, "c1", "h1", "db")
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.EqualValues(t, 500, got[hotobjects.Key(hotobjects.KindTable, "public", "orders")].Counters["seq_tup_read"])
	assert.Equal(t, now.UnixMicro(), got[hotobjects.Key(hotobjects.KindTable, "public", "orders")].CapturedAt.UnixMicro(),
		"anchors carry the snapshot's captured_at")
}

func TestHotSnapshot_ByExactCapture(t *testing.T) {
	s := newHotTestStorage(t)
	ctx := t.Context()

	now := time.Now().UTC()
	_, err := s.InsertHotSnapshot(ctx, testSnapshot(now))
	require.NoError(t, err)

	// The exact capture time (as returned by ListHotSnapshotDates) hits...
	dates, err := s.ListHotSnapshotDates(ctx, "c1", "db", 1)
	require.NoError(t, err)
	require.Len(t, dates, 1)

	snap, err := s.GetHotSnapshot(ctx, "c1", "db", &dates[0])
	require.NoError(t, err)
	require.NotNil(t, snap)

	// ...and any other time misses.
	other := now.Add(-time.Minute)
	snap, err = s.GetHotSnapshot(ctx, "c1", "db", &other)
	require.NoError(t, err)
	assert.Nil(t, snap)
}

func TestDropHotPartitionsBefore(t *testing.T) {
	s := newHotTestStorage(t)
	ctx := t.Context()

	old := time.Now().UTC().AddDate(0, 0, -400)
	require.NoError(t, s.ensureHotPartitions(ctx, old))

	// Old partition exists before, gone after.
	var exists bool
	name := "hot_snapshot_" + old.Format("20060102")
	require.NoError(t, s.pool.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, name).Scan(&exists))
	require.True(t, exists)

	dropped, err := s.DropHotPartitionsBefore(ctx, time.Now().UTC().AddDate(0, 0, -180))
	require.NoError(t, err)
	assert.Positive(t, dropped)

	require.NoError(t, s.pool.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, name).Scan(&exists))
	assert.False(t, exists)

	// Today's partition survives.
	name = "hot_snapshot_" + time.Now().UTC().Format("20060102")
	require.NoError(t, s.pool.QueryRow(ctx, `SELECT to_regclass($1) IS NOT NULL`, name).Scan(&exists))
	assert.True(t, exists)
}

func TestHotAnchors_QuietSinceRoundTrip(t *testing.T) {
	s := newHotTestStorage(t)
	ctx := t.Context()

	now := time.Now().UTC()
	quiet := now.Add(-10 * 24 * time.Hour)

	rows := []hotobjects.AnchorRow{
		{Instance: "h1", Kind: hotobjects.KindTable, Schema: "public", Object: "archive",
			CapturedAt: now, SizeBytes: 1000, QuietSince: &quiet,
			Counters: hotobjects.Counters{"n_tup_ins": 5}},
		{Instance: "h1", Kind: hotobjects.KindIndex, Schema: "public", Object: "archive_pkey", TableName: "archive",
			CapturedAt: now, SizeBytes: 500,
			Counters: hotobjects.Counters{"idx_tup_read": 7}},
	}

	require.NoError(t, s.UpsertHotAnchors(ctx, "c1", "h1", "db", now, rows))

	got, err := s.GetHotAnchors(ctx, "c1", "h1", "db")
	require.NoError(t, err)

	table := got[hotobjects.Key(hotobjects.KindTable, "public", "archive")]
	require.NotNil(t, table.QuietSince)
	assert.Equal(t, quiet.UnixMicro(), table.QuietSince.UnixMicro())
	assert.Nil(t, got[hotobjects.Key(hotobjects.KindIndex, "public", "archive_pkey")].QuietSince)

	rows[0].QuietSince = nil
	require.NoError(t, s.UpsertHotAnchors(ctx, "c1", "h1", "db", now.Add(time.Hour), rows[:1]))

	got, err = s.GetHotAnchors(ctx, "c1", "h1", "db")
	require.NoError(t, err)
	assert.Nil(t, got[hotobjects.Key(hotobjects.KindTable, "public", "archive")].QuietSince, "upsert overwrites with NULL")
}

func TestGetLatestHotWindows(t *testing.T) {
	s := newHotTestStorage(t)
	ctx := t.Context()

	now := time.Now().UTC().Truncate(time.Microsecond)
	older, newer := now.Add(-2*time.Hour), now.Add(-time.Hour)
	observed := now.Add(-30 * 24 * time.Hour)

	first := testSnapshot(older)
	first.Windows = map[string]hotobjects.HostWindow{
		"h1": {From: older, To: older, Complete: true, ObservedSince: &observed},
		"h2": {From: older, To: older, Complete: true, ObservedSince: &observed},
	}
	_, err := s.InsertHotSnapshot(ctx, first)
	require.NoError(t, err)

	// h2 was not sampled in the newer snapshot.
	second := testSnapshot(newer)
	second.Windows = map[string]hotobjects.HostWindow{
		"h1": {From: older, To: newer, Complete: true, ObservedSince: &newer},
	}
	_, err = s.InsertHotSnapshot(ctx, second)
	require.NoError(t, err)

	got, err := s.GetLatestHotWindows(ctx, "c1", "db", []string{"h1", "h2", "h3"}, now.Add(-24*time.Hour))
	require.NoError(t, err)
	require.Len(t, got, 2, "h3 has no window")

	require.NotNil(t, got["h1"].ObservedSince)
	assert.Equal(t, newer.UnixMicro(), got["h1"].ObservedSince.UnixMicro(), "newest snapshot with the host wins")

	require.NotNil(t, got["h2"].ObservedSince)
	assert.Equal(t, observed.UnixMicro(), got["h2"].ObservedSince.UnixMicro(), "a skipped host falls back to its last window")

	got, err = s.GetLatestHotWindows(ctx, "c1", "db", []string{"h2"}, now.Add(-90*time.Minute))
	require.NoError(t, err)
	assert.Empty(t, got, "windows older than since are ignored")
}

func newColdTestStorage(t *testing.T) *Storage {
	t.Helper()

	s := newHotTestStorage(t)

	for _, ddl := range []string{
		createAutosnapshotConfigGlobalSQL, seedAutosnapshotConfigGlobalSQL,
		addAutosnapshotHotConfigSQL, addAutosnapshotHotColdWindowSQL,
	} {
		_, err := s.pool.Exec(t.Context(), ddl)
		require.NoError(t, err, "config DDL")
	}

	return s
}

func coldSnapshot(database string, capturedAt time.Time, windows map[string]hotobjects.HostWindow) hotobjects.Snapshot {
	snap := testSnapshot(capturedAt)
	snap.Database = database
	snap.Windows = windows
	snap.Top = nil

	return snap
}

func TestGetColdTables(t *testing.T) {
	s := newColdTestStorage(t)
	ctx := t.Context()

	now := time.Now().UTC().Truncate(time.Microsecond)
	day := 24 * time.Hour
	captured := now.Add(-time.Hour)
	longAgo, recent := now.Add(-30*day), now.Add(-day)

	for _, snap := range []hotobjects.Snapshot{
		coldSnapshot("app", captured, map[string]hotobjects.HostWindow{
			"h1": {Complete: true, ObservedSince: &longAgo},
			"h2": {Complete: true, ObservedSince: &longAgo},
		}),
		coldSnapshot("fresh", captured, map[string]hotobjects.HostWindow{"h1": {Complete: true, ObservedSince: &recent}}),
		coldSnapshot("replica", captured, map[string]hotobjects.HostWindow{"h1": {Complete: true}}),
		coldSnapshot("old", now.Add(-3*day), map[string]hotobjects.HostWindow{"h1": {Complete: true, ObservedSince: &longAgo}}),
		coldSnapshot("elsewhere", captured, map[string]hotobjects.HostWindow{"h2": {Complete: true, ObservedSince: &longAgo}}),
	} {
		_, err := s.InsertHotSnapshot(ctx, snap)
		require.NoError(t, err)
	}

	quietLong, quietShort := now.Add(-10*day), now.Add(-2*day)
	table := func(name string, quiet *time.Time) hotobjects.AnchorRow {
		return hotobjects.AnchorRow{Kind: hotobjects.KindTable, Schema: "public", Object: name, //nolint:exhaustruct
			CapturedAt: captured, QuietSince: quiet,
			Counters: hotobjects.Counters{"n_tup_ins": 5, "n_tup_upd": 2, "n_tup_del": 1, "seq_tup_read": 100}}
	}

	require.NoError(t, s.UpsertHotAnchors(ctx, "c1", "h1", "app", captured, []hotobjects.AnchorRow{
		table("archive", &quietLong),
		table("orders", &quietShort),
		table("legacy", nil),
		{Kind: hotobjects.KindIndex, Schema: "public", Object: "archive_pkey", TableName: "archive", //nolint:exhaustruct
			CapturedAt: captured, QuietSince: &quietLong, Counters: hotobjects.Counters{"idx_tup_read": 1}},
	}))
	require.NoError(t, s.UpsertHotAnchors(ctx, "c1", "h2", "app", captured, []hotobjects.AnchorRow{table("h2_only", &quietLong)}))
	require.NoError(t, s.UpsertHotAnchors(ctx, "c1", "h1", "fresh", captured, []hotobjects.AnchorRow{table("archive", &quietLong)}))

	got, err := s.GetColdTables(ctx, "c1", "h1", now.Add(-hotobjects.ColdMaxAge))
	require.NoError(t, err)
	assert.Empty(t, got.Status)
	assert.Equal(t, 7, got.WindowDays)

	app := got.For("app")
	assert.Equal(t, hotobjects.ColdAvailable, app.Status)
	require.Len(t, app.Tables, 1, "only the table quiet for the whole window")
	assert.Equal(t, "archive", app.Tables[0].Table)
	assert.EqualValues(t, 8, app.Tables[0].Writes)
	assert.Equal(t, quietLong.UnixMicro(), app.Tables[0].QuietSince.UnixMicro())

	fresh := got.For("fresh")
	assert.Equal(t, hotobjects.ColdWarmingUp, fresh.Status)
	assert.Empty(t, fresh.Tables)
	require.NotNil(t, fresh.ObservedSince)
	assert.Equal(t, recent.UnixMicro(), fresh.ObservedSince.UnixMicro())

	assert.Equal(t, hotobjects.ColdStandby, got.For("replica").Status)
	assert.Equal(t, hotobjects.ColdStale, got.For("old").Status)
	assert.Equal(t, hotobjects.ColdStale, got.For("elsewhere").Status, "another instance's snapshot")

	_, err = s.pool.Exec(ctx, `UPDATE autosnapshot_config_global SET hot_enabled = false`)
	require.NoError(t, err)

	got, err = s.GetColdTables(ctx, "c1", "h1", now.Add(-hotobjects.ColdMaxAge))
	require.NoError(t, err)
	assert.Equal(t, hotobjects.ColdDisabled, got.For("app").Status)
}
