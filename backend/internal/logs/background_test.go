package logs

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"go.uber.org/zap"

	"github.com/dbulashev/dasha/internal/config"
	"github.com/dbulashev/dasha/internal/logs/background"
	"github.com/dbulashev/dasha/internal/logs/source"
)

type stubBackgroundSettings struct {
	ClusterSettings

	values map[string]string
	hang   string // waits for the context
}

func (s *stubBackgroundSettings) GetBackgroundLogSettings(
	ctx context.Context, _, instance string,
) (map[string]string, error) {
	if instance == s.hang {
		<-ctx.Done()

		return nil, ctx.Err()
	}

	return s.values, nil
}

func backgroundValues() map[string]string {
	return map[string]string{
		"log_checkpoints":             "on",
		"log_autovacuum_min_duration": "600000",
		"max_wal_size":                "1024",
		"checkpoint_timeout":          "300",
		"lc_messages":                 "en_US.UTF-8",
		"in_recovery":                 "false",
	}
}

func newBackgroundService(
	t *testing.T, p *fakeProvider, cfg config.LogInsightsConfig, settings ClusterSettings, hosts ...config.Host,
) Service {
	t.Helper()

	reg := source.NewRegistry()
	reg.Register("main", p)

	clusters := config.NewClustersFromConfig(config.Config{
		Clusters: []config.Cluster{{Name: "prod", Hosts: hosts, LogSource: "main"}},
	})

	return NewService(clusters, reg, config.LogSearchConfig{}, cfg, nil, settings, nil, zap.NewNop())
}

func backgroundQuery() BackgroundQuery {
	return BackgroundQuery{Cluster: "prod", From: testWindow.from, To: testWindow.to}
}

func hostRecord(host string, at time.Duration, severity, text string) source.Record {
	rec := record(0, text)
	rec.Timestamp = testWindow.from.Add(at)
	rec.Fields["host.name"] = host
	rec.Fields["error_severity"] = severity

	return rec
}

func walCheckpoints(host string, n int) []source.Record {
	out := make([]source.Record, 0, n)
	for i := range n {
		out = append(out, hostRecord(host, time.Duration(i)*time.Minute, "LOG", "checkpoint starting: wal"))
	}

	return out
}

func suffixFields(t *testing.T) source.FieldMap {
	t.Helper()

	fm := testFieldMap(t)
	fm.HostMatch = source.HostMatchSuffix

	return fm
}

func runBackground(t *testing.T, svc Service, q BackgroundQuery) BackgroundResult {
	t.Helper()

	res, err := svc.Background(context.Background(), q)
	if err != nil {
		t.Fatalf("background: %v", err)
	}

	return res
}

func TestBackgroundMatchesHostsBySuffix(t *testing.T) {
	t.Parallel()

	recs := slices.Concat(
		walCheckpoints("db.example.com", 1),
		walCheckpoints("db.a.example.com", 2),
		walCheckpoints("db.a", 1),
		walCheckpoints("dbx.example.com", 1),
		[]source.Record{hostRecord("dbx.example.com", 0, "LOG", "checkpoint complete: wrote 1 buffers")},
	)
	p := &fakeProvider{fields: suffixFields(t), records: recs}

	res := runBackground(t, newBackgroundService(t, p, config.LogInsightsConfig{}, nil, "db", "db.a"), backgroundQuery())

	if got := res.Report.Hosts; len(got) != 2 || got[0].CheckpointsWAL != 1 || got[1].CheckpointsWAL != 3 {
		t.Errorf("hosts = %+v, want 1 checkpoint on db and 3 on db.a", got)
	}

	if res.Report.UnmatchedHost != 1 || res.Scanned != 6 {
		t.Errorf("unmatched = %d of %d, want the 1 checkpoint of dbx", res.Report.UnmatchedHost, res.Scanned)
	}
}

func TestBackgroundNarrowedToOneHostDropsTheOthers(t *testing.T) {
	t.Parallel()

	p := &fakeProvider{
		fields:  suffixFields(t),
		records: slices.Concat(walCheckpoints("db.example.com", 1), walCheckpoints("db.a.example.com", 20)),
	}

	q := backgroundQuery()
	q.Host = "db"

	res := runBackground(t, newBackgroundService(t, p, config.LogInsightsConfig{}, nil, "db", "db.a"), q)

	if got := res.Report.Hosts; len(got) != 1 || got[0].Host != "db" || got[0].CheckpointsWAL != 1 {
		t.Errorf("hosts = %+v, want db alone with 1 checkpoint", got)
	}

	if len(res.Report.Findings) != 0 {
		t.Errorf("findings = %+v, want none: they belong to db.a", res.Report.Findings)
	}
}

func TestBackgroundGivesTheOnlyHostEveryRecord(t *testing.T) {
	t.Parallel()

	p := &fakeProvider{fields: testFieldMap(t), records: walCheckpoints("10.0.0.7", 3)}

	res := runBackground(t, newBackgroundService(t, p, config.LogInsightsConfig{}, nil, "db-1"), backgroundQuery())

	if res.Report.Hosts[0].CheckpointsWAL != 3 || res.Report.UnmatchedHost != 0 {
		t.Errorf("report = %+v, want 3 checkpoints on db-1", res.Report)
	}
}

