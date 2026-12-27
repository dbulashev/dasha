package config

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-viper/mapstructure/v2"

	"github.com/dbulashev/dasha/internal/activity"
	"github.com/dbulashev/dasha/internal/indexadvisor"
	"github.com/dbulashev/dasha/internal/logs/stream"
	"github.com/dbulashev/dasha/internal/metrics"
	"github.com/dbulashev/dasha/internal/schemalint"
)

var (
	errTokenRequired  = errors.New("auth.mode=token requires at least one token")
	errOIDCRequired   = errors.New("auth.mode=oidc requires oidc section")
	errOIDCIncomplete = errors.New("oidc requires issuer_url and client_id")
	errDenyUnmapped   = errors.New("oidc.deny_unmapped requires oidc.role_mapping")
)

type AuthMode string

const (
	AuthModeNone  AuthMode = "none"
	AuthModeToken AuthMode = "token"
	AuthModeOIDC  AuthMode = "oidc"
)

const (
	RoleAdmin  = "admin"
	RoleViewer = "viewer"
)

type AuthToken struct {
	Name         string `mapstructure:"name"`
	Token        string `mapstructure:"token"`
	TokenFromEnv string `mapstructure:"token_from_env"`
	Role         string `mapstructure:"role"` // default: "viewer"
}

type OIDCConfig struct {
	IssuerURL           string            `mapstructure:"issuer_url"`
	ClientID            string            `mapstructure:"client_id"`
	ClientSecret        string            `mapstructure:"client_secret"`
	ClientSecretFromEnv string            `mapstructure:"client_secret_from_env"`
	Scopes              []string          `mapstructure:"scopes"`
	RedirectURL         string            `mapstructure:"redirect_url"`
	RoleClaim           string            `mapstructure:"role_claim"`   // default: "realm_access.roles"
	RoleMapping         map[string]string `mapstructure:"role_mapping"` // e.g. {"dba_team": "admin", "dev_team": "viewer"}
	DenyUnmapped        bool              `mapstructure:"deny_unmapped"`
}

type RateLimitConfig struct {
	RequestsPerSecond float64 `mapstructure:"requests_per_second"` // 0 = disabled
	Burst             int     `mapstructure:"burst"`
}

type AuthConfig struct {
	Mode                AuthMode         `mapstructure:"mode"` // default: "none"
	Tokens              []AuthToken      `mapstructure:"tokens"`
	OIDC                *OIDCConfig      `mapstructure:"oidc"`
	CookieSecret        string           `mapstructure:"cookie_secret"`
	CookieSecretFromEnv string           `mapstructure:"cookie_secret_from_env"`
	CookieMaxAge        int              `mapstructure:"cookie_max_age"` // seconds, default: 86400
	RequireHTTPS        bool             `mapstructure:"require_https"`
	RateLimit           *RateLimitConfig `mapstructure:"rate_limit"`

	// Who may manage personal access tokens: "admin" (default) or "viewer" (any OIDC user).
	PATMinRole string `mapstructure:"pat_min_role"`
}

func (a *AuthConfig) Validate() error {
	switch a.PATMinRole {
	case "":
		a.PATMinRole = RoleAdmin
	case RoleViewer, RoleAdmin:
	default:
		return fmt.Errorf("unknown auth.pat_min_role: %q (want admin or viewer)", a.PATMinRole)
	}

	switch a.Mode {
	case AuthModeNone, "":
		return nil
	case AuthModeToken:
		if len(a.Tokens) == 0 {
			return errTokenRequired
		}
	case AuthModeOIDC:
		if a.OIDC == nil {
			return errOIDCRequired
		}

		if a.OIDC.IssuerURL == "" || a.OIDC.ClientID == "" {
			return errOIDCIncomplete
		}

		if a.OIDC.DenyUnmapped && len(a.OIDC.RoleMapping) == 0 {
			return errDenyUnmapped
		}
	default:
		return fmt.Errorf("unknown auth.mode: %q", a.Mode)
	}

	return nil
}

type Database string

func (d Database) String() string {
	return string(d)
}

type Host string

func (h Host) String() string {
	return string(h)
}

type ClusterName string

func (n ClusterName) String() string {
	return string(n)
}

