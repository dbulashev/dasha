package deps

import (
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/dbulashev/dasha/internal/config"
)

func TestBasePathEnvironment(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value string
		want  string
	}{
		{name: "override", value: "/tools/dasha", want: "/tools/dasha"},
		{name: "empty preserves config", value: "", want: "/other"},
		{name: "explicit root", value: "/", want: "/"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("DASHA_BASE_PATH", tc.value)
			v := newConfigViper()
			v.SetConfigType("yaml")
			if err := v.ReadConfig(strings.NewReader("base_path: /other\n")); err != nil {
				t.Fatal(err)
			}
			var c config.Config
			if err := v.Unmarshal(&c); err != nil {
				t.Fatal(err)
			}
			if c.BasePath != tc.want {
				t.Fatalf("base_path = %q, want %q", c.BasePath, tc.want)
			}
		})
	}
}

func TestTelemetryEnvironment(t *testing.T) {
	for _, tc := range []struct {
		name        string
		yml         string
		enabled     string
		listen      string
		wantEnabled bool
		wantListen  string
	}{
		{name: "defaults", wantEnabled: true, wantListen: ":9090"},
		{name: "config", yml: "telemetry:\n  metrics:\n    enabled: false\n    listen: :9100\n", wantListen: ":9100"},
		{name: "env overrides config", yml: "telemetry:\n  metrics:\n    enabled: false\n", enabled: "true", listen: "127.0.0.1:9200", wantEnabled: true, wantListen: "127.0.0.1:9200"},
		{name: "env disables", enabled: "false", wantListen: ":9090"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("DASHA_TELEMETRY_METRICS_ENABLED", tc.enabled)
			t.Setenv("DASHA_TELEMETRY_METRICS_LISTEN", tc.listen)
			v := newConfigViper()
			v.SetConfigType("yaml")
			if err := v.ReadConfig(strings.NewReader(tc.yml)); err != nil {
				t.Fatal(err)
			}
			var c config.Config
			if err := v.Unmarshal(&c); err != nil {
				t.Fatal(err)
			}
			got := c.Telemetry.Metrics
			listen := got.ListenOr(config.DefaultMetricsListen)
			if got.IsEnabled() != tc.wantEnabled || listen != tc.wantListen {
				t.Fatalf("metrics = enabled %v, listen %q; want %v, %q", got.IsEnabled(), listen, tc.wantEnabled, tc.wantListen)
			}
		})
	}
}

func TestConfigViperKeepsDottedMapKeys(t *testing.T) {
	t.Parallel()

	const yml = `
log_search:
  sources:
    os:
      streams:
        postgresql:
          selector:
            "kubernetes.labels.app": pg
          field_map:
            host: host.name
            keyword_fields:
              "host.name": "host.name.keyword"
              "postgresql.severity": "postgresql.severity.keyword"
`

	v := newConfigViper()
	v.SetConfigType("yaml")

	if err := v.ReadConfig(strings.NewReader(yml)); err != nil {
		t.Fatalf("read: %v", err)
	}

	var c config.Config
	if err := v.Unmarshal(&c); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	stream := c.LogSearch.Sources["os"].Streams["postgresql"]

	want := map[string]string{
		"host.name":           "host.name.keyword",
		"postgresql.severity": "postgresql.severity.keyword",
	}
	for k, w := range want {
		if got := stream.FieldMap.KeywordFields[k]; got != w {
			t.Errorf("keyword_fields[%q] = %q, want %q", k, got, w)
		}
	}

	if got := stream.Selector["kubernetes.labels.app"]; got != "pg" {
		t.Errorf("selector = %v", stream.Selector)
	}

	if got := stream.FieldMap.Host; got != "host.name" {
		t.Errorf("field_map.host = %q", got)
	}
}

func TestRoleMappingKeepsKeyCase(t *testing.T) {
	t.Parallel()

	const yml = `
auth:
  mode: oidc
  oidc:
    role_mapping:
      "DB.Admin": admin
      "dev.team": viewer
`

	v := newConfigViper()
	v.SetConfigType("yaml")

	if err := v.ReadConfig(strings.NewReader(yml)); err != nil {
		t.Fatalf("read: %v", err)
	}

	var c config.Config
	if err := v.Unmarshal(&c); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	if err := restoreRoleMappingCase(&c, []byte(yml)); err != nil {
		t.Fatalf("restore: %v", err)
	}

	m := c.Auth.OIDC.RoleMapping

	if got, ok := m["DB.Admin"]; !ok || got != config.RoleAdmin {
		t.Errorf(`role_mapping["DB.Admin"] = %q, %v; want admin`, got, ok)
	}

	for _, claim := range []string{"db.admin", "DB.ADMIN", "Db.Admin"} {
		if got, ok := m[claim]; ok {
			t.Errorf("role_mapping[%q] = %q, want no match", claim, got)
		}
	}

	if len(m) != 2 {
		t.Errorf("role_mapping = %v, want 2 entries", m)
	}
}

