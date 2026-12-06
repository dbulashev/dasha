package metrics

import (
	"context"
	"errors"
	"testing"
)

// countingMeta counts lookups to check when the matcher consults discovery.
type countingMeta struct {
	fakeMeta
	calls int
}

func (c *countingMeta) LookupMeta(cluster, instance string) (DiscoveryMeta, bool) {
	c.calls++

	return c.fakeMeta.LookupMeta(cluster, instance)
}

func twoDatasourceConfig() Config {
	c := Default()
	c.Enabled = true
	c.Datasource.URL = "http://vm-prod"
	c.Datasources = map[string]NamedDatasource{
		"onprem": {
			DatasourceConfig: DatasourceConfig{URL: "http://vm-dc"},
			Providers:        ProvidersConfig{Core: ProviderPostgresExporter, Pooler: ProviderNone, Host: ProviderNodeExporter},
		},
	}

	return c.WithDefaults()
}

func TestResolve_DatasourceOrder(t *testing.T) {
	c := twoDatasourceConfig()
	c.Targets = []TargetMapping{
		{Cluster: "billing", Instance: "pg-3", Host: "pg-3.dc", Datasource: DefaultDatasource},
		{Cluster: "billing", Instance: "pg-4", Host: "pg-4.dc"},
		{Cluster: "web", Instance: "pg-1", Host: "pg-1.dc", Datasource: "onprem"},
	}

	meta := &countingMeta{fakeMeta: fakeMeta{
		"billing/pg-1": {Source: "static", Datasource: "onprem"},
		"billing/pg-3": {Source: "static", Datasource: "onprem"},
		"billing/pg-4": {Source: "static", Datasource: "onprem"},
		"web/pg-1":     {Source: "static"},
		"mdb/h1":       {Source: "yandex-mdb"},
		"dc/m1":        {Source: "patroni", Datasource: "onprem"},
	}}

	m, err := NewMatcher(c, meta)
	if err != nil {
		t.Fatalf("NewMatcher: %v", err)
	}

	cases := []struct {
		name, cluster, instance string
		wantDS                  string
		wantCore                Provider
		wantMetaCalls           int
	}{
		{"target pinned to default beats the cluster", "billing", "pg-3", DefaultDatasource, ProviderPgSCV, 0},
		{"target binding beats an unbound cluster", "web", "pg-1", "onprem", ProviderPostgresExporter, 0},
		{"target without binding takes the cluster's", "billing", "pg-4", "onprem", ProviderPostgresExporter, 1},
		{"static cluster binding", "billing", "pg-1", "onprem", ProviderPostgresExporter, 1},
		{"discovered without binding", "mdb", "h1", DefaultDatasource, ProviderPgSCV, 1},
		{"discovery entry binding", "dc", "m1", "onprem", ProviderPostgresExporter, 1},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			meta.calls = 0

			rt, err := m.Resolve(tc.cluster, tc.instance)
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}

			if rt.Datasource != tc.wantDS || rt.Providers.Core != tc.wantCore {
				t.Errorf("datasource/core = %q/%q, want %q/%q", rt.Datasource, rt.Providers.Core, tc.wantDS, tc.wantCore)
			}

			if meta.calls != tc.wantMetaCalls {
				t.Errorf("LookupMeta calls = %d, want %d", meta.calls, tc.wantMetaCalls)
			}
		})
	}
}

func TestResolve_NoMetaFallsBackToDefault(t *testing.T) {
	m, _ := NewMatcher(testConfig(), nil)

	rt, err := m.Resolve("prod-mdb", "rc1a-abc.mdb.yandexcloud.net")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}

	if rt.Datasource != DefaultDatasource {
		t.Errorf("Datasource = %q, want %q", rt.Datasource, DefaultDatasource)
	}
}

func TestResolve_AutoMapStaticPerDatasource(t *testing.T) {
	m, _ := NewMatcher(twoDatasourceConfig(), fakeMeta{
		"billing/pg-1": {Source: "static", Datasource: "onprem"},
		"lab/db1":      {Source: "static"},
	})

	rt, err := m.Resolve("billing", "pg-1")
	if err != nil {
		t.Fatalf("static cluster on a postgres_exporter datasource: %v", err)
	}

	if rt.Providers != (ProvidersConfig{Core: ProviderPostgresExporter, Pooler: ProviderNone, Host: ProviderNodeExporter}) {
		t.Errorf("providers = %+v, want onprem's", rt.Providers)
	}

	if _, err := m.Resolve("lab", "db1"); !errors.Is(err, ErrTargetNotMapped) {
		t.Errorf("static cluster on the pgscv default datasource: err = %v, want ErrTargetNotMapped", err)
	}
}