type Cluster struct {
	Name            ClusterName
	UserName        string
	Password        string
	PasswordFromEnv string `mapstructure:"password_from_env"`
	Port            string
	Databases       []Database
	Hosts           []Host

	// HostMeta is keyed by an entry of Hosts; static clusters leave it nil.
	HostMeta map[Host]HostMeta `mapstructure:"-"`

	// Extended attributes for service discovery.
	Source     string            `mapstructure:"source"`
	ProviderID string            `mapstructure:"provider_id"`
	Labels     map[string]string `mapstructure:"labels"`

	// Entry in log_search.sources; empty falls back to the default source, then
	// to the implicit binding of a discovery provider.
	LogSource string `mapstructure:"log_source"`

	// Entry in health_score.metrics.datasources; empty means the default.
	// Discovered clusters get it from their discovery entry.
	MetricsDatasource string `mapstructure:"metrics_datasource"`
}

type HostMeta struct {
	Address string // address to connect to; empty: the host name itself
	Port    string // overrides Cluster.Port for this host
	Alias   string // display name, e.g. the Patroni member name
}

const SourceYandexMDB = "yandex-mdb"

// Databases are discovered by querying the cluster itself.
const SourcePostgres = "postgres"

const SourcePatroni = "patroni"

const (
	LabelPatroniDCS       = "patroni.dcs"
	LabelPatroniNamespace = "patroni.namespace"
	LabelPatroniScope     = "patroni.scope" // scope name without the entry prefix
	// Cluster a Patroni standby cluster replicates from.
	LabelPatroniStandbyOf = "patroni.standby_of"
)

// Fields are regular expressions.
type DiscoveryClusterFilter struct {
	Name        string  `mapstructure:"name"`
	Db          *string `mapstructure:"db"`
	ExcludeName *string `mapstructure:"exclude_name"`
	ExcludeDb   *string `mapstructure:"exclude_db"`
}

type YandexMDBConfig struct {
	AuthorizedKey   string                   `mapstructure:"authorized_key"`
	FolderID        string                   `mapstructure:"folder_id"`
	User            string                   `mapstructure:"user"`
	Password        string                   `mapstructure:"password"`
	PasswordFromEnv string                   `mapstructure:"password_from_env"`
	RefreshInterval time.Duration            `mapstructure:"refresh_interval"` // bare number: minutes
	Clusters        []DiscoveryClusterFilter `mapstructure:"clusters"`
}

// Config stays raw: each discovery type decodes it into its own struct via
// DecodeDiscoveryConfig.
type DiscoveryEntry struct {
	Type string `mapstructure:"type"`

	// Beside type, not in config: each provider decodes config into its own
	// struct and would warn about the extra key.
	MetricsDatasource string         `mapstructure:"metrics_datasource"`
	Config            map[string]any `mapstructure:"config"`
}

// Decoder settings mirror viper's, including weak typing (`port: 5432` into a
// string field). A bare number for a time.Duration means minutes.
//
// Unknown keys are returned, not rejected: a stale key must keep working, but a
// typo (`excludedb` silently widens what is monitored) deserves a warning.
func DecodeDiscoveryConfig[T any](raw map[string]any) (T, []string, error) {
	var (
		out      T
		metadata mapstructure.Metadata
	)

	decoder, err := mapstructure.NewDecoder(&mapstructure.DecoderConfig{ //nolint:exhaustruct
		Result:           &out,
		Metadata:         &metadata,
		WeaklyTypedInput: true,
		DecodeHook: mapstructure.ComposeDecodeHookFunc(
			minutesHook,
			mapstructure.StringToTimeDurationHookFunc(),
			mapstructure.StringToSliceHookFunc(","),
		),
	})
	if err != nil {
		return out, nil, fmt.Errorf("new decoder: %w", err)
	}

	if err := decoder.Decode(raw); err != nil {
		return out, nil, fmt.Errorf("decode discovery config: %w", err)
	}

	// Sorted so the warning reads the same on every start.
	slices.Sort(metadata.Unused)

	return out, metadata.Unused, nil
}

type LogSearchConfig struct {
	MaxScan        int `mapstructure:"max_scan"`        // max records scanned per search; default 5000
	MaxPageSize    int `mapstructure:"max_page_size"`   // upper bound for page_size; default 1000
	TimeoutSeconds int `mapstructure:"timeout_seconds"` // upstream read timeout; default 30
	// Hands message, database and user filters to the store; defaults to true.
	Pushdown *bool `mapstructure:"pushdown"`

	// Throttle GET /api/logs per user (per IP when anonymous). Unset = built-in
	// defaults; requests_per_second <= 0 disables the limit.
	RateLimit      *RateLimitConfig `mapstructure:"rate_limit"`
	AdminRateLimit *RateLimitConfig `mapstructure:"admin_rate_limit"`

	DefaultSource string `mapstructure:"default_source"`
	// Keyed by the name a cluster references in log_source.
	Sources map[string]LogSourceConfig `mapstructure:"sources"`
}

