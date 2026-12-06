package metrics

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/dbulashev/dasha/internal/health"
)

var (
	prodW1   = TargetRef{Cluster: "web", Instance: "w1"}
	prodW2   = TargetRef{Cluster: "web", Instance: "w2"}
	dcB1     = TargetRef{Cluster: "billing", Instance: "b1"}
	unmapped = TargetRef{Cluster: "nope", Instance: "x"}
)

// twoDatasourceService serves web/* from the default datasource (pgscv, keyed
// by container) and billing/b1 from onprem (postgres_exporter, keyed by host).
func twoDatasourceService(t *testing.T, prod, dc DatasourceClient) *Service {
	t.Helper()

	cfg := twoDatasourceConfig()
	cfg.Targets = []TargetMapping{
		{Cluster: "web", Instance: "w1", Env: "prod", Service: "web", Container: "w1prod"},
		{Cluster: "web", Instance: "w2", Env: "prod", Service: "web", Container: "w2prod"},
		{Cluster: "billing", Instance: "b1", Host: "b1dc", Datasource: "onprem"},
	}

	m, err := NewMatcher(cfg, nil)
	if err != nil {
		t.Fatalf("NewMatcher: %v", err)
	}

	return newService(cfg, m, map[string]DatasourceClient{DefaultDatasource: prod, "onprem": dc}, nil)
}

func TestService_CallerCancelIsNotLoggedAsDatasourceFailure(t *testing.T) {
	core, logs := observer.New(zap.WarnLevel)
	s := twoDatasourceService(t, &exprClient{value: constValue(1)}, &exprClient{value: constValue(1)})
	s.log = zap.New(core)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	got := s.CurrentRawMany(ctx, []TargetRef{prodW1, dcB1})
	if got[dcB1].Err == nil {
		t.Fatal("cancelled request succeeded")
	}

	if n := logs.FilterMessage("metrics: datasource request failed").Len(); n != 0 {
		t.Errorf("%d datasource failures logged for a cancelled caller", n)
	}

	failing := &exprClient{value: constValue(1), fail: func(string) error { return errors.New("connection refused") }}
	s = twoDatasourceService(t, &exprClient{value: constValue(1)}, failing)
	s.log = zap.New(core)

	s.CurrentRawMany(context.Background(), []TargetRef{dcB1})

	if n := logs.FilterMessage("metrics: datasource request failed").Len(); n != 1 {
		t.Errorf("%d datasource failures logged for a refused connection, want 1", n)
	}
}

func signalTerms(c *exprClient) []string {
	var out []string

	for _, term := range c.terms() {
		if !strings.HasPrefix(term, "count by") {
			out = append(out, term)
		}
	}

	return out
}

func TestService_Shards(t *testing.T) {
	s := twoDatasourceService(t, &exprClient{value: constValue(1)}, &exprClient{value: constValue(1)})

	shards, errs := s.Shards([]TargetRef{dcB1, prodW1, unmapped, prodW2})

	want := []Shard{
		{Datasource: DefaultDatasource, Targets: []TargetRef{prodW1, prodW2}},
		{Datasource: "onprem", Targets: []TargetRef{dcB1}},
	}

	if !slices.EqualFunc(shards, want, func(a, b Shard) bool {
		return a.Datasource == b.Datasource && slices.Equal(a.Targets, b.Targets)
	}) {
		t.Errorf("shards = %+v, want %+v", shards, want)
	}

	if len(errs) != 1 || !errors.Is(errs[unmapped], ErrTargetNotMapped) {
		t.Errorf("errs = %v, want only %v unmapped", errs, unmapped)
	}
}

func TestService_Bindings(t *testing.T) {
	s := twoDatasourceService(t, &exprClient{value: constValue(1)}, &exprClient{value: constValue(1)})

	// billing/b9 has no mapping, but its cluster still counts on onprem via b1;
	// a cluster without instances is unmapped.
	got := s.Bindings(map[string][]string{
		"web":     {"w1", "w2"},
		"billing": {"b1", "b9"},
		"nope":    {"x"},
		"empty":   nil,
	})

	want := BindingStats{Clusters: map[string]int{DefaultDatasource: 1, "onprem": 1}, Unmapped: 2}
	if !got.Equal(want) {
		t.Errorf("Bindings = %+v, want %+v", got, want)
	}

	got = s.Bindings(map[string][]string{"web": {"w1"}})

	want = BindingStats{Clusters: map[string]int{DefaultDatasource: 1, "onprem": 0}, Unmapped: 0}
	if !got.Equal(want) {
		t.Errorf("Bindings = %+v, want %+v", got, want)
	}
}

