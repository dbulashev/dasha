package http

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/dbulashev/dasha/internal/auth"
	"github.com/dbulashev/dasha/internal/config"
	"github.com/dbulashev/dasha/internal/httpx"
	"github.com/dbulashev/dasha/internal/logs"
	"github.com/dbulashev/dasha/internal/logs/background"
)

const backgroundURL = "/api/logs/background?cluster_name=c1&from=2026-12-26T00:00:00Z&to=2026-12-27T00:00:00Z"

type fakeBackgroundLogs struct {
	logs.Service
	res logs.BackgroundResult
	err error
	got logs.BackgroundQuery
}

func (f *fakeBackgroundLogs) Background(_ context.Context, q logs.BackgroundQuery) (logs.BackgroundResult, error) {
	f.got = q

	return f.res, f.err
}

func getBackground(t *testing.T, svc *fakeBackgroundLogs, url string) *httptest.ResponseRecorder {
	t.Helper()

	pass := func(next httpx.HandlerFunc) httpx.HandlerFunc { return next }
	api := New(&Handlers{logs: svc}, pass, pass, pass, pass, pass, //nolint:exhaustruct
		auth.NewPIICatalogGate(config.PIICatalogConfig{}, zap.NewNop()), zap.NewNop()) //nolint:exhaustruct

	rec := httptest.NewRecorder()
	api.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, url, nil))

	return rec
}

func backgroundAt(hour int) time.Time {
	return time.Date(2026, 12, 26, hour, 0, 0, 0, time.UTC)
}

func TestGetLogsBackground_FullReport(t *testing.T) {
	t.Parallel()

	svc := &fakeBackgroundLogs{res: logs.BackgroundResult{ //nolint:exhaustruct
		Scanned:        120,
		Partial:        false,
		PartialReasons: nil,
		Covered:        logs.Span{From: backgroundAt(1), To: backgroundAt(23)},
		Report: background.Report{
			UnmatchedHost: 4,
			Findings: []background.Finding{
				{
					Code: background.CodeAutovacuumCanceled, Host: "db1",
					FirstSeen: backgroundAt(2), LastSeen: backgroundAt(5),
					Params:      map[string]any{"canceled": 7, "without_table": 0},
					Tables:      []background.TableValue{{Table: "app.public.t", Value: 7}},
					TablesTotal: 1, SearchMessage: "canceling autovacuum task", SearchSeverity: "ERROR",
				},
				{
					Code: background.CodeRepeatedIndexScans, Host: "db1",
					FirstSeen: backgroundAt(3), LastSeen: backgroundAt(3),
					Params:      nil,
					Tables:      []background.TableValue{{Table: "app.public.big", Value: 2}},
					TablesTotal: 1, SearchMessage: "index scans: ", SearchSeverity: "LOG",
				},
			},
			Hosts: []background.HostSummary{
				{
					Host: "db1",
					Settings: &background.Settings{
						LogCheckpoints: true, LogAutovacuumMinDurationMs: 600000, MaxWALSizeMB: 1024,
						CheckpointTimeoutS: 300, LcMessages: "C", InRecovery: false,
					},
					CheckpointsWAL: 1, CheckpointsTime: 2, CheckpointsRequested: 3, CheckpointsOther: 4,
					Vacuums: 5, Canceled: 7, NotParsed: 6,
				},
				{Host: "db2"}, //nolint:exhaustruct
			},
		},
	}}

	rec := getBackground(t, svc, backgroundURL+"&host=db1")

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, logs.BackgroundQuery{
		Cluster: "c1", From: time.Date(2026, 12, 26, 0, 0, 0, 0, time.UTC),
		To: time.Date(2026, 12, 27, 0, 0, 0, 0, time.UTC), Host: "db1",
	}, svc.got)

	// db2 did not answer: its settings are absent.
	assert.JSONEq(t, `{
		"scanned": 120,
		"partial": false,
		"partial_reasons": [],
		"covered_from": "2026-12-26T01:00:00Z",
		"covered_to": "2026-12-26T23:00:00Z",
		"unmatched_host": 4,
		"findings": [
			{
				"code": "autovacuum_canceled", "host": "db1",
				"first_seen": "2026-12-26T02:00:00Z", "last_seen": "2026-12-26T05:00:00Z",
				"params": {"canceled": 7, "without_table": 0},
				"tables": [{"table": "app.public.t", "value": 7}], "tables_total": 1,
				"search_message": "canceling autovacuum task", "search_severity": "ERROR"
			},
			{
				"code": "repeated_index_scans", "host": "db1",
				"first_seen": "2026-12-26T03:00:00Z", "last_seen": "2026-12-26T03:00:00Z",
				"params": {},
				"tables": [{"table": "app.public.big", "value": 2}], "tables_total": 1,
				"search_message": "index scans: ", "search_severity": "LOG"
			}
		],
		"hosts": [
			{
				"host": "db1",
				"settings": {
					"log_checkpoints": true, "log_autovacuum_min_duration_ms": 600000,
					"lc_messages": "C", "in_recovery": false
				},
				"checkpoints_wal": 1, "checkpoints_time": 2, "checkpoints_requested": 3, "checkpoints_other": 4,
				"vacuums": 5, "canceled": 7, "not_parsed": 6
			},
			{
				"host": "db2",
				"checkpoints_wal": 0, "checkpoints_time": 0, "checkpoints_requested": 0, "checkpoints_other": 0,
				"vacuums": 0, "canceled": 0, "not_parsed": 0
			}
		]
	}`, rec.Body.String())
}