func (c LogSearchConfig) PushdownEnabled() bool { return c.Pushdown == nil || *c.Pushdown }

const (
	LogSourceTypeOpenSearch   = "opensearch" // also Elasticsearch
	LogSourceTypeVictoriaLogs = "victorialogs"
)

// Stream names the log API serves; a source may declare no others.
const (
	LogStreamPostgreSQL = stream.PostgreSQL
	LogStreamPooler     = stream.Pooler
)

type LogSourceConfig struct {
	Type      string              `mapstructure:"type"`
	Addresses []string            `mapstructure:"addresses"`
	Auth      LogSourceAuthConfig `mapstructure:"auth"`
	TLS       LogSourceTLSConfig  `mapstructure:"tls"`
	// VictoriaLogs tenant; the zero value is tenant 0/0.
	Tenant LogSourceTenantConfig `mapstructure:"tenant"`
	// Records per upstream request; default 1000.
	BatchSize int `mapstructure:"batch_size"`
	// Ids a cursor carries for one timestamp before pagination stops and the
	// result is marked partial; default 10000, 1000 for VictoriaLogs.
	MaxBoundaryIDs int `mapstructure:"max_boundary_ids"`
	// Override the global log search limits.
	RateLimit      *RateLimitConfig           `mapstructure:"rate_limit"`
	AdminRateLimit *RateLimitConfig           `mapstructure:"admin_rate_limit"`
	Streams        map[string]LogStreamConfig `mapstructure:"streams"`
}

const (
	LogAuthNone   = "none"
	LogAuthBasic  = "basic"
	LogAuthAPIKey = "api_key"
	LogAuthBearer = "bearer"
)

type LogSourceAuthConfig struct {
	Kind            string `mapstructure:"kind"` // none|basic|api_key|bearer
	User            string `mapstructure:"user"`
	Password        string `mapstructure:"password"`
	PasswordFromEnv string `mapstructure:"password_from_env"`
	APIKey          string `mapstructure:"api_key"`
	APIKeyFromEnv   string `mapstructure:"api_key_from_env"`
	Token           string `mapstructure:"token"`
	TokenFromEnv    string `mapstructure:"token_from_env"`
}

type LogSourceTenantConfig struct {
	AccountID int `mapstructure:"account_id"`
	ProjectID int `mapstructure:"project_id"`
}

type LogSourceTLSConfig struct {
	CAFile             string `mapstructure:"ca_file"`
	InsecureSkipVerify bool   `mapstructure:"insecure_skip_verify"`
}

// Index, selector, stream selector and query accept the {{ .Cluster }} substitution.
type LogStreamConfig struct {
	// OpenSearch index pattern.
	Index string `mapstructure:"index"`
	// VictoriaLogs log stream filter, {field="value"}.
	StreamSelector map[string]string `mapstructure:"stream_selector"`
	// Extra LogsQL expression ANDed to the VictoriaLogs filter.
	Query    string            `mapstructure:"query"`
	Selector map[string]string `mapstructure:"selector"`
	FieldMap LogFieldMapConfig `mapstructure:"field_map"`
}

// A preset fills the fields of a known log format; any field set here overrides it.
type LogFieldMapConfig struct {
	Preset    string `mapstructure:"preset"`
	Timestamp string `mapstructure:"timestamp"`
	Severity  string `mapstructure:"severity"`
	Text      string `mapstructure:"text"`
	Host      string `mapstructure:"host"`
	Database  string `mapstructure:"database"`
	User      string `mapstructure:"user"`
	PID       string `mapstructure:"pid"`
	QueryID   string `mapstructure:"query_id"`
	SQLState  string `mapstructure:"sql_state"`
	Context   string `mapstructure:"context"`
	// Free-text fields sanitized before they leave the backend.
	Mask []string `mapstructure:"mask"`
	// Field an exact-match filter must use when the store indexes this one as
	// analyzed text, e.g. error_severity: error_severity.keyword.
	KeywordFields map[string]string `mapstructure:"keyword_fields"`
	// Overrides the preset's accepted severity values.
	Severities []string `mapstructure:"severities"`
	// exact or suffix; suffix matches a short host name against an FQDN in the index.
	HostMatch string `mapstructure:"host_match"`
}

