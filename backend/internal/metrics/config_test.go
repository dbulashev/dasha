package metrics

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestWithDefaults_NamedDatasourceInheritsLimits(t *testing.T) {
	c := Config{
		Datasource: DatasourceConfig{Timeout: 7 * time.Second, MaxQueryBytes: 9000},
		Datasources: map[string]NamedDatasource{
			"onprem": {DatasourceConfig: DatasourceConfig{URL: "http://dc", MaxConcurrency: 8}},
		},
	}.WithDefaults()

	got := c.Datasources["onprem"]
	if got.Timeout != 7*time.Second || got.MaxQueryBytes != 9000 {
		t.Errorf("timeout/max_query_bytes = %v/%d, want the datasource block's 7s/9000", got.Timeout, got.MaxQueryBytes)
	}

	if got.MaxConcurrency != 8 {
		t.Errorf("max_concurrency = %d, want own 8", got.MaxConcurrency)
	}

	if c.Datasource.MaxConcurrency != Default().Datasource.MaxConcurrency {
		t.Errorf("datasource.max_concurrency = %d, want built-in default", c.Datasource.MaxConcurrency)
	}

	if got.Providers != (ProvidersConfig{}) {
		t.Errorf("providers_default = %+v, want roles left empty to inherit the global ones", got.Providers)
	}

	if got.URL != "http://dc" || got.Auth != (AuthConfig{}) {
		t.Errorf("url/auth = %q/%+v, want own url and no inherited auth", got.URL, got.Auth)
	}
}

func TestWithDefaults_DoesNotTouchCallerDatasources(t *testing.T) {
	in := map[string]NamedDatasource{"onprem": {DatasourceConfig: DatasourceConfig{URL: "http://dc"}}}

	_ = Config{Datasources: in}.WithDefaults()

	if in["onprem"].Timeout != 0 {
		t.Errorf("input map changed: timeout = %v", in["onprem"].Timeout)
	}
}

func TestProvidersFor(t *testing.T) {
	c := Default()
	c.Providers = ProvidersConfig{Core: ProviderPgSCV, Pooler: ProviderYCNative, Host: ProviderYCNative}
	c.Datasources = map[string]NamedDatasource{
		"onprem": {Providers: ProvidersConfig{Core: ProviderPostgresExporter, Host: ProviderNodeExporter}},
	}

	target := &TargetMapping{Providers: &ProvidersConfig{Host: ProviderPgSCVSystem}}

	cases := []struct {
		name string
		ds   string
		t    *TargetMapping
		want ProvidersConfig
	}{
		{"default", DefaultDatasource, nil, c.Providers},
		{"empty name is default", "", nil, c.Providers},
		{"unknown name falls back to global", "nope", nil, c.Providers},
		{"datasource overrides set roles only", "onprem", nil,
			ProvidersConfig{Core: ProviderPostgresExporter, Pooler: ProviderYCNative, Host: ProviderNodeExporter}},
		{"target wins over datasource", "onprem", target,
			ProvidersConfig{Core: ProviderPostgresExporter, Pooler: ProviderYCNative, Host: ProviderPgSCVSystem}},
		{"target over default", DefaultDatasource, target,
			ProvidersConfig{Core: ProviderPgSCV, Pooler: ProviderYCNative, Host: ProviderPgSCVSystem}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := c.providersFor(tc.ds, tc.t); got != tc.want {
				t.Errorf("providersFor(%q) = %+v, want %+v", tc.ds, got, tc.want)
			}
		})
	}
}

func TestProvidersFor_GlobalChangeReachesUnsetRoles(t *testing.T) {
	c := Config{
		Providers:   ProvidersConfig{Pooler: ProviderPgBouncer},
		Datasources: map[string]NamedDatasource{"onprem": {Providers: ProvidersConfig{Core: ProviderPostgresExporter}}},
	}.WithDefaults()

	if got := c.providersFor("onprem", nil).Pooler; got != ProviderPgBouncer {
		t.Errorf("pooler = %q, want the global %q", got, ProviderPgBouncer)
	}
}