func TestGetLogsBackground_EmptyReport(t *testing.T) {
	t.Parallel()

	rec := getBackground(t, &fakeBackgroundLogs{}, backgroundURL) //nolint:exhaustruct

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.JSONEq(t, `{
		"scanned": 0, "partial": false, "partial_reasons": [], "unmatched_host": 0, "findings": [], "hosts": []
	}`, rec.Body.String())
}

// A checkpoint finding has no tables: the array must still be there.
func TestGetLogsBackground_FindingWithoutTables(t *testing.T) {
	t.Parallel()

	out := mapLogBackgroundFinding(background.Finding{Code: background.CodeMaxWALSizeLow}) //nolint:exhaustruct

	assert.NotNil(t, out.Tables)
	assert.NotNil(t, out.Params)
}

func TestGetLogsBackground_PartialRead(t *testing.T) {
	t.Parallel()

	rec := getBackground(t, &fakeBackgroundLogs{res: logs.BackgroundResult{ //nolint:exhaustruct
		Scanned:        50000,
		Partial:        true,
		PartialReasons: []string{logs.PartialRecords, logs.PartialTimeout},
		Covered:        logs.Span{From: backgroundAt(20), To: backgroundAt(23)},
	}}, backgroundURL)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.JSONEq(t, `{
		"scanned": 50000, "partial": true, "partial_reasons": ["records", "timeout"],
		"covered_from": "2026-12-26T20:00:00Z", "covered_to": "2026-12-26T23:00:00Z",
		"unmatched_host": 0, "findings": [], "hosts": []
	}`, rec.Body.String())
}

func TestGetLogsBackground_Errors(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		err  error
		code int
	}{
		{"unknown cluster", logs.ErrNotFound, http.StatusNotFound},
		{"disabled", logs.ErrDisabled, http.StatusNotFound},
		{"invalid", logs.ErrInvalid, http.StatusBadRequest},
		{"unsupported", logs.ErrUnsupported, http.StatusNotImplemented},
		{"timeout", logs.ErrTimeout, http.StatusGatewayTimeout},
		{"upstream", logs.ErrUpstream, http.StatusBadGateway},
		{"other", errors.New("boom"), http.StatusInternalServerError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			svc := &fakeBackgroundLogs{err: fmt.Errorf("%w: secret detail", tc.err)} //nolint:exhaustruct
			rec := getBackground(t, svc, backgroundURL)

			assert.Equal(t, tc.code, rec.Code, rec.Body.String())
			assert.NotContains(t, rec.Body.String(), "secret detail")

			if tc.code == http.StatusBadGateway {
				assertMessage(t, rec, http.StatusBadGateway)
			}
		})
	}
}

func TestGetLogsBackground_RequiresWindow(t *testing.T) {
	t.Parallel()

	rec := getBackground(t, &fakeBackgroundLogs{}, "/api/logs/background?cluster_name=c1") //nolint:exhaustruct

	assertMessage(t, rec, http.StatusBadRequest)
}

func TestLogBackgroundFindingCodesMatchSpec(t *testing.T) {
	t.Parallel()

	spec, err := openapi3.NewLoader().LoadFromFile("../../../doc/swagger.yaml")
	require.NoError(t, err)

	var codes []string

	for _, v := range spec.Components.Schemas["LogBackgroundFinding"].Value.Properties["code"].Value.Enum {
		code, ok := v.(string)
		require.True(t, ok, "%v", v)

		codes = append(codes, code)
	}

	assert.Equal(t, background.FindingCodes(), codes)
}