const (
	DefaultLogSearchMaxScan        = 5000
	DefaultLogSearchMaxPageSize    = 1000
	DefaultLogSearchTimeoutSeconds = 30
	DefaultLogSourceBatchSize      = 1000
	DefaultLogSourceMaxBoundaryIDs = 10000
	// Lower: a VictoriaLogs record has no id, so the cursor carries content
	// hashes in a query parameter.
	DefaultVictoriaLogsMaxBoundaryIDs = 1000
)

var (
	DefaultLogSearchRateLimit      = RateLimitConfig{RequestsPerSecond: 1.0 / 30, Burst: 10}
	DefaultLogSearchAdminRateLimit = RateLimitConfig{RequestsPerSecond: 1.0 / 5, Burst: 20}
)

func (c LogSearchConfig) WithDefaults() LogSearchConfig {
	if c.MaxScan <= 0 {
		c.MaxScan = DefaultLogSearchMaxScan
	}

	if c.MaxPageSize <= 0 {
		c.MaxPageSize = DefaultLogSearchMaxPageSize
	}

	if c.TimeoutSeconds <= 0 {
		c.TimeoutSeconds = DefaultLogSearchTimeoutSeconds
	}

	if c.RateLimit == nil {
		rl := DefaultLogSearchRateLimit
		c.RateLimit = &rl
	}

	if c.AdminRateLimit == nil {
		rl := DefaultLogSearchAdminRateLimit
		c.AdminRateLimit = &rl
	}

	if len(c.Sources) > 0 {
		sources := make(map[string]LogSourceConfig, len(c.Sources))
		for name, src := range c.Sources {
			sources[name] = src.withDefaults(c)
		}

		c.Sources = sources
	}

	return c
}

func (s LogSourceConfig) withDefaults(parent LogSearchConfig) LogSourceConfig {
	if s.BatchSize <= 0 {
		s.BatchSize = DefaultLogSourceBatchSize
	}

	if s.MaxBoundaryIDs <= 0 {
		s.MaxBoundaryIDs = DefaultLogSourceMaxBoundaryIDs
		if s.Type == LogSourceTypeVictoriaLogs {
			s.MaxBoundaryIDs = DefaultVictoriaLogsMaxBoundaryIDs
		}
	}

	if s.RateLimit == nil {
		rl := *parent.RateLimit
		s.RateLimit = &rl
	}

	if s.AdminRateLimit == nil {
		rl := *parent.AdminRateLimit
		s.AdminRateLimit = &rl
	}

	if s.Auth.Kind == "" {
		s.Auth.Kind = LogAuthNone
	}

	if len(s.Streams) > 0 {
		streams := make(map[string]LogStreamConfig, len(s.Streams))
		for name, sc := range s.Streams {
			sc.Query = strings.TrimSpace(sc.Query)
			streams[name] = sc
		}

		s.Streams = streams
	}

	return s
}

// Runs after *_from_env is resolved, so a missing secret fails here instead of
// as a 502 on the first search. Field maps are validated by the source registry,
// which owns the presets.
func (c LogSearchConfig) Validate(clusters []Cluster) error {
	if c.DefaultSource != "" {
		if _, ok := c.Sources[c.DefaultSource]; !ok {
			return fmt.Errorf("default_source %q is not defined in sources", c.DefaultSource)
		}
	}

	for _, name := range slices.Sorted(maps.Keys(c.Sources)) {
		if err := validateLogSource(name, c.Sources[name]); err != nil {
			return err
		}
	}

	for _, cl := range clusters {
		if cl.LogSource == "" || cl.LogSource == SourceYandexMDB {
			continue
		}

		if _, ok := c.Sources[cl.LogSource]; !ok {
			return fmt.Errorf("clusters.%s: log_source %q is not defined in log_search.sources",
				cl.Name, cl.LogSource)
		}
	}

	return nil
}