func TestResolveCtx_AnchorsPerDatasource(t *testing.T) {
	c := exporterConfig()
	c.Datasources = map[string]NamedDatasource{"onprem": {}}
	c.Targets = []TargetMapping{
		{Cluster: "prod", Instance: "db1", Host: "db1.example.com"},
		{Cluster: "dc", Instance: "db1", Host: "db1.example.com", Datasource: "onprem"},
	}

	m, _ := NewMatcher(c, nil)
	ctx := context.Background()

	prod := &anchorClient{series: map[string][]map[string]string{
		"pg_static": {pgStatic("pgexp-prod:9187", "pg-prod", "db1.example.com:5432")},
	}}
	dc := &anchorClient{series: map[string][]map[string]string{
		"pg_static": {pgStatic("pgexp-dc:9187", "pg-dc", "db1.example.com:5432")},
	}}

	rt, err := m.ResolveCtx(ctx, prod, "prod", "db1", false)
	if err != nil {
		t.Fatalf("ResolveCtx prod: %v", err)
	}

	if want := `instance="pgexp-prod:9187",job="pg-prod"`; rt.Scrape[RoleCore] != want {
		t.Errorf("prod scrape = %q, want %q", rt.Scrape[RoleCore], want)
	}

	rt, err = m.ResolveCtx(ctx, dc, "dc", "db1", false)
	if err != nil {
		t.Fatalf("ResolveCtx dc: %v", err)
	}

	if want := `instance="pgexp-dc:9187",job="pg-dc"`; rt.Scrape[RoleCore] != want {
		t.Errorf("dc scrape = %q, want %q: anchors leaked across datasources", rt.Scrape[RoleCore], want)
	}

	q := anchorSpecs[ProviderPostgresExporter].query
	if prod.queries[q] != 1 || dc.queries[q] != 1 {
		t.Errorf("anchor queries prod/dc = %d/%d, want 1/1", prod.queries[q], dc.queries[q])
	}
}

func TestResolve_NoDatasourcesSkipsMetaForTargets(t *testing.T) {
	c := testConfig()
	c.Targets = []TargetMapping{{Cluster: "web", Instance: "pg-1", Host: "pg-1.dc"}}

	meta := &countingMeta{fakeMeta: fakeMeta{"web/pg-1": {Source: "static"}}}

	m, err := NewMatcher(c, meta)
	if err != nil {
		t.Fatalf("NewMatcher: %v", err)
	}

	rt, err := m.Resolve("web", "pg-1")
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}

	if rt.Datasource != DefaultDatasource || meta.calls != 0 {
		t.Errorf("datasource %q, LookupMeta calls %d; want %q, 0", rt.Datasource, meta.calls, DefaultDatasource)
	}
}

func TestResolveOn_RefusesReboundTarget(t *testing.T) {
	c := exporterConfig()
	c.Datasources = map[string]NamedDatasource{"onprem": {}}
	c.Targets = []TargetMapping{{Cluster: "dc", Instance: "db1", Host: "db1.example.com"}}

	meta := fakeMeta{"dc/db1": {Source: "static", Datasource: "onprem"}}
	m, _ := NewMatcher(c, meta)
	ctx := context.Background()

	prod := &anchorClient{series: map[string][]map[string]string{
		"pg_static": {pgStatic("pgexp-prod:9187", "pg-prod", "db1.example.com:5432")},
	}}
	dc := &anchorClient{series: map[string][]map[string]string{
		"pg_static": {pgStatic("pgexp-dc:9187", "pg-dc", "db1.example.com:5432")},
	}}

	if _, err := m.resolveOn(ctx, DefaultDatasource, prod, "dc", "db1", false); !errors.Is(err, ErrTargetRebound) {
		t.Fatalf("target rebound to onprem, resolved on default: err = %v, want ErrTargetRebound", err)
	}

	if len(prod.queries) != 0 || len(m.anchors) != 0 {
		t.Errorf("default datasource was queried (%v) or anchors cached (%v) for an onprem target", prod.queries, m.anchors)
	}

	rt, err := m.resolveOn(ctx, "onprem", dc, "dc", "db1", false)
	if err != nil {
		t.Fatalf("resolveOn onprem: %v", err)
	}

	if want := `instance="pgexp-dc:9187",job="pg-dc"`; rt.Scrape[RoleCore] != want {
		t.Errorf("scrape = %q, want %q", rt.Scrape[RoleCore], want)
	}

	want := []anchorKey{
		{"onprem", ProviderPostgresExporter},
		{"onprem", ProviderPgBouncerExporter},
		{"onprem", ProviderNodeExporter},
	}

	if len(m.anchors) != len(want) {
		t.Errorf("anchors = %v, want exactly %v", m.anchors, want)
	}

	for _, k := range want {
		if _, ok := m.anchors[k]; !ok {
			t.Errorf("anchors = %v, missing %v", m.anchors, k)
		}
	}
}