func TestRoleMappingKeepsKeyCaseUnderCapitalizedSections(t *testing.T) {
	t.Parallel()

	const yml = `
Auth:
  mode: oidc
  OIDC:
    Role_Mapping:
      "DB.Admin": admin
`

	v := newConfigViper()
	v.SetConfigType("yaml")

	if err := v.ReadConfig(strings.NewReader(yml)); err != nil {
		t.Fatalf("read: %v", err)
	}

	var c config.Config
	if err := v.Unmarshal(&c); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	if err := restoreRoleMappingCase(&c, []byte(yml)); err != nil {
		t.Fatalf("restore: %v", err)
	}

	m := c.Auth.OIDC.RoleMapping

	if got, ok := m["DB.Admin"]; !ok || got != config.RoleAdmin {
		t.Errorf(`role_mapping["DB.Admin"] = %q, %v; want admin`, got, ok)
	}

	if _, ok := m["db.admin"]; ok {
		t.Errorf("role_mapping = %v, lower-cased key survived", m)
	}
}

func TestDatasourceNamesKeepKeyCase(t *testing.T) {
	t.Parallel()

	const yml = `
health_score:
  metrics:
    enabled: true
    datasource:
      url: http://vm-prod:8428
    datasources:
      Onprem:
        url: http://vm-onprem:8428
      dc:
        url: http://vm-dc:8428
`

	v := newConfigViper()
	v.SetConfigType("yaml")

	if err := v.ReadConfig(strings.NewReader(yml)); err != nil {
		t.Fatalf("read: %v", err)
	}

	var c config.Config
	if err := v.Unmarshal(&c); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	if err := restoreDatasourceNameCase(&c, []byte(yml)); err != nil {
		t.Fatalf("restore: %v", err)
	}

	named := c.HealthScore.Metrics.Datasources

	if ds, ok := named["Onprem"]; !ok || ds.URL != "http://vm-onprem:8428" {
		t.Errorf(`datasources["Onprem"] = %+v, %v; want the onprem block`, ds, ok)
	}

	if _, ok := named["onprem"]; ok {
		t.Error(`datasources["onprem"] survived the restore`)
	}

	if _, ok := named["dc"]; !ok || len(named) != 2 {
		t.Errorf("datasources = %v, want Onprem and dc", named)
	}

	if err := c.HealthScore.Metrics.WithDefaults().Validate(); err == nil || !strings.Contains(err.Error(), "name must match") {
		t.Errorf("Validate() = %v, want the name pattern error", err)
	}
}

func TestPIICatalogConfigDecode(t *testing.T) {
	const yml = `
auth:
  mode: token
  tokens:
    - name: pii-classifier
      token_from_env: DASHA_TEST_PII_TOKEN
pii_catalog:
  enabled: true
  schedule: "CRON_TZ=Europe/Moscow 0 3 * * *"
  retention_days: 30
  statement_timeout: 45s
  exclude_schemas:
    - "archive%"
    - 'tmp\_%'
  allowed_tokens:
    - pii-classifier
`

	t.Setenv("DASHA_TEST_PII_TOKEN", "secret-value")
	t.Chdir(t.TempDir())

	if err := os.WriteFile("dasha.yaml", []byte(yml), 0o600); err != nil {
		t.Fatal(err)
	}

	c, err := provideConfig()
	if err != nil {
		t.Fatalf("provideConfig: %v", err)
	}

	got := c.PIICatalog
	want := config.PIICatalogConfig{
		Enabled:          true,
		Schedule:         "CRON_TZ=Europe/Moscow 0 3 * * *",
		RetentionDays:    30,
		StatementTimeout: 45 * time.Second,
		ExcludeSchemas:   []string{"archive%", `tmp\_%`},
		AllowedTokens:    []string{"pii-classifier"},
	}

	if !reflect.DeepEqual(got, want) {
		t.Fatalf("pii_catalog = %+v, want %+v", got, want)
	}
}

func TestPIICatalogInvalidScheduleFailsConfig(t *testing.T) {
	t.Chdir(t.TempDir())

	if err := os.WriteFile("dasha.yaml", []byte("pii_catalog:\n  schedule: bad\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	_, err := provideConfig()
	if err == nil || !strings.Contains(err.Error(), `pii_catalog.schedule: invalid cron expression "bad"`) {
		t.Fatalf("provideConfig error = %v, want invalid pii_catalog.schedule", err)
	}
}

func TestPIICatalogAllowedTokenSecretNotRequiredToLoad(t *testing.T) {
	const yml = `
auth:
  mode: token
  tokens:
    - name: pii-classifier
      token_from_env: DASHA_TEST_PII_TOKEN_UNSET
pii_catalog:
  allowed_tokens: [pii-classifier]
`

	t.Setenv("DASHA_TEST_PII_TOKEN_UNSET", "")
	t.Chdir(t.TempDir())

	if err := os.WriteFile("dasha.yaml", []byte(yml), 0o600); err != nil {
		t.Fatal(err)
	}

	c, err := provideConfig()
	if err != nil {
		t.Fatalf("provideConfig: %v", err)
	}

	err = c.PIICatalog.ValidateSecrets(c.Auth)
	if err == nil || !strings.Contains(err.Error(), `token "pii-classifier" has no secret`) {
		t.Fatalf("ValidateSecrets error = %v, want missing secret", err)
	}
}