func validateLogSource(name string, src LogSourceConfig) error {
	// A source under this name would silently replace the built-in one in the registry.
	if name == SourceYandexMDB {
		return fmt.Errorf("sources.%s: name is reserved for the built-in source", name)
	}

	if len(src.Addresses) == 0 {
		return fmt.Errorf("sources.%s: addresses must not be empty", name)
	}

	if len(src.Streams) == 0 {
		return fmt.Errorf("sources.%s: at least one stream must be configured", name)
	}

	if err := src.Auth.validate(name); err != nil {
		return err
	}

	if src.Auth.Kind != LogAuthNone {
		for _, addr := range src.Addresses {
			if !strings.HasPrefix(strings.ToLower(addr), "https://") {
				return fmt.Errorf("sources.%s: address %q must use https with auth.kind %q", name, addr, src.Auth.Kind)
			}
		}

		if src.TLS.InsecureSkipVerify {
			return fmt.Errorf("sources.%s: auth.kind %q must not be combined with tls.insecure_skip_verify",
				name, src.Auth.Kind)
		}
	}

	for _, stream := range slices.Sorted(maps.Keys(src.Streams)) {
		if stream != LogStreamPostgreSQL && stream != LogStreamPooler {
			return fmt.Errorf("sources.%s.streams.%s: unknown stream (want %s|%s)",
				name, stream, LogStreamPostgreSQL, LogStreamPooler)
		}
	}

	switch src.Type {
	case LogSourceTypeOpenSearch:
		return validateOpenSearchSource(name, src)
	case LogSourceTypeVictoriaLogs:
		return validateVictoriaLogsSource(name, src)
	default:
		return fmt.Errorf("sources.%s: unknown type %q (want %s|%s)",
			name, src.Type, LogSourceTypeOpenSearch, LogSourceTypeVictoriaLogs)
	}
}

func validateOpenSearchSource(name string, src LogSourceConfig) error {
	for _, stream := range slices.Sorted(maps.Keys(src.Streams)) {
		sc := src.Streams[stream]

		if sc.Index == "" {
			return fmt.Errorf("sources.%s.streams.%s: index must not be empty", name, stream)
		}

		if sc.Query != "" || len(sc.StreamSelector) > 0 {
			return fmt.Errorf("sources.%s.streams.%s: query and stream_selector belong to type %s",
				name, stream, LogSourceTypeVictoriaLogs)
		}
	}

	return nil
}

func validateVictoriaLogsSource(name string, src LogSourceConfig) error {
	for _, stream := range slices.Sorted(maps.Keys(src.Streams)) {
		sc := src.Streams[stream]

		if sc.Index != "" {
			return fmt.Errorf("sources.%s.streams.%s: index belongs to type %s",
				name, stream, LogSourceTypeOpenSearch)
		}

		// A stream without a filter serves the logs of the whole fleet under
		// the name of one cluster.
		if strings.TrimSpace(sc.Query) == "" && len(sc.Selector) == 0 && len(sc.StreamSelector) == 0 {
			return fmt.Errorf("sources.%s.streams.%s: one of query, selector or stream_selector must be set",
				name, stream)
		}
	}

	return nil
}

func (a LogSourceAuthConfig) validate(name string) error {
	switch a.Kind {
	case LogAuthNone:
		return nil
	case LogAuthBasic:
		if a.User == "" {
			return fmt.Errorf("sources.%s: auth.kind %q requires auth.user", name, a.Kind)
		}

		if a.Password == "" {
			return fmt.Errorf("sources.%s: auth.kind %q requires auth.password (or a %s that is set)",
				name, a.Kind, cmp.Or(a.PasswordFromEnv, "password_from_env"))
		}
	case LogAuthAPIKey:
		if a.APIKey == "" {
			return fmt.Errorf("sources.%s: auth.kind %q requires auth.api_key (or a %s that is set)",
				name, a.Kind, cmp.Or(a.APIKeyFromEnv, "api_key_from_env"))
		}
	case LogAuthBearer:
		if a.Token == "" {
			return fmt.Errorf("sources.%s: auth.kind %q requires auth.token (or a %s that is set)",
				name, a.Kind, cmp.Or(a.TokenFromEnv, "token_from_env"))
		}
	default:
		return fmt.Errorf("sources.%s: unknown auth.kind %q (want none|basic|api_key|bearer)", name, a.Kind)
	}

	return nil
}

const (
	DefaultLogInsightsMaxRecords   = 50000
	DefaultLogInsightsMaxBytes     = 64 << 20
	DefaultLogInsightsMaxPlanBytes = 2 << 20
	DefaultLogInsightsMaxPlans     = 5000
)

// One comparison costs two reads of a foreign log store.
var DefaultLogInsightsCompareRateLimit = RateLimitConfig{RequestsPerSecond: 1.0 / 60, Burst: 3}