func TestBackgroundSurvivesAHostThatHangs(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		p := &fakeProvider{
			fields:  testFieldMap(t),
			records: slices.Concat(walCheckpoints("db-1", 20), walCheckpoints("db-2", 20)),
		}
		settings := &stubBackgroundSettings{values: backgroundValues(), hang: "db-1"}
		svc := newBackgroundService(t, p, config.LogInsightsConfig{}, settings, "db-1", "db-2")

		start := time.Now()
		res := runBackground(t, svc, backgroundQuery())

		if took := time.Since(start); took != settingsTimeout {
			t.Errorf("took %v, want the limit of one host, %v", took, settingsTimeout)
		}

		hosts := res.Report.Hosts
		if hosts[0].Settings != nil || hosts[0].CheckpointsWAL != 20 {
			t.Errorf("db-1 = %+v, want its records and no settings", hosts[0])
		}

		want := background.Settings{
			LogCheckpoints:             true,
			LogAutovacuumMinDurationMs: 600_000,
			MaxWALSizeMB:               1024,
			CheckpointTimeoutS:         300,
			LcMessages:                 "en_US.UTF-8",
			InRecovery:                 false,
		}
		if hosts[1].Settings == nil || *hosts[1].Settings != want {
			t.Errorf("db-2 settings = %+v, want %+v", hosts[1].Settings, want)
		}

		f := res.Report.Findings
		if len(f) != 2 || f[0].Code != background.CodeMaxWALSizeLow || f[1].Code != background.CodeMaxWALSizeLow {
			t.Fatalf("findings = %+v, want max_wal_size_low on both hosts", f)
		}

		if mb, ok := f[0].Params["max_wal_size_mb"]; ok {
			t.Errorf("db-1 shows max_wal_size = %v MB although its settings are unknown", mb)
		}

		if mb := f[1].Params["max_wal_size_mb"]; mb != int64(1024) {
			t.Errorf("db-2 max_wal_size = %v MB, want 1024", mb)
		}
	})
}

func TestBackgroundReadsTheTableFromTheContext(t *testing.T) {
	t.Parallel()

	var recs []source.Record

	for i := range 3 {
		rec := hostRecord("db-1", time.Duration(i)*time.Minute, "ERROR", "canceling autovacuum task")
		rec.Fields["context"] = "while scanning block 7 of relation \"public.orders\"\n" +
			"automatic vacuum of table \"shop.public.orders\""
		recs = append(recs, rec)
	}

	p := &fakeProvider{fields: testFieldMap(t), records: recs}
	res := runBackground(t, newBackgroundService(t, p, config.LogInsightsConfig{}, nil, "db-1", "db-2"), backgroundQuery())

	want := []background.TableValue{{Table: "shop.public.orders", Value: 3}}
	if f := res.Report.Findings; len(f) != 1 || !slices.Equal(f[0].Tables, want) {
		t.Errorf("findings = %+v, want one with %v", f, want)
	}
}

func TestBackgroundFilter(t *testing.T) {
	t.Parallel()

	words := [][]string{{"checkpoint", "automatic", "autovacuum", "max_wal_size"}}

	p := &fakeProvider{fields: testFieldMap(t)}
	q := backgroundQuery()
	q.Host = "db-1"

	runBackground(t, newBackgroundService(t, p, config.LogInsightsConfig{}, nil, "db-1", "db-2"), q)

	want := source.Filter{Host: "db-1", Severities: []string{"LOG", "ERROR"}, Words: words}
	if !reflect.DeepEqual(p.filter, want) {
		t.Errorf("filter = %+v, want %+v", p.filter, want)
	}

	if f := backgroundFilter("", source.FieldMap{Severities: []string{"error", "info"}}); f.Severities != nil {
		t.Errorf("severities = %v, want none: the source knows no LOG", f.Severities)
	}
}

func TestBackgroundSaysWhatAPartialReadCovered(t *testing.T) {
	t.Parallel()

	p := &fakeProvider{fields: testFieldMap(t), records: walCheckpoints("db-1", 20)}
	svc := newBackgroundService(t, p, config.LogInsightsConfig{MaxRecords: 5}, nil, "db-1", "db-2")

	res := runBackground(t, svc, backgroundQuery())

	if !res.Partial || !slices.Equal(res.PartialReasons, []string{PartialRecords}) || res.Scanned != 5 {
		t.Errorf("partial = %v %v after %d records, want the record limit", res.Partial, res.PartialReasons, res.Scanned)
	}

	want := Span{From: testWindow.from, To: testWindow.from.Add(4 * time.Minute)}
	if res.Covered != want {
		t.Errorf("covered = %+v, want %+v", res.Covered, want)
	}
}

func TestBackgroundRejects(t *testing.T) {
	t.Parallel()

	off := false

	for _, tt := range []struct {
		name string
		cfg  config.LogInsightsConfig
		edit func(*BackgroundQuery)
		want error
	}{
		{"disabled", config.LogInsightsConfig{Enabled: &off}, func(*BackgroundQuery) {}, ErrDisabled},
		{"unknown cluster", config.LogInsightsConfig{}, func(q *BackgroundQuery) { q.Cluster = "x" }, ErrNotFound},
		{"unknown host", config.LogInsightsConfig{}, func(q *BackgroundQuery) { q.Host = "x" }, ErrInvalid},
		{"empty window", config.LogInsightsConfig{}, func(q *BackgroundQuery) { q.To = q.From }, ErrInvalid},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			p := &fakeProvider{fields: testFieldMap(t)}
			q := backgroundQuery()
			tt.edit(&q)

			_, err := newBackgroundService(t, p, tt.cfg, nil, "db-1").Background(context.Background(), q)
			if !errors.Is(err, tt.want) {
				t.Errorf("err = %v, want %v", err, tt.want)
			}

			if p.calls != 0 {
				t.Errorf("the source was read %d times", p.calls)
			}
		})
	}
}

func TestBackgroundSettingsRejectAMissingValue(t *testing.T) {
	t.Parallel()

	for name := range backgroundValues() {
		values := backgroundValues()
		delete(values, name)

		_, err := newBackgroundSettings(values)
		if optional := name == settingLcMessages; (err == nil) != optional {
			t.Errorf("without %s: err = %v", name, err)
		}
	}
}
