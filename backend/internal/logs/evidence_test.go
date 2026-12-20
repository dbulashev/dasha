package logs

import (
	"context"
	"errors"
	"testing"

	"github.com/dbulashev/dasha/internal/config"
	"github.com/dbulashev/dasha/internal/logs/source"
)

const testDatabase = "shop"

func evidenceConfig() config.LogInsightsConfig {
	return config.LogInsightsConfig{IndexAdvisorEvidence: true} //nolint:exhaustruct
}

func plansForIDs(t *testing.T, svc Service, ids ...int64) ([]int64, bool) {
	t.Helper()

	w, err := svc.PlansForQueryIDs(
		context.Background(), "prod", testStream, testDatabase, testWindow.from, testWindow.to, ids)
	if err != nil {
		t.Fatalf("plans for query ids: %v", err)
	}

	got := make([]int64, 0, len(w.Groups))
	for _, g := range w.Groups {
		got = append(got, g.QueryID)
	}

	return got, w.Partial
}

func TestPlansForQueryIDsKeepsOnlyTheRequestedStatements(t *testing.T) {
	t.Parallel()

	p := &fakeProvider{fields: testFieldMap(t), records: planRecords()}
	svc := newInsightsService(t, p, evidenceConfig())

	got, partial := plansForIDs(t, svc, 111)
	if len(got) != 1 || got[0] != 111 {
		t.Fatalf("query ids = %v, want [111]", got)
	}

	if partial {
		t.Error("window read whole, reported partial")
	}
}

func TestPlansForQueryIDsKeepsEveryRequestedStatement(t *testing.T) {
	t.Parallel()

	p := &fakeProvider{fields: testFieldMap(t), records: planRecords()}
	svc := newInsightsService(t, p, evidenceConfig())

	got, _ := plansForIDs(t, svc, 111, 222, 333)
	if len(got) != 2 {
		t.Fatalf("query ids = %v, want the two that are in the window", got)
	}
}

func TestPlansForQueryIDsDisabledByDefault(t *testing.T) {
	t.Parallel()

	p := &fakeProvider{fields: testFieldMap(t), records: planRecords()}
	svc := newInsightsService(t, p, config.LogInsightsConfig{}) //nolint:exhaustruct

	_, err := svc.PlansForQueryIDs(
		context.Background(), "prod", testStream, testDatabase, testWindow.from, testWindow.to, []int64{111})
	if !errors.Is(err, ErrDisabled) {
		t.Fatalf("err = %v, want ErrDisabled", err)
	}
}

func TestPlansForQueryIDsDisabledWithInsights(t *testing.T) {
	t.Parallel()

	off := false
	cfg := config.LogInsightsConfig{Enabled: &off, IndexAdvisorEvidence: true} //nolint:exhaustruct

	p := &fakeProvider{fields: testFieldMap(t), records: planRecords()}
	svc := newInsightsService(t, p, cfg)

	_, err := svc.PlansForQueryIDs(
		context.Background(), "prod", testStream, testDatabase, testWindow.from, testWindow.to, []int64{111})
	if !errors.Is(err, ErrDisabled) {
		t.Fatalf("err = %v, want ErrDisabled", err)
	}
}

func TestPlansForQueryIDsWithoutIDsDoesNotScan(t *testing.T) {
	t.Parallel()

	p := &fakeProvider{fields: testFieldMap(t), records: planRecords()}
	svc := newInsightsService(t, p, evidenceConfig())

	w, err := svc.PlansForQueryIDs(
		context.Background(), "prod", testStream, testDatabase, testWindow.from, testWindow.to, nil)
	if err != nil {
		t.Fatalf("plans for query ids: %v", err)
	}

	if len(w.Groups) != 0 {
		t.Errorf("groups = %v, want none", w.Groups)
	}

	if p.calls != 0 {
		t.Errorf("provider streamed %d times, want none", p.calls)
	}
}