// The upstream timeout and the rate limits come from log_search.
type LogInsightsConfig struct {
	// Defaults to true.
	Enabled    *bool `mapstructure:"enabled"`
	MaxRecords int   `mapstructure:"max_records"`
	MaxBytes   int64 `mapstructure:"max_bytes"`
	// A larger plan record is counted as not parsed and charged to MaxBytes
	// only up to this size.
	MaxPlanBytes int `mapstructure:"max_plan_bytes"`
	MaxPlans     int `mapstructure:"max_plans"`
	// Throttles GET /api/logs/plans/compare. Unset = built-in default;
	// requests_per_second <= 0 disables it.
	CompareRateLimit *RateLimitConfig `mapstructure:"compare_rate_limit"`
	// Lets the index advisor report scan the logs for its candidates' plans. Off
	// by default: it makes the report depend on a log store that is not Dasha's.
	IndexAdvisorEvidence bool `mapstructure:"index_advisor_evidence"`
}

func (c LogInsightsConfig) IsEnabled() bool { return c.Enabled == nil || *c.Enabled }

func (c LogInsightsConfig) WithDefaults() LogInsightsConfig {
	if c.MaxRecords <= 0 {
		c.MaxRecords = DefaultLogInsightsMaxRecords
	}

	if c.MaxBytes <= 0 {
		c.MaxBytes = DefaultLogInsightsMaxBytes
	}

	if c.MaxPlanBytes <= 0 {
		c.MaxPlanBytes = DefaultLogInsightsMaxPlanBytes
	}

	if c.MaxPlans <= 0 {
		c.MaxPlans = DefaultLogInsightsMaxPlans
	}

	if c.CompareRateLimit == nil {
		rl := DefaultLogInsightsCompareRateLimit
		c.CompareRateLimit = &rl
	}

	return c
}

type StorageConfig struct {
	// DML only; in hardened installs this role has no DDL privileges.
	DSN        string `mapstructure:"dsn"`
	DSNFromEnv string `mapstructure:"dsn_from_env"`

	// DDL role for migrations and daily partition creation; empty falls back to DSN.
	DSNMigration        string `mapstructure:"dsn_migration"`
	DSNMigrationFromEnv string `mapstructure:"dsn_migration_from_env"`

	// Advisory-lock election among autosnapshot replicas. Off by default: the
	// session-level lock needs a long-lived dedicated connection, which
	// transaction-pooling proxies (PgBouncer in transaction mode) do not provide.
	LeaderElection bool `mapstructure:"leader_election"`
}

func (s *StorageConfig) Enabled() bool {
	return s.DSN != ""
}

func (s *StorageConfig) MigrationDSN() string {
	if s.DSNMigration != "" {
		return s.DSNMigration
	}

	return s.DSN
}

type Config struct {
	// External URL prefix; an empty string means root.
	BasePath  string                    `mapstructure:"base_path"`
	Debug     bool                      `mapstructure:"debug"`
	Clusters  []Cluster                 `mapstructure:"clusters"`
	Discovery map[string]DiscoveryEntry `mapstructure:"discovery"`
	Auth      AuthConfig                `mapstructure:"auth"`
	Storage   StorageConfig             `mapstructure:"storage"`

	// Replaces pg_catalog.pg_stats when the role cannot read it but a DBA exposed
	// a view, e.g. "monitoring.pg_stats".
	PgStatsView string `mapstructure:"pg_stats_view"`

	EnableQueryStatsReset bool `mapstructure:"enable_query_stats_reset"`

	LogSearch LogSearchConfig `mapstructure:"log_search"`

	LogInsights LogInsightsConfig `mapstructure:"log_insights"`

	// Schema-qualified, no args; called instead of pg_stat_statements_reset(),
	// e.g. a SECURITY DEFINER wrapper when the role lacks EXECUTE on the original.
	PgssResetFunction string `mapstructure:"pgss_reset_function"`

	// One pool per host/database of monitored clusters. The storage pool is
	// tuned via storage.dsn query params (pool_max_conns, ...) instead.
	DBPool PoolConfig `mapstructure:"db_pool"`

	// Per-field override of DBPool for `dasha autosnapshot`; zero fields inherit.
	AutosnapshotDBPool PoolConfig `mapstructure:"autosnapshot_db_pool"`

	HealthScore HealthScoreConfig `mapstructure:"health_score"`

	SchemaLint schemalint.Config `mapstructure:"schema_lint"`

	IndexAdvisor indexadvisor.Config `mapstructure:"index_advisor"`

	Activity activity.Config `mapstructure:"activity"`

	PIICatalog PIICatalogConfig `mapstructure:"pii_catalog"`

	HTTPServer HTTPServerConfig `mapstructure:"http_server"`

	Telemetry TelemetryConfig `mapstructure:"telemetry"`
}