func TestService_InstantManyRoutesByDatasource(t *testing.T) {
	prod := &exprClient{value: constValue(1)}
	dc := &exprClient{value: constValue(1)}
	s := twoDatasourceService(t, prod, dc)

	sigs, errs := s.InstantMany(context.Background(), []TargetRef{prodW1, dcB1, prodW2})
	if len(errs) != 0 {
		t.Fatalf("errs = %v", errs)
	}

	for _, tr := range []TargetRef{prodW1, prodW2, dcB1} {
		if len(sigs[tr].Have) == 0 {
			t.Errorf("%v: no signals", tr)
		}
	}

	prodTerms, dcTerms := signalTerms(prod), signalTerms(dc)
	if len(prodTerms) == 0 || len(dcTerms) == 0 {
		t.Fatalf("both datasources must be queried: prod %d terms, onprem %d", len(prodTerms), len(dcTerms))
	}

	for _, term := range prodTerms {
		if strings.Contains(term, "b1dc") {
			t.Errorf("default datasource got an onprem target: %s", term)
		}
	}

	for _, term := range dcTerms {
		if strings.Contains(term, "w1prod") || strings.Contains(term, "w2prod") {
			t.Errorf("onprem datasource got a default target: %s", term)
		}
	}
}

func TestService_FailedDatasourceAffectsOnlyItsTargets(t *testing.T) {
	prod := &exprClient{value: constValue(1)}
	dc := &exprClient{value: constValue(1), fail: func(string) error { return errors.New("connection refused") }}
	s := twoDatasourceService(t, prod, dc)

	got := s.CurrentRawMany(context.Background(), []TargetRef{prodW1, dcB1, unmapped})

	if r := got[prodW1]; r.Err != nil || len(r.Signals.Have) == 0 {
		t.Errorf("default target: err %v, %d signals; want metrics", r.Err, len(r.Signals.Have))
	}

	var de *DatasourceError
	if !errors.As(got[dcB1].Err, &de) || de.Datasource != "onprem" {
		t.Fatalf("onprem target: err %v, want DatasourceError from onprem", got[dcB1].Err)
	}

	if strings.Contains(de.Error(), "onprem") {
		t.Errorf("error text leaks the datasource name: %q", de.Error())
	}

	if err := got[unmapped].Err; !errors.Is(err, ErrTargetNotMapped) || errors.As(err, &de) {
		t.Errorf("unmapped target: err %v, want bare ErrTargetNotMapped", err)
	}
}

func TestService_BaselineCacheKeyedByDatasource(t *testing.T) {
	prod := &exprClient{value: constValue(1)}
	dc := &exprClient{value: constValue(2)}
	s := twoDatasourceService(t, prod, dc)

	keys := []batchKey{{Target: prodW1, Signal: SigLatencyMs}}

	// prodW1 is bound to default, so onprem refuses it and must not see default's entry.
	def := s.baselines(context.Background(), s.backends[DefaultDatasource], keys)[keys[0]]
	if def == (Baseline{}) {
		t.Fatal("default datasource built an empty baseline")
	}

	if got := s.baselines(context.Background(), s.backends["onprem"], keys)[keys[0]]; got == def {
		t.Error("onprem baseline was served from the default datasource's cache")
	}

	if n := len(signalTerms(dc)); n != 0 {
		t.Errorf("onprem was queried for a default-bound target: %d terms", n)
	}

	for _, ds := range []string{DefaultDatasource, "onprem"} {
		if _, ok := s.baseCache[baseKey{ds, keys[0]}]; !ok {
			t.Errorf("no cached baseline for %s", ds)
		}
	}
}

func TestService_HistoryWrapsDatasourceError(t *testing.T) {
	prod := &exprClient{value: constValue(1)}
	dc := &exprClient{value: constValue(1), fail: func(string) error { return errors.New("timeout") }}
	s := twoDatasourceService(t, prod, dc)

	to := time.Now()
	from := to.Add(-time.Hour)

	_, err := s.History(context.Background(), dcB1.Cluster, dcB1.Instance, from, to, 0, health.DefaultWeights())

	var de *DatasourceError
	if !errors.As(err, &de) || de.Datasource != "onprem" {
		t.Errorf("err = %v, want DatasourceError from onprem", err)
	}

	_, err = s.History(context.Background(), unmapped.Cluster, unmapped.Instance, from, to, 0, health.DefaultWeights())
	if !errors.Is(err, ErrTargetNotMapped) {
		t.Errorf("unmapped: err = %v, want ErrTargetNotMapped", err)
	}
}