// Without the query_id role every record fails the match.
func TestPlansForQueryIDsWithoutQueryIDRole(t *testing.T) {
	t.Parallel()

	fm := testFieldMap(t)
	fm.QueryID = ""

	p := &fakeProvider{fields: fm, records: planRecords()}
	svc := newInsightsService(t, p, evidenceConfig())

	_, err := svc.PlansForQueryIDs(
		context.Background(), "prod", testStream, testDatabase, testWindow.from, testWindow.to, []int64{111})
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("err = %v, want ErrInvalid", err)
	}

	if p.calls != 0 {
		t.Errorf("provider streamed %d times, want none", p.calls)
	}
}

func TestPlansForQueryIDsUnknownCluster(t *testing.T) {
	t.Parallel()

	p := &fakeProvider{fields: testFieldMap(t), records: planRecords()}
	svc := newInsightsService(t, p, evidenceConfig())

	_, err := svc.PlansForQueryIDs(
		context.Background(), "staging", testStream, testDatabase, testWindow.from, testWindow.to, []int64{111})
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

// Plans in the window but none of the statement is a negative answer; an empty
// window is not, and PlanRecords tells them apart.
func TestPlansForQueryIDsCountsEveryPlanRecord(t *testing.T) {
	t.Parallel()

	p := &fakeProvider{fields: testFieldMap(t), records: planRecords()}
	svc := newInsightsService(t, p, evidenceConfig())

	w, err := svc.PlansForQueryIDs(
		context.Background(), "prod", testStream, testDatabase, testWindow.from, testWindow.to, []int64{999})
	if err != nil {
		t.Fatalf("plans for query ids: %v", err)
	}

	if len(w.Groups) != 0 {
		t.Errorf("groups = %v, want none", w.Groups)
	}

	if w.PlanRecords != 2 {
		t.Errorf("plan records = %d, want the two plans the window holds", w.PlanRecords)
	}
}

// One ID in two databases, as with a database cloned from a template.
func planRecordsInDatabases() []source.Record {
	recs := []source.Record{record(0, insightsPlan), record(1, insightsPlan)}

	for i := range recs {
		recs[i].Fields["error_severity"] = "LOG"
		recs[i].Fields["query_id"] = "111"
	}

	recs[0].Fields["dbname"] = testDatabase
	recs[1].Fields["dbname"] = "billing"

	return recs
}

// Plans of another database would credit a candidate with scans it never ran.
func TestPlansForQueryIDsKeepsOnlyTheRequestedDatabase(t *testing.T) {
	t.Parallel()

	p := &fakeProvider{fields: testFieldMap(t), records: planRecordsInDatabases()}
	svc := newInsightsService(t, p, evidenceConfig())

	w, err := svc.PlansForQueryIDs(
		context.Background(), "prod", testStream, testDatabase, testWindow.from, testWindow.to,
		[]int64{111})
	if err != nil {
		t.Fatalf("plans for query ids: %v", err)
	}

	if w.PlanRecords != 1 {
		t.Fatalf("plan records = %d, want the one the database logged", w.PlanRecords)
	}

	if len(w.Groups) != 1 || w.Groups[0].Count != 1 {
		t.Fatalf("groups = %+v, want one plan of one shape", w.Groups)
	}
}

func TestPlansForQueryIDsWithoutDatabaseRole(t *testing.T) {
	t.Parallel()

	fm := testFieldMap(t)
	fm.Database = ""

	p := &fakeProvider{fields: fm, records: planRecords()}
	svc := newInsightsService(t, p, evidenceConfig())

	_, err := svc.PlansForQueryIDs(
		context.Background(), "prod", testStream, testDatabase, testWindow.from, testWindow.to,
		[]int64{111})
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("err = %v, want ErrInvalid", err)
	}

	if p.calls != 0 {
		t.Errorf("provider streamed %d times, want none", p.calls)
	}
}