// Zero MaxConns/MaxConnIdleTime mean 4 / 2m rather than pgx's max(4,NumCPU) / 30m:
// one pool per (host,database) sits behind a per-user pooler. Zero
// MaxConnLifetime keeps pgx's 1h.
type PoolConfig struct {
	MaxConns        int32         `mapstructure:"max_conns"`
	MaxConnIdleTime time.Duration `mapstructure:"max_conn_idle_time"`
	MaxConnLifetime time.Duration `mapstructure:"max_conn_lifetime"`
}

func (c Config) EffectiveAutosnapshotPool() PoolConfig {
	p := c.DBPool

	if c.AutosnapshotDBPool.MaxConns != 0 {
		p.MaxConns = c.AutosnapshotDBPool.MaxConns
	}

	if c.AutosnapshotDBPool.MaxConnIdleTime != 0 {
		p.MaxConnIdleTime = c.AutosnapshotDBPool.MaxConnIdleTime
	}

	if c.AutosnapshotDBPool.MaxConnLifetime != 0 {
		p.MaxConnLifetime = c.AutosnapshotDBPool.MaxConnLifetime
	}

	return p
}

type HealthScoreConfig struct {
	// Databases of one instance read at once; 0 means the repository default (4).
	DatabaseConcurrency int            `mapstructure:"database_concurrency"`
	Fleet               FleetConfig    `mapstructure:"fleet"`
	Metrics             metrics.Config `mapstructure:"metrics"`
}

func (c HealthScoreConfig) Validate() error {
	if c.DatabaseConcurrency < 0 {
		return fmt.Errorf("database_concurrency must be >= 1, or 0 for the default, got %d", c.DatabaseConcurrency)
	}

	if err := c.Fleet.Validate(); err != nil {
		return fmt.Errorf("fleet: %w", err)
	}

	return nil
}

// Disabled metrics are not checked, like the rest of the block.
func (c HealthScoreConfig) ValidateBindings(clusters []Cluster, discovery map[string]DiscoveryEntry) error {
	if !c.Metrics.Enabled {
		return nil
	}

	for _, cl := range clusters {
		if !c.Metrics.HasDatasource(cl.MetricsDatasource) {
			return fmt.Errorf("clusters.%s: %s", cl.Name, metrics.UndefinedDatasource("metrics_datasource", cl.MetricsDatasource))
		}
	}

	for _, name := range slices.Sorted(maps.Keys(discovery)) {
		if ds := discovery[name].MetricsDatasource; !c.Metrics.HasDatasource(ds) {
			return fmt.Errorf("discovery.%s: %s", name, metrics.UndefinedDatasource("metrics_datasource", ds))
		}
	}

	return nil
}

const (
	DefaultFleetBudget              = 10 * time.Second
	MaxFleetBudget                  = 25 * time.Second // below the HTTP server's 30s write timeout
	DefaultFleetLimit               = 20
	MaxFleetLimit                   = 50
	DefaultFleetCandidateMargin     = 15
	DefaultFleetStickyTTL           = time.Hour
	DefaultFleetResultTTL           = time.Minute
	DefaultFleetSnapshotConcurrency = 8
	DefaultFleetInstanceTimeout     = 5 * time.Second
	DefaultFleetMaxComputations     = 4
)

// FleetConfig bounds the fleet-wide worst-instances overview.
type FleetConfig struct {
	Budget       time.Duration `mapstructure:"budget"`
	DefaultLimit int           `mapstructure:"default_limit"`
	// How many instances past MaxFleetLimit get an exact score on the estimate
	// alone; nil means the default, 0 is allowed.
	CandidateMargin     *int          `mapstructure:"candidate_margin"`
	StickyTTL           time.Duration `mapstructure:"sticky_ttl"`
	ResultTTL           time.Duration `mapstructure:"result_ttl"`
	SnapshotConcurrency int           `mapstructure:"snapshot_concurrency"`
	InstanceTimeout     time.Duration `mapstructure:"instance_timeout"`
	AllowExhaustive     bool          `mapstructure:"allow_exhaustive"`
	MaxComputations     int           `mapstructure:"max_computations"`
}

