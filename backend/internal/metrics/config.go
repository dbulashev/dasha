// Package metrics implements the metrics-backed Health Score data path: a thin
// client over a Prometheus/VictoriaMetrics-compatible datasource, a label
// matcher that maps a Dasha (cluster, instance) target to provider-specific
// series selectors, and a catalog of MetricsQL templates per signal/provider.
//
// It is additive to the existing SQL snapshot path: when disabled or when a
// target cannot be matched, callers fall back to the snapshot score.
package metrics

import (
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Provider identifies a metrics source kind.
type Provider string

const (
	ProviderPgSCV       Provider = "pgscv"        // PG internals (incl. YC MDB via remote scrape)
	ProviderYCNative    Provider = "yc_native"    // YC managed host + pooler metrics
	ProviderPgBouncer   Provider = "pgbouncer"    // self-managed pooler via pgSCV
	ProviderPgSCVSystem Provider = "pgscv_system" // self-managed host (system collector)

	ProviderPostgresExporter  Provider = "postgres_exporter"  // prometheus-community/postgres_exporter
	ProviderNodeExporter      Provider = "node_exporter"      // prometheus/node_exporter
	ProviderPgBouncerExporter Provider = "pgbouncer_exporter" // prometheus-community/pgbouncer_exporter
	ProviderNone              Provider = "none"               // role disabled
)

// Role is the responsibility a provider fulfils for a target.
type Role string

const (
	RoleCore   Role = "core"   // PG internals
	RolePooler Role = "pooler" // connection pooler
	RoleHost   Role = "host"   // OS/host saturation
)

// Config is the global `health_score.metrics` configuration block.
type Config struct {
	Enabled    bool              `mapstructure:"enabled"`
	Datasource DatasourceConfig  `mapstructure:"datasource"`
	Baseline   BaselineConfig    `mapstructure:"baseline"`
	Dips       DipsConfig        `mapstructure:"dips"`
	Floor      FloorConfig       `mapstructure:"floor"`
	Providers  ProvidersConfig   `mapstructure:"providers_default"`
	Selectors  map[string]string `mapstructure:"selectors"` // selector-key -> Go-template
	Targets    []TargetMapping   `mapstructure:"targets"`

	// Datasources are extra VictoriaMetrics endpoints keyed by name; clusters,
	// discovery entries and targets[] bind to one by that name. "default" is
	// reserved for the Datasource block.
	Datasources map[string]NamedDatasource `mapstructure:"datasources"`

	// RoleLabel is the series label carrying the per-connection role/user name on
	// YC native role metrics (postgres_role_sessions / postgres_role_conn_limit).
	// Default "query_type". Used to drop service roles from role-connection
	// saturation so a busy exporter/migrator does not inflate the score.
	RoleLabel string `mapstructure:"role_label"`
	// ExcludeRoles lists role/user names dropped from per-role connection
	// saturation — service accounts, migrators — matched against RoleLabel with a
	// negative regex. Setting it replaces the default ["postgres_exporter"]; list
	// every role you want excluded (e.g. ["postgres_exporter", "migrator"]).
	ExcludeRoles []string `mapstructure:"exclude_roles"`

	// AutoMapDiscovered derives a label mapping for service-discovered clusters
	// that are not enumerated in Targets (default true). Only non-static
	// clusters qualify; a self-managed cluster without a target stays unmapped
	// and falls back to the SQL snapshot. A static Targets[] entry always wins.
	AutoMapDiscovered *bool `mapstructure:"auto_map_discovered"`
	// AutoMapStatic maps a static cluster absent from Targets when the default
	// core provider is postgres_exporter (default true).
	AutoMapStatic *bool `mapstructure:"auto_map_static"`
	// DiscoveryEnvLabel is the discovery Labels key whose value feeds the
	// {{.Env}} selector variable for auto-mapped targets (default "folder_id").
	DiscoveryEnvLabel string `mapstructure:"discovery_env_label"`
}

// autoMapEnabled reports whether discovered clusters absent from Targets should
// be auto-mapped. Unset (nil) defaults to true.
func (c Config) autoMapEnabled() bool {
	return c.AutoMapDiscovered == nil || *c.AutoMapDiscovered
}

// autoMapStaticEnabled applies only with postgres_exporter as the datasource's core.
func (c Config) autoMapStaticEnabled(ds string) bool {
	return (c.AutoMapStatic == nil || *c.AutoMapStatic) && c.providersFor(ds, nil).Core == ProviderPostgresExporter
}

// envLabelKey is the discovery label feeding {{.Env}} for auto-mapped targets.
func (c Config) envLabelKey() string {
	if c.DiscoveryEnvLabel == "" {
		return "folder_id"
	}

	return c.DiscoveryEnvLabel
}

// roleExclusion renders the label-matcher fragment dropping ExcludeRoles from
// per-role metrics, e.g. `,query_type!~"postgres_exporter|migrator"`. The leading
// comma lets callers append it inside an existing `{...}` selector; empty when
// nothing is excluded.
func (c Config) roleExclusion() string {
	if len(c.ExcludeRoles) == 0 {
		return ""
	}

	label := c.RoleLabel
	if label == "" {
		label = "query_type"
	}

	return fmt.Sprintf(`,%s!~"%s"`, label, strings.Join(c.ExcludeRoles, "|"))
}

// DatasourceConfig describes the TSDB endpoint.
type DatasourceConfig struct {
	URL     string        `mapstructure:"url"`
	Auth    AuthConfig    `mapstructure:"auth"`
	Timeout time.Duration `mapstructure:"timeout"`
	// MaxQueryBytes caps one glued query; keep it under vmselect -search.maxQueryLen.
	MaxQueryBytes  int `mapstructure:"max_query_bytes"`
	MaxConcurrency int `mapstructure:"max_concurrency"`
}

// DefaultDatasource names the Datasource block; an empty binding means it too.
const DefaultDatasource = "default"

// NamedDatasource is an extra datasource. Unset timeout and limits inherit the
// default datasource block; url and auth do not. An unset providers_default
// role inherits the global one when providers are chosen.
type NamedDatasource struct {
	DatasourceConfig `mapstructure:",squash"`
	Providers        ProvidersConfig `mapstructure:"providers_default"`
}

// datasourceNameRe keeps names lowercase: viper lowercases map keys, so a
// reference to "Prod" would silently miss the key "prod".
var datasourceNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

// AuthConfig holds datasource credentials. Treat token/password as secrets:
// prefer the *_from_env variants so they are injected from a Secret at runtime
// instead of being stored inline (e.g. in a ConfigMap). When both are set, the
// resolved env value wins.
type AuthConfig struct {
	Type            string `mapstructure:"type"` // none|bearer|basic
	Token           string `mapstructure:"token"`
	TokenFromEnv    string `mapstructure:"token_from_env"` // env var holding the bearer token
	Username        string `mapstructure:"username"`
	Password        string `mapstructure:"password"`
	PasswordFromEnv string `mapstructure:"password_from_env"` // env var holding the basic-auth password
}

// BaselineConfig tunes the seasonal baseline window.
type BaselineConfig struct {
	Window     time.Duration `mapstructure:"window"`
	MinHistory time.Duration `mapstructure:"min_history"`
	CacheTTL   time.Duration `mapstructure:"cache_ttl"`
}

// DipsConfig sets dip-detection thresholds.
type DipsConfig struct {
	ScorePoints   float64 `mapstructure:"score_points"`
	LatencyFactor float64 `mapstructure:"latency_factor"`
}

// FloorConfig calibrates metric-driven critical conditions.
type FloorConfig struct {
	WraparoundLeft int64 `mapstructure:"wraparound_left"` // xacts_left below -> critical
}

// ProvidersConfig assigns a provider to each role.
type ProvidersConfig struct {
	Core   Provider `mapstructure:"core"`
	Pooler Provider `mapstructure:"pooler"`
	Host   Provider `mapstructure:"host"`
}

// TargetMapping projects a Dasha (cluster, instance) onto datasource identifiers.
type TargetMapping struct {
	Cluster   string           `mapstructure:"cluster"`   // Dasha cluster name
	Instance  string           `mapstructure:"instance"`  // Dasha instance (host)
	Env       string           `mapstructure:"env"`       // -> cluster label
	Service   string           `mapstructure:"service"`   // -> service_id/resource_id/subcluster_name
	Host      string           `mapstructure:"host"`      // -> host label (full FQDN, join key)
	Container string           `mapstructure:"container"` // -> container label (pgSCV short FQDN)
	Providers *ProvidersConfig `mapstructure:"providers"` // per-target override

	// Datasource overrides the cluster's binding; "default" pins the target to
	// the Datasource block.
	Datasource string `mapstructure:"datasource"`
}

// Selector-key constants used in the Selectors template map.
const (
	SelectorPgSCV          = "pgscv"
	SelectorYCNativeHost   = "yc_native_host"
	SelectorYCNativePooler = "yc_native_pooler"
	SelectorPgBouncer      = "pgbouncer"
	SelectorPgSCVSystem    = "pgscv_system"

	SelectorPostgresExporter  = string(ProviderPostgresExporter)
	SelectorNodeExporter      = string(ProviderNodeExporter)
	SelectorPgBouncerExporter = string(ProviderPgBouncerExporter)
)

// exporterFallbackSelector matches any scrape port of the target host.
const exporterFallbackSelector = `instance=~"{{promre .Host}}(:[0-9]+)?"`

// Default returns the built-in defaults (feature disabled).
func Default() Config {
	return Config{
		Enabled: false,
		Datasource: DatasourceConfig{
			Timeout:        10 * time.Second,
			MaxQueryBytes:  14000,
			MaxConcurrency: 4,
		},
		Baseline: BaselineConfig{
			Window:     28 * 24 * time.Hour,
			MinHistory: 14 * 24 * time.Hour,
			CacheTTL:   30 * time.Minute,
		},
		Dips:         DipsConfig{ScorePoints: 10, LatencyFactor: 2.0},
		Floor:        FloorConfig{WraparoundLeft: 200_000_000},
		RoleLabel:    "query_type",
		ExcludeRoles: []string{"postgres_exporter"},
		Providers: ProvidersConfig{
			Core:   ProviderPgSCV,
			Pooler: ProviderYCNative,
			Host:   ProviderYCNative,
		},
		Selectors: map[string]string{
			SelectorPgSCV:          `cluster="{{.Env}}",service_id="{{.Service}}",container="{{.Container}}"`,
			SelectorYCNativeHost:   `cluster="{{.Env}}",resource_id="{{.Service}}"`,
			SelectorYCNativePooler: `cluster="{{.Env}}",subcluster_name="{{.Service}}"`,
			SelectorPgBouncer:      `cluster="{{.Env}}",service_id="{{.Service}}",container="{{.Container}}"`,
			SelectorPgSCVSystem:    `cluster="{{.Env}}",service_id="{{.Service}}",container="{{.Container}}"`,

			SelectorPostgresExporter:  exporterFallbackSelector,
			SelectorNodeExporter:      exporterFallbackSelector,
			SelectorPgBouncerExporter: exporterFallbackSelector,
		},
	}
}

// WithDefaults returns a copy with zero-valued fields filled from Default(),
// including any selector keys missing from a partial override map (mapstructure
// replaces maps wholesale, so a user overriding one selector would otherwise
// drop the rest).
func (c Config) WithDefaults() Config {
	d := Default()

	if c.Datasource.Timeout <= 0 {
		c.Datasource.Timeout = d.Datasource.Timeout
	}

	if c.Datasource.MaxQueryBytes <= 0 {
		c.Datasource.MaxQueryBytes = d.Datasource.MaxQueryBytes
	}

	if c.Datasource.MaxConcurrency <= 0 {
		c.Datasource.MaxConcurrency = d.Datasource.MaxConcurrency
	}

	if c.Baseline.Window <= 0 {
		c.Baseline.Window = d.Baseline.Window
	}

	if c.Baseline.MinHistory <= 0 {
		c.Baseline.MinHistory = d.Baseline.MinHistory
	}

	if c.Baseline.CacheTTL <= 0 {
		c.Baseline.CacheTTL = d.Baseline.CacheTTL
	}

	if c.Dips.ScorePoints <= 0 {
		c.Dips.ScorePoints = d.Dips.ScorePoints
	}

	if c.Dips.LatencyFactor <= 0 {
		c.Dips.LatencyFactor = d.Dips.LatencyFactor
	}

	if c.Floor.WraparoundLeft <= 0 {
		c.Floor.WraparoundLeft = d.Floor.WraparoundLeft
	}

	if c.RoleLabel == "" {
		c.RoleLabel = d.RoleLabel
	}

	// nil = unset (inherit default); an explicit empty list disables exclusion.
	if c.ExcludeRoles == nil {
		c.ExcludeRoles = d.ExcludeRoles
	}

	if c.Providers.Core == "" {
		c.Providers.Core = d.Providers.Core
	}

	if c.Providers.Pooler == "" {
		c.Providers.Pooler = d.Providers.Pooler
	}

	if c.Providers.Host == "" {
		c.Providers.Host = d.Providers.Host
	}

	if c.Selectors == nil {
		c.Selectors = map[string]string{}
	}

	if c.Datasources != nil {
		named := make(map[string]NamedDatasource, len(c.Datasources))

		for name, ds := range c.Datasources {
			if ds.Timeout <= 0 {
				ds.Timeout = c.Datasource.Timeout
			}

			if ds.MaxQueryBytes <= 0 {
				ds.MaxQueryBytes = c.Datasource.MaxQueryBytes
			}

			if ds.MaxConcurrency <= 0 {
				ds.MaxConcurrency = c.Datasource.MaxConcurrency
			}

			named[name] = ds
		}

		c.Datasources = named
	}

	for k, v := range d.Selectors {
		if c.Selectors[k] == "" {
			c.Selectors[k] = v
		}
	}

	return c
}

// ErrInvalidConfig is returned when the enabled config is missing required fields.
var ErrInvalidConfig = errors.New("invalid metrics config")

// Validate checks the configuration. A disabled config is always valid.
func (c Config) Validate() error {
	if !c.Enabled {
		return nil
	}

	if c.Datasource.URL == "" {
		return fmt.Errorf("%w: datasource.url is required when enabled", ErrInvalidConfig)
	}

	if c.Baseline.Window <= 0 || c.Baseline.MinHistory <= 0 || c.Baseline.MinHistory > c.Baseline.Window {
		return fmt.Errorf("%w: baseline window/min_history out of range", ErrInvalidConfig)
	}

	if c.Baseline.CacheTTL < time.Minute {
		return fmt.Errorf("%w: baseline.cache_ttl must be at least 1m", ErrInvalidConfig)
	}

	if err := validateLimits("datasource", c.Datasource); err != nil {
		return err
	}

	for _, k := range []string{SelectorPgSCV, SelectorYCNativeHost, SelectorYCNativePooler, SelectorPgBouncer} {
		if c.Selectors[k] == "" {
			return fmt.Errorf("%w: selectors[%s] is empty", ErrInvalidConfig, k)
		}
	}

	if err := c.validateProviders(); err != nil {
		return err
	}

	if err := validateAuth("datasource.auth", c.Datasource.Auth); err != nil {
		return err
	}

	if err := c.validateDatasources(); err != nil {
		return err
	}

	return c.validateTargetBindings()
}

func validateLimits(path string, d DatasourceConfig) error {
	if d.MaxQueryBytes < 1024 {
		return fmt.Errorf("%w: %s.max_query_bytes must be at least 1024", ErrInvalidConfig, path)
	}

	if d.MaxConcurrency < 1 {
		return fmt.Errorf("%w: %s.max_concurrency must be at least 1", ErrInvalidConfig, path)
	}

	return nil
}

func validateAuth(path string, a AuthConfig) error {
	switch a.Type {
	case "", "none":
	case "bearer":
		if a.Token == "" && a.TokenFromEnv == "" {
			return fmt.Errorf("%w: %s.token (or token_from_env) is required for bearer auth", ErrInvalidConfig, path)
		}
	case "basic":
		if a.Username == "" || (a.Password == "" && a.PasswordFromEnv == "") {
			return fmt.Errorf("%w: %s.username and password (or password_from_env) are required for basic auth", ErrInvalidConfig, path)
		}
	default:
		return fmt.Errorf("%w: %s.type %q (want none|bearer|basic)", ErrInvalidConfig, path, a.Type)
	}

	return nil
}

func (c Config) validateDatasources() error {
	for _, name := range slices.Sorted(maps.Keys(c.Datasources)) {
		ds := c.Datasources[name]
		path := "datasources." + name

		if name == DefaultDatasource {
			return fmt.Errorf("%w: %s: name is reserved for the datasource block", ErrInvalidConfig, path)
		}

		if !datasourceNameRe.MatchString(name) {
			return fmt.Errorf("%w: %s: name must match %s", ErrInvalidConfig, path, datasourceNameRe)
		}

		if ds.URL == "" {
			return fmt.Errorf("%w: %s.url is required", ErrInvalidConfig, path)
		}

		if err := validateLimits(path, ds.DatasourceConfig); err != nil {
			return err
		}

		if err := validateAuth(path+".auth", ds.Auth); err != nil {
			return err
		}

		if err := checkProviders(path+".providers_default", ds.Providers); err != nil {
			return err
		}
	}

	return nil
}

func (c Config) validateTargetBindings() error {
	for i := range c.Targets {
		t := &c.Targets[i]
		if !c.HasDatasource(t.Datasource) {
			return fmt.Errorf("%w: targets[%d] (%s/%s): %s", ErrInvalidConfig, i, t.Cluster, t.Instance,
				UndefinedDatasource("datasource", t.Datasource))
		}
	}

	return nil
}

// HasDatasource reports whether a binding resolves: empty and "default" name
// the Datasource block, anything else must be a key of Datasources.
func (c Config) HasDatasource(name string) bool {
	if name == "" || name == DefaultDatasource {
		return true
	}

	_, ok := c.Datasources[name]

	return ok
}

// UndefinedDatasource is the text of a binding to a datasource that does not exist.
func UndefinedDatasource(field, name string) string {
	return fmt.Sprintf("%s %q is not defined in health_score.metrics.datasources", field, name)
}

// exporterRoles lists the roles each stock-exporter provider (and none) may
// fill. Older providers are not listed and stay accepted in any role.
var exporterRoles = map[Provider][]Role{
	ProviderPostgresExporter:  {RoleCore},
	ProviderNodeExporter:      {RoleHost},
	ProviderPgBouncerExporter: {RolePooler},
	ProviderNone:              {RolePooler, RoleHost},
}

var legacyProviders = []Provider{ProviderPgSCV, ProviderYCNative, ProviderPgBouncer, ProviderPgSCVSystem}

func (c Config) validateProviders() error {
	if err := checkProviders("providers_default", c.Providers); err != nil {
		return err
	}

	for i := range c.Targets {
		if p := c.Targets[i].Providers; p != nil {
			if err := checkProviders(fmt.Sprintf("targets[%d].providers", i), *p); err != nil {
				return err
			}
		}
	}

	return nil
}

// checkProviders validates each set role; an empty value inherits the default.
func checkProviders(path string, p ProvidersConfig) error {
	for _, rp := range []struct {
		role     Role
		provider Provider
	}{{RoleCore, p.Core}, {RolePooler, p.Pooler}, {RoleHost, p.Host}} {
		if rp.provider == "" || slices.Contains(legacyProviders, rp.provider) {
			continue
		}

		roles, known := exporterRoles[rp.provider]
		if !known {
			return fmt.Errorf("%w: %s.%s: unknown provider %q", ErrInvalidConfig, path, rp.role, rp.provider)
		}

		if !slices.Contains(roles, rp.role) {
			return fmt.Errorf("%w: %s.%s: provider %q cannot serve this role", ErrInvalidConfig, path, rp.role, rp.provider)
		}
	}

	return nil
}

// datasourceNames lists "default" first, then the named datasources sorted.
func (c Config) datasourceNames() []string {
	return append([]string{DefaultDatasource}, slices.Sorted(maps.Keys(c.Datasources))...)
}

// datasourceConfig returns the endpoint block of datasource name; an unknown
// name gets the default block.
func (c Config) datasourceConfig(name string) DatasourceConfig {
	if ds, ok := c.Datasources[name]; ok {
		return ds.DatasourceConfig
	}

	return c.Datasource
}

// providersFor returns the effective role->provider mapping for a target on
// datasource ds: global default, then the datasource's providers_default, then
// the per-target override, each applied per role.
func (c Config) providersFor(ds string, t *TargetMapping) ProvidersConfig {
	p := c.Providers
	if named, ok := c.Datasources[ds]; ok {
		p = overrideProviders(p, named.Providers)
	}

	if t != nil && t.Providers != nil {
		p = overrideProviders(p, *t.Providers)
	}

	return p
}

func overrideProviders(p, o ProvidersConfig) ProvidersConfig {
	if o.Core != "" {
		p.Core = o.Core
	}

	if o.Pooler != "" {
		p.Pooler = o.Pooler
	}

	if o.Host != "" {
		p.Host = o.Host
	}

	return p
}