func TestAutoMapStaticEnabled_PerDatasource(t *testing.T) {
	c := Default()
	c.Datasources = map[string]NamedDatasource{
		"onprem": {Providers: ProvidersConfig{Core: ProviderPostgresExporter}},
	}

	if c.autoMapStaticEnabled(DefaultDatasource) {
		t.Error("default datasource on pgscv: auto-map of static clusters must be off")
	}

	if !c.autoMapStaticEnabled("onprem") {
		t.Error("onprem on postgres_exporter: auto-map of static clusters must be on")
	}

	off := false
	c.AutoMapStatic = &off

	if c.autoMapStaticEnabled("onprem") {
		t.Error("auto_map_static: false must win over the datasource's core")
	}
}

func TestConfigValidateDatasources(t *testing.T) {
	named := func(mutate func(*NamedDatasource)) NamedDatasource {
		ds := NamedDatasource{DatasourceConfig: DatasourceConfig{
			URL:  "http://vmselect-dc:8481/select/0/prometheus",
			Auth: AuthConfig{Type: "basic", Username: "dasha", PasswordFromEnv: "VM_DC_PASSWORD"},
		}}
		if mutate != nil {
			mutate(&ds)
		}

		return ds
	}

	cases := []struct {
		name    string
		mutate  func(*Config)
		wantErr string
	}{
		{"valid", func(*Config) {}, ""},
		{"reserved name", func(c *Config) { c.Datasources["default"] = named(nil) },
			"datasources.default: name is reserved for the datasource block"},
		{"upper case name", func(c *Config) { c.Datasources["Prod"] = named(nil) }, "datasources.Prod: name must match"},
		{"dot in name", func(c *Config) { c.Datasources["a.b"] = named(nil) }, "datasources.a.b: name must match"},
		{"no url", func(c *Config) { c.Datasources["onprem"] = named(func(d *NamedDatasource) { d.URL = "" }) },
			"datasources.onprem.url is required"},
		{"small max_query_bytes", func(c *Config) {
			c.Datasources["onprem"] = named(func(d *NamedDatasource) { d.MaxQueryBytes = 100 })
		}, "datasources.onprem.max_query_bytes must be at least 1024"},
		{"bad auth type", func(c *Config) {
			c.Datasources["onprem"] = named(func(d *NamedDatasource) { d.Auth = AuthConfig{Type: "digest"} })
		}, `datasources.onprem.auth.type "digest"`},
		{"basic without password", func(c *Config) {
			c.Datasources["onprem"] = named(func(d *NamedDatasource) { d.Auth.PasswordFromEnv = "" })
		}, "datasources.onprem.auth.username and password"},
		{"bearer without token", func(c *Config) {
			c.Datasources["onprem"] = named(func(d *NamedDatasource) { d.Auth = AuthConfig{Type: "bearer"} })
		}, "datasources.onprem.auth.token"},
		{"provider in wrong role", func(c *Config) {
			c.Datasources["onprem"] = named(func(d *NamedDatasource) { d.Providers.Host = ProviderPostgresExporter })
		}, "datasources.onprem.providers_default.host"},
		{"target on default", func(c *Config) { c.Targets[0].Datasource = DefaultDatasource }, ""},
		{"target on named", func(c *Config) { c.Targets[0].Datasource = "onprem" }, ""},
		{"target on unknown", func(c *Config) { c.Targets[0].Datasource = "onprm" },
			`targets[0] (prod-mdb/rc1a-abc.mdb.yandexcloud.net): datasource "onprm" is not defined in health_score.metrics.datasources`},
		{"main block auth keeps its path", func(c *Config) { c.Datasource.Auth = AuthConfig{Type: "bearer"} },
			"datasource.auth.token (or token_from_env) is required"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := testConfig()
			c.Datasources = map[string]NamedDatasource{"onprem": named(nil)}
			c = c.WithDefaults()
			tc.mutate(&c)
			c = c.WithDefaults()

			err := c.Validate()
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("Validate: %v", err)
				}

				return
			}

			if !errors.Is(err, ErrInvalidConfig) || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Validate = %v, want ErrInvalidConfig mentioning %q", err, tc.wantErr)
			}
		})
	}
}

func TestConfigValidate_DisabledSkipsDatasources(t *testing.T) {
	c := Default()
	c.Datasources = map[string]NamedDatasource{"default": {}}
	c.Targets = []TargetMapping{{Cluster: "a", Instance: "b", Datasource: "nope"}}

	if err := c.Validate(); err != nil {
		t.Fatalf("disabled config: Validate = %v, want nil", err)
	}
}