func (c FleetConfig) WithDefaults() FleetConfig {
	if c.Budget <= 0 {
		c.Budget = DefaultFleetBudget
	}

	if c.DefaultLimit <= 0 {
		c.DefaultLimit = DefaultFleetLimit
	}

	if c.CandidateMargin == nil {
		m := DefaultFleetCandidateMargin
		c.CandidateMargin = &m
	}

	if c.StickyTTL <= 0 {
		c.StickyTTL = DefaultFleetStickyTTL
	}

	if c.ResultTTL <= 0 {
		c.ResultTTL = DefaultFleetResultTTL
	}

	if c.SnapshotConcurrency <= 0 {
		c.SnapshotConcurrency = DefaultFleetSnapshotConcurrency
	}

	if c.InstanceTimeout <= 0 {
		c.InstanceTimeout = DefaultFleetInstanceTimeout
	}

	if c.MaxComputations <= 0 {
		c.MaxComputations = DefaultFleetMaxComputations
	}

	return c
}

func (c FleetConfig) Validate() error {
	c = c.WithDefaults()

	if c.Budget > MaxFleetBudget {
		return fmt.Errorf("budget must be <= %s, got %s", MaxFleetBudget, c.Budget)
	}

	if c.Budget <= c.InstanceTimeout {
		return fmt.Errorf("budget (%s) must exceed instance_timeout (%s)", c.Budget, c.InstanceTimeout)
	}

	if *c.CandidateMargin < 0 {
		return fmt.Errorf("candidate_margin must be >= 0, got %d", *c.CandidateMargin)
	}

	if c.DefaultLimit > MaxFleetLimit {
		return fmt.Errorf("default_limit must be <= %d, got %d", MaxFleetLimit, c.DefaultLimit)
	}

	return nil
}

type Clusters interface {
	Get(ctx context.Context) ([]Cluster, error)
	// Replaces one source's clusters; returns the names refused because a static
	// cluster or another source already holds them.
	UpdateSource(source string, discovered []Cluster) []string
}

// Discovered clusters are kept per discovery entry, so one source's refresh
// cannot drop what another published.
type ClustersFromConfig struct {
	mu         sync.RWMutex
	static     []Cluster
	discovered map[string][]Cluster
}

func NewClustersFromConfig(cfg Config) Clusters {
	for i := range cfg.Clusters {
		if cfg.Clusters[i].Source == "" {
			cfg.Clusters[i].Source = "static"
		}
	}

	return &ClustersFromConfig{ //nolint:exhaustruct
		static:     cfg.Clusters,
		discovered: make(map[string][]Cluster),
	}
}

func (c *ClustersFromConfig) Get(_ context.Context) ([]Cluster, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	total := len(c.static)
	for _, cls := range c.discovered {
		total += len(cls)
	}

	all := make([]Cluster, 0, total)
	all = append(all, c.static...)

	// Sources in sorted order: the cluster list reaches the API in this order,
	// so it must not depend on map iteration.
	for _, source := range slices.Sorted(maps.Keys(c.discovered)) {
		all = append(all, c.discovered[source]...)
	}

	return all, nil
}

func (c *ClustersFromConfig) Find(name ClusterName) (Cluster, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	for i := range c.static {
		if c.static[i].Name == name {
			return c.static[i], true
		}
	}

	for _, cls := range c.discovered {
		for i := range cls {
			if cls[i].Name == name {
				return cls[i], true
			}
		}
	}

	return Cluster{}, false
}

// Two clusters sharing a name would silently merge into one set of pools downstream.
func (c *ClustersFromConfig) UpdateSource(source string, discovered []Cluster) []string {
	c.mu.Lock()
	defer c.mu.Unlock()

	taken := make(map[ClusterName]bool, len(c.static))
	for i := range c.static {
		taken[c.static[i].Name] = true
	}

	for key, cls := range c.discovered {
		if key == source {
			continue
		}

		for i := range cls {
			taken[cls[i].Name] = true
		}
	}

	var rejected []string

	accepted := make([]Cluster, 0, len(discovered))

	for _, cl := range discovered {
		if taken[cl.Name] {
			rejected = append(rejected, cl.Name.String())

			continue
		}

		taken[cl.Name] = true

		accepted = append(accepted, cl)
	}

	if c.discovered == nil {
		c.discovered = make(map[string][]Cluster, 1)
	}

	c.discovered[source] = accepted

	return rejected
}
