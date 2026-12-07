package deps

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/samber/do"
	"github.com/spf13/viper"
	"go.uber.org/zap"
	"go.yaml.in/yaml/v3"
	"golang.org/x/time/rate"

	"github.com/dbulashev/dasha/internal/auth"
	"github.com/dbulashev/dasha/internal/config"
	"github.com/dbulashev/dasha/internal/discovery"
	"github.com/dbulashev/dasha/internal/discovery/yandex"
	"github.com/dbulashev/dasha/internal/logs"
	"github.com/dbulashev/dasha/internal/logs/source"
	"github.com/dbulashev/dasha/internal/logs/source/opensearch"
	"github.com/dbulashev/dasha/internal/logs/source/victorialogs"
	"github.com/dbulashev/dasha/internal/logs/source/yandexmdb"
	"github.com/dbulashev/dasha/internal/metrics"
	"github.com/dbulashev/dasha/internal/pkg/pat"
	"github.com/dbulashev/dasha/internal/repository"
	"github.com/dbulashev/dasha/internal/storage"
)

type Container struct {
	i *do.Injector
}

func NewContainer() *Container {
	i := do.New()
	bindings := &bindingsLog{}

	do.Provide(i, func(i *do.Injector) (*zap.Logger, error) {
		cfg := do.MustInvoke[*config.Config](i)

		return provideLogger(cfg.Debug), nil
	})

	do.Provide(i, func(_ *do.Injector) (*config.Config, error) {
		cfg, err := provideConfig()

		return cfg, err
	})

	do.Provide(i, func(i *do.Injector) (config.Clusters, error) {
		cfg := do.MustInvoke[*config.Config](i)

		return provideClusters(*cfg), nil
	})

	do.Provide(i, func(i *do.Injector) (repository.Repository, error) {
		cfg := do.MustInvoke[*config.Config](i)
		clusters := do.MustInvoke[config.Clusters](i)
		sources := do.MustInvoke[*source.Registry](i)
		logger := do.MustInvoke[*zap.Logger](i)

		// The log service is resolved lazily: it needs the repository itself, so
		// asking for it here would close the loop at startup. By the time a report
		// calls through, both are built and the container hands back the one
		// instance.
		planEvidence := func() repository.PlanEvidenceSource {
			return do.MustInvoke[logs.Service](i)
		}

		return provideRepository(*cfg, clusters, sources, planEvidence, logger), nil
	})

	do.Provide(i, func(_ *do.Injector) (*yandex.Registry, error) {
		return yandex.NewRegistry(), nil
	})

	do.Provide(i, func(i *do.Injector) (*discovery.Engine, error) {
		cfg := do.MustInvoke[*config.Config](i)
		clusters := do.MustInvoke[config.Clusters](i)
		registry := do.MustInvoke[*yandex.Registry](i)
		logger := do.MustInvoke[*zap.Logger](i)

		engine := provideDiscovery(cfg, clusters, registry, logger)
		if engine != nil {
			engine.OnUpdate = metricsBindingsHook(i, clusters, bindings, logger)
		}

		return engine, nil
	})

	do.Provide(i, func(i *do.Injector) (*source.Registry, error) {
		cfg := do.MustInvoke[*config.Config](i)
		registry := do.MustInvoke[*yandex.Registry](i)
		logger := do.MustInvoke[*zap.Logger](i)

		return provideLogSources(cfg.LogSearch, registry, logger)
	})

	do.Provide(i, func(i *do.Injector) (logs.Service, error) {
		cfg := do.MustInvoke[*config.Config](i)
		clusters := do.MustInvoke[config.Clusters](i)
		sources := do.MustInvoke[*source.Registry](i)
		repo := do.MustInvoke[repository.Repository](i)
		logger := do.MustInvoke[*zap.Logger](i)

		st, err := do.Invoke[*storage.Storage](i)
		if err != nil {
			logger.Warn("logs service built before ProvideStorage, insights snapshots stay disabled", zap.Error(err))
		}

		return logs.NewService(
			clusters, sources, cfg.LogSearch, cfg.LogInsights, newScanSnapshots(st), repo, auditActor, logger,
		), nil
	})

	do.Provide(i, func(i *do.Injector) (*metrics.Service, error) {
		cfg := do.MustInvoke[*config.Config](i)
		clusters := do.MustInvoke[config.Clusters](i)
		logger := do.MustInvoke[*zap.Logger](i)

		svc, err := metrics.NewService(cfg.HealthScore.Metrics, clusterMetaProvider{clusters: clusters}, logger)
		if err != nil {
			return nil, err
		}

		bindings.log(svc, cfg.Clusters, logger)

		return svc, nil
	})

	provideServices(i)

	return &Container{i: i}
}

// clusterMetaProvider adapts the cluster registry to metrics.MetadataProvider so
// the matcher can auto-map service-discovered clusters that the static targets[]
// list does not enumerate. Lives here (not in metrics) to keep the metrics
// package free of a config import (config already imports metrics).
type clusterMetaProvider struct {
	clusters config.Clusters
}

// clusterFinder is implemented by registries that can look a cluster up
// without copying the list; LookupMeta runs for every target of a fleet pass.
type clusterFinder interface {
	Find(name config.ClusterName) (config.Cluster, bool)
}

func (p clusterMetaProvider) LookupMeta(cluster, instance string) (metrics.DiscoveryMeta, bool) {
	c, ok := p.find(config.ClusterName(cluster))
	if !ok {
		return metrics.DiscoveryMeta{}, false
	}

	for _, h := range c.Hosts {
		if string(h) == instance {
			return metrics.DiscoveryMeta{
				Source:     c.Source,
				ProviderID: c.ProviderID,
				Labels:     c.Labels,
				Alias:      c.HostMeta[h].Alias,
				Address:    c.HostMeta[h].Address,
				Port:       cmp.Or(c.HostMeta[h].Port, c.Port),
				Datasource: c.MetricsDatasource,
			}, true
		}
	}

	return metrics.DiscoveryMeta{}, false
}

func (p clusterMetaProvider) find(name config.ClusterName) (config.Cluster, bool) {
	if f, ok := p.clusters.(clusterFinder); ok {
		return f.Find(name)
	}

	all, err := p.clusters.Get(context.Background())
	if err != nil {
		return config.Cluster{}, false
	}

	for i := range all {
		if all[i].Name == name {
			return all[i], true
		}
	}

	return config.Cluster{}, false
}

// bindingsLog reports how many clusters each metrics datasource serves. Counts
// equal to the last reported ones go to Debug, so periodic discovery passes
// log at Info only when a binding changed.
type bindingsLog struct {
	mu   sync.Mutex
	last *metrics.BindingStats
}

func (b *bindingsLog) log(svc *metrics.Service, clusters []config.Cluster, logger *zap.Logger, fields ...zap.Field) {
	if !svc.Enabled() {
		return
	}

	byCluster := make(map[string][]string, len(clusters))

	for _, c := range clusters {
		instances := make([]string, 0, len(c.Hosts))
		for _, h := range c.Hosts {
			instances = append(instances, string(h))
		}

		byCluster[c.Name.String()] = instances
	}

	stats := svc.Bindings(byCluster)

	b.mu.Lock()
	changed := b.last == nil || !b.last.Equal(stats)
	b.last = &stats
	b.mu.Unlock()

	write := logger.Debug
	if changed {
		write = logger.Info
	}

	write("metrics: datasource bindings", append(fields,
		zap.Any("clusters", stats.Clusters),
		zap.Int("unmapped", stats.Unmapped),
	)...)
}

// metricsBindingsHook logs the bindings of the whole cluster list after a
// discovery pass. The metrics service is resolved on the first call, so
// building the engine does not build the service.
func metricsBindingsHook(i *do.Injector, clusters config.Clusters, bindings *bindingsLog, logger *zap.Logger) func(entry string) {
	return func(entry string) {
		svc, err := do.Invoke[*metrics.Service](i)
		if err != nil {
			logger.Warn("metrics: datasource bindings not logged, metrics service unavailable",
				zap.String("entry", entry), zap.Error(err))

			return
		}

		if !svc.Enabled() {
			return
		}

		all, err := clusters.Get(context.Background())
		if err != nil {
			logger.Warn("metrics: datasource bindings not logged, cluster list unavailable",
				zap.String("entry", entry), zap.Error(err))

			return
		}

		bindings.log(svc, all, logger, zap.String("entry", entry))
	}
}

func (c *Container) Config() *config.Config {
	return do.MustInvoke[*config.Config](c.i)
}

func (c *Container) Logger() *zap.Logger {
	return do.MustInvoke[*zap.Logger](c.i)
}

func (c *Container) Clusters() config.Clusters {
	return do.MustInvoke[config.Clusters](c.i)
}

func (c *Container) Repository() repository.Repository {
	return do.MustInvoke[repository.Repository](c.i)
}

func (c *Container) Discovery() *discovery.Engine {
	return do.MustInvoke[*discovery.Engine](c.i)
}

// ProvideStorage registers the snapshot storage. Services the container builds
// afterwards reach it from there, so it has to run before Logs() and
// HandlerServices().
func (c *Container) ProvideStorage(st *storage.Storage) {
	do.ProvideValue(c.i, st)
}

func (c *Container) Logs() logs.Service {
	return do.MustInvoke[logs.Service](c.i)
}

// LogSources returns the registry binding clusters to their log source.
func (c *Container) LogSources() *source.Registry {
	return do.MustInvoke[*source.Registry](c.i)
}

// Metrics returns the metrics-backed Health Score service, or nil when the
// feature is disabled (the returned *metrics.Service answers Enabled()==false).
func (c *Container) Metrics() *metrics.Service {
	return do.MustInvoke[*metrics.Service](c.i)
}

func (c *Container) AuthMiddlewares(ctx context.Context, resolver auth.PATResolver) (*auth.Middlewares, error) {
	cfg := c.Config()
	logger := c.Logger()

	if err := cfg.PIICatalog.ValidateSecrets(cfg.Auth); err != nil {
		return nil, err
	}

	return auth.NewMiddlewares(ctx, cfg.Auth, cfg.BasePath, resolver, logger)
}

// PAT resolution tuning. The cache keeps the hot path (every API request that
// carries a PAT) off the database, while a short TTL bounds how long a revoked
// token can keep working: revocation only knows the token id, not the secret's
// hash, so it cannot invalidate the cache directly — the TTL is the staleness
// window instead. Negative results are cached briefly so a repeated bad token is
// rejected from memory. A flood of *unique* unknown tokens cannot be absorbed by
// that per-hash cache, so a global lookup limiter caps how many cache-missing
// tokens reach the database per second — the resolver runs before the (optional)
// request rate limiter, so this is the only backstop against a DB-hammering
// flood of random tokens. last_used is updated at most once per touch interval.
const (
	patCacheTTL      = 30 * time.Second
	patNegativeTTL   = 10 * time.Second
	patTouchInterval = 5 * time.Minute
	patMaxCacheSize  = 4096

	// patLookupRPS/patLookupBurst bound DB lookups for tokens not already cached.
	// Legitimate tokens are cached after first use, so steady-state traffic does
	// not touch this; it only throttles first-uses and unknown-token floods. Set
	// generously so normal bursts pass while a random-token flood is capped.
	patLookupRPS   = 50
	patLookupBurst = 100
)

// patEntry is a cached resolution of a presented secret's hash. A nil user marks
// a negative result (unknown/expired/revoked token). touchedAt survives across
// re-resolutions so the last_used throttle holds even though the cache TTL is
// shorter than the touch interval.
type patEntry struct {
	user      *auth.UserContext
	expiresAt time.Time
	touchedAt time.Time
}

// patStore is the storage surface the resolver needs, expressed as an interface
// so the resolver's cache/throttle logic can be unit-tested without a database.
type patStore interface {
	ResolveAPIToken(ctx context.Context, hash []byte) (*storage.APITokenIdentity, bool, error)
	TouchAPIToken(ctx context.Context, hash []byte) error
}

// patResolver adapts the snapshot storage to auth.PATResolver: it hashes the
// presented secret and looks it up, mapping an active token to its owner's
// identity and role. Lives here (not in auth) to keep auth free of a storage
// dependency. Successful resolutions are cached (TTL-bounded) to spare the DB.
type patResolver struct {
	storage    patStore
	logger     *zap.Logger
	ttl        time.Duration
	touchEvery time.Duration

	// lookups caps the rate of DB resolutions for tokens missing from the cache,
	// so a flood of unique unknown tokens cannot hammer the database.
	lookups *rate.Limiter

	mu    sync.Mutex
	cache map[string]*patEntry
}

func (r *patResolver) ResolveToken(ctx context.Context, presented string) (*auth.UserContext, bool) {
	// Fast reject anything that isn't a personal access token before hashing or hitting the DB.
	if !strings.HasPrefix(presented, pat.Prefix) {
		return nil, false
	}

	hash := pat.Hash(presented)
	key := string(hash)

	if user, ok, cached := r.fromCache(ctx, key, hash); cached {
		return user, ok
	}

	// Backstop against a flood of unique unknown tokens: when the global lookup
	// budget is exhausted, fail closed without a DB hit and without caching (the
	// token may be valid — a genuine first-use during a flood — so it must not be
	// poisoned into the negative cache; the client can retry).
	if !r.lookups.Allow() {
		return nil, false
	}

	idn, ok, err := r.storage.ResolveAPIToken(ctx, hash)
	if err != nil {
		// Do not cache backend errors: a transient failure must not lock out a
		// valid token for the negative-TTL window.
		r.logger.Warn("personal access token resolve failed", zap.Error(err))

		return nil, false
	}

	if !ok {
		r.storeNegative(key)

		return nil, false
	}

	user := &auth.UserContext{
		Name:       idn.Subject,
		Role:       idn.Role,
		AuthMethod: auth.MethodPAT,
	}

	if r.storePositive(key, user, idn.ExpiresAt) {
		r.touch(ctx, hash) // first use in this touch window
	}

	return user, true
}

// fromCache returns a cached decision when one is live. cached=false means the
// caller must hit the DB. For a live positive entry it also throttles the
// last_used update to once per touch interval.
func (r *patResolver) fromCache(ctx context.Context, key string, hash []byte) (user *auth.UserContext, ok, cached bool) {
	now := time.Now()

	r.mu.Lock()
	entry, present := r.cache[key]
	if !present || now.After(entry.expiresAt) {
		r.mu.Unlock()

		return nil, false, false
	}

	if entry.user == nil { // live negative result
		r.mu.Unlock()

		return nil, false, true
	}

	needTouch := now.Sub(entry.touchedAt) >= r.touchEvery
	if needTouch {
		entry.touchedAt = now
	}
	user = entry.user
	r.mu.Unlock()

	if needTouch {
		r.touch(ctx, hash)
	}

	return user, true, true
}

// storePositive caches a resolved identity, capping the cache lifetime at the
// token's own expiry so a short-lived token cannot authenticate past it. It
// preserves a prior touchedAt (surviving TTL eviction) so the last_used throttle
// is not defeated by the cache TTL being shorter than the touch interval. It
// returns true when the caller should record a last_used touch now.
func (r *patResolver) storePositive(key string, user *auth.UserContext, tokenExpiry *time.Time) (touch bool) {
	now := time.Now()

	expiresAt := now.Add(r.ttl)
	if tokenExpiry != nil && tokenExpiry.Before(expiresAt) {
		expiresAt = *tokenExpiry
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	touchedAt := now
	touch = true

	if prev, ok := r.cache[key]; ok && prev.user != nil && now.Sub(prev.touchedAt) < r.touchEvery {
		touchedAt = prev.touchedAt // still within the throttle window
		touch = false
	}

	r.evictIfFull(now)
	r.cache[key] = &patEntry{user: user, expiresAt: expiresAt, touchedAt: touchedAt}

	return touch
}

// storeNegative caches an unknown/expired/revoked token so a flood of bad tokens
// is rejected from memory instead of hitting the DB on every request.
func (r *patResolver) storeNegative(key string) {
	now := time.Now()

	r.mu.Lock()
	defer r.mu.Unlock()

	r.evictIfFull(now)
	r.cache[key] = &patEntry{user: nil, expiresAt: now.Add(patNegativeTTL), touchedAt: time.Time{}}
}

// evictIfFull frees a slot once the cache reaches its cap, bounding memory
// without a background sweeper. It prefers to drop entries that cost a legitimate
// user nothing — an expired entry, else a negative (unknown-token) result — and
// evicts a live positive identity only as a last resort. This keeps a burst of
// unknown tokens from pushing cached legitimate users back to the database. One
// eviction is enough: it runs immediately before a single insert. Caller holds r.mu.
func (r *patResolver) evictIfFull(now time.Time) {
	if len(r.cache) < patMaxCacheSize {
		return
	}

	fallback := ""
	haveFallback := false

	for k, e := range r.cache {
		if now.After(e.expiresAt) || e.user == nil {
			delete(r.cache, k)

			return
		}

		if !haveFallback {
			fallback = k
			haveFallback = true
		}
	}

	if haveFallback {
		delete(r.cache, fallback)
	}
}

// touch records last_used best-effort; failures must not block authentication.
func (r *patResolver) touch(ctx context.Context, hash []byte) {
	if err := r.storage.TouchAPIToken(ctx, hash); err != nil {
		r.logger.Debug("personal access token touch failed", zap.Error(err))
	}
}

// NewPATResolver returns an auth.PATResolver backed by storage, or nil (PAT auth
// disabled) when storage is not configured.
func NewPATResolver(st *storage.Storage, logger *zap.Logger) auth.PATResolver {
	if st == nil {
		return nil
	}

	return &patResolver{
		storage:    st,
		logger:     logger,
		ttl:        patCacheTTL,
		touchEvery: patTouchInterval,
		lookups:    rate.NewLimiter(patLookupRPS, patLookupBurst),
		cache:      make(map[string]*patEntry),
	}
}

// NewLoginRecorder returns an auth.LoginRecorder backed by storage, or nil (the
// sign-in audit is disabled) when storage is not configured. The explicit nil —
// rather than passing st straight through — keeps a typed-nil *storage.Storage
// out of the interface, where it would satisfy != nil and panic on first call.
func NewLoginRecorder(st *storage.Storage) auth.LoginRecorder {
	if st == nil {
		return nil
	}

	return st
}

// newScanSnapshots returns the log-insights snapshot store backed by storage, or
// nil (scans answer without a scan id) when storage is not configured. The
// explicit nil keeps a typed-nil *storage.Storage out of the interface.
func newScanSnapshots(st *storage.Storage) logs.SnapshotStore {
	if st == nil {
		return nil
	}

	return st
}

func provideLogger(debug bool) *zap.Logger {
	var (
		l   *zap.Logger
		err error
	)

	if debug {
		l, err = zap.NewDevelopment()
	} else {
		l, err = zap.NewProduction()
	}

	if err != nil {
		panic(err)
	}

	return l
}

// newConfigViper keeps dots inside map keys (keyword_fields "host.name",
// selector "kubernetes.labels.app") instead of splitting them into nested maps.
func newConfigViper() *viper.Viper {
	v := viper.NewWithOptions(viper.KeyDelimiter("::"))
	v.SetDefault("base_path", "")
	v.MustBindEnv("base_path", "DASHA_BASE_PATH")
	// The chart sets the metrics port through these, leaving the user's config alone.
	v.MustBindEnv("telemetry::metrics::enabled", "DASHA_TELEMETRY_METRICS_ENABLED")
	v.MustBindEnv("telemetry::metrics::listen", "DASHA_TELEMETRY_METRICS_LISTEN")
	return v
}

// restoreRoleMappingCase reloads role_mapping keys from the raw YAML: viper
// lower-cases map keys, and claim values are matched case-sensitively.
func restoreRoleMappingCase(c *config.Config, raw []byte) error {
	if c.Auth.OIDC == nil {
		return nil
	}

	var doc map[string]any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return fmt.Errorf("parse: %w", err)
	}

	node := any(doc)
	for _, key := range []string{"auth", "oidc", "role_mapping"} {
		section, ok := node.(map[string]any)
		if !ok {
			return nil
		}

		node = foldLookup(section, key)
	}

	mapping, ok := node.(map[string]any)
	if !ok {
		return nil
	}

	out := make(map[string]string, len(mapping))
	for k, v := range mapping {
		if v != nil {
			out[k] = fmt.Sprint(v)
		} else {
			out[k] = ""
		}
	}

	c.Auth.OIDC.RoleMapping = out

	return nil
}

// restoreDatasourceNameCase renames health_score.metrics.datasources keys back
// to their YAML spelling: viper lower-cases them, which would let a name like
// "Onprem" pass the name check and then fail every binding as undefined.
func restoreDatasourceNameCase(c *config.Config, raw []byte) error {
	if len(c.HealthScore.Metrics.Datasources) == 0 {
		return nil
	}

	var doc map[string]any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return fmt.Errorf("parse: %w", err)
	}

	node := any(doc)
	for _, key := range []string{"health_score", "metrics", "datasources"} {
		section, ok := node.(map[string]any)
		if !ok {
			return nil
		}

		node = foldLookup(section, key)
	}

	section, ok := node.(map[string]any)
	if !ok {
		return nil
	}

	named := c.HealthScore.Metrics.Datasources
	for orig := range section {
		lower := strings.ToLower(orig)
		if ds, ok := named[lower]; ok && lower != orig {
			delete(named, lower)
			named[orig] = ds
		}
	}

	return nil
}

// foldLookup matches a section name the way viper does: exact first, then
// case-insensitively.
func foldLookup(m map[string]any, key string) any {
	if v, ok := m[key]; ok {
		return v
	}

	for k, v := range m {
		if strings.EqualFold(k, key) {
			return v
		}
	}

	return nil
}

func provideConfig() (*config.Config, error) {
	v := newConfigViper()
	v.SetConfigName("dasha")
	v.SetConfigType("yaml")
	v.AddConfigPath(".")
	v.AddConfigPath("$HOME/.dasha")
	v.AddConfigPath("/etc/dasha/")

	if err := v.ReadInConfig(); err != nil {
		return nil, fmt.Errorf("provideConfig | failed to read config: %w", err)
	}

	var c config.Config

	err := v.Unmarshal(&c)
	if err != nil {
		return nil, fmt.Errorf("provideConfig | %w", err)
	}

	raw, err := os.ReadFile(v.ConfigFileUsed())
	if err != nil {
		return nil, fmt.Errorf("provideConfig | failed to read config: %w", err)
	}

	if err := restoreRoleMappingCase(&c, raw); err != nil {
		return nil, fmt.Errorf("provideConfig | auth.oidc.role_mapping: %w", err)
	}

	if err := restoreDatasourceNameCase(&c, raw); err != nil {
		return nil, fmt.Errorf("provideConfig | health_score.metrics.datasources: %w", err)
	}

	c.BasePath, err = config.NormalizeBasePath(c.BasePath)
	if err != nil {
		return nil, fmt.Errorf("provideConfig | %w", err)
	}

	for i := range c.Clusters {
		if c.Clusters[i].PasswordFromEnv != "" {
			c.Clusters[i].Password = os.Getenv(c.Clusters[i].PasswordFromEnv)
		}
	}

	for i := range c.Auth.Tokens {
		if c.Auth.Tokens[i].TokenFromEnv != "" {
			c.Auth.Tokens[i].Token = os.Getenv(c.Auth.Tokens[i].TokenFromEnv)
		}

		if c.Auth.Tokens[i].Role == "" {
			c.Auth.Tokens[i].Role = config.RoleViewer
		}
	}

	if c.Auth.OIDC != nil && c.Auth.OIDC.ClientSecretFromEnv != "" {
		c.Auth.OIDC.ClientSecret = os.Getenv(c.Auth.OIDC.ClientSecretFromEnv)
	}

	if c.Auth.CookieSecretFromEnv != "" {
		c.Auth.CookieSecret = os.Getenv(c.Auth.CookieSecretFromEnv)
	}

	if c.Storage.DSNFromEnv != "" {
		c.Storage.DSN = os.Getenv(c.Storage.DSNFromEnv)
	}

	if c.Storage.DSNMigrationFromEnv != "" {
		c.Storage.DSNMigration = os.Getenv(c.Storage.DSNMigrationFromEnv)
	}

	if env := c.HealthScore.Metrics.Datasource.Auth.TokenFromEnv; env != "" {
		c.HealthScore.Metrics.Datasource.Auth.Token = os.Getenv(env)
	}

	if env := c.HealthScore.Metrics.Datasource.Auth.PasswordFromEnv; env != "" {
		c.HealthScore.Metrics.Datasource.Auth.Password = os.Getenv(env)
	}

	for name, ds := range c.HealthScore.Metrics.Datasources {
		if ds.Auth.TokenFromEnv != "" {
			ds.Auth.Token = os.Getenv(ds.Auth.TokenFromEnv)
		}

		if ds.Auth.PasswordFromEnv != "" {
			ds.Auth.Password = os.Getenv(ds.Auth.PasswordFromEnv)
		}

		c.HealthScore.Metrics.Datasources[name] = ds
	}

	for name, src := range c.LogSearch.Sources {
		// An unset variable leaves an inline value alone; the credential checks
		// in LogSearch.Validate then report whatever is still missing.
		if env := src.Auth.PasswordFromEnv; env != "" {
			if v, ok := os.LookupEnv(env); ok {
				src.Auth.Password = v
			}
		}

		if env := src.Auth.APIKeyFromEnv; env != "" {
			if v, ok := os.LookupEnv(env); ok {
				src.Auth.APIKey = v
			}
		}

		if env := src.Auth.TokenFromEnv; env != "" {
			if v, ok := os.LookupEnv(env); ok {
				src.Auth.Token = v
			}
		}

		c.LogSearch.Sources[name] = src
	}

	c.HealthScore.Metrics = c.HealthScore.Metrics.WithDefaults()
	c.HealthScore.Fleet = c.HealthScore.Fleet.WithDefaults()
	c.LogSearch = c.LogSearch.WithDefaults()
	c.LogInsights = c.LogInsights.WithDefaults()
	c.Activity = c.Activity.WithDefaults()
	c.PIICatalog = c.PIICatalog.WithDefaults()
	c.HTTPServer = c.HTTPServer.WithDefaults()
	c.Telemetry = c.Telemetry.WithDefaults()

	if err := c.HealthScore.Validate(); err != nil {
		return nil, fmt.Errorf("provideConfig | health_score: %w", err)
	}

	if err := c.HealthScore.Metrics.Validate(); err != nil {
		return nil, fmt.Errorf("provideConfig | health_score.metrics: %w", err)
	}

	if err := c.HealthScore.ValidateBindings(c.Clusters, c.Discovery); err != nil {
		return nil, fmt.Errorf("provideConfig | health_score.metrics: %w", err)
	}

	if err := c.Auth.Validate(); err != nil {
		return nil, fmt.Errorf("provideConfig | auth config: %w", err)
	}

	if err := c.PIICatalog.Validate(c.Auth); err != nil {
		return nil, fmt.Errorf("provideConfig | %w", err)
	}

	if err := c.SchemaLint.Validate(); err != nil {
		return nil, fmt.Errorf("provideConfig | schema_lint: %w", err)
	}

	if err := c.LogSearch.Validate(c.Clusters); err != nil {
		return nil, fmt.Errorf("provideConfig | log_search: %w", err)
	}

	if err := c.Activity.Validate(); err != nil {
		return nil, fmt.Errorf("provideConfig | activity: %w", err)
	}

	if err := c.HTTPServer.Validate(); err != nil {
		return nil, fmt.Errorf("provideConfig | %w", err)
	}

	if err := c.Telemetry.Validate(); err != nil {
		return nil, fmt.Errorf("provideConfig | %w", err)
	}

	return &c, nil
}

func provideClusters(cfg config.Config) config.Clusters {
	return config.NewClustersFromConfig(cfg)
}

func provideRepository(
	cfg config.Config,
	clusters config.Clusters,
	sources *source.Registry,
	planEvidence func() repository.PlanEvidenceSource,
	logger *zap.Logger,
) repository.Repository {
	return repository.NewRepositoryPgxPool(
		clusters, sources, planEvidence, cfg.PgStatsView, cfg.PgssResetFunction,
		cfg.DBPool, cfg.SchemaLint, cfg.IndexAdvisor, cfg.HealthScore.DatabaseConcurrency, logger,
	)
}

func provideDiscovery(
	cfg *config.Config,
	clusters config.Clusters,
	registry *yandex.Registry,
	logger *zap.Logger,
) *discovery.Engine {
	if len(cfg.Discovery) == 0 {
		return nil
	}

	return discovery.NewEngine(cfg.Discovery, clusters, registry, logger)
}

func provideLogSources(
	cfg config.LogSearchConfig,
	registry *yandex.Registry,
	logger *zap.Logger,
) (*source.Registry, error) {
	sources := source.NewRegistry()
	sources.Register(yandexmdb.Name, yandexmdb.New(registry))

	for _, name := range slices.Sorted(maps.Keys(cfg.Sources)) {
		p, err := buildLogSource(cfg.Sources[name], cfg, logger)
		if err != nil {
			return nil, fmt.Errorf("log_search.sources.%s: %w", name, err)
		}

		sources.Register(name, p)
	}

	sources.SetDefault(cfg.DefaultSource)

	return sources, nil
}

func buildLogSource(
	cfg config.LogSourceConfig,
	global config.LogSearchConfig,
	logger *zap.Logger,
) (source.Provider, error) {
	switch cfg.Type {
	case config.LogSourceTypeOpenSearch:
		p, err := opensearch.New(cfg, global, logger)
		if err != nil {
			return nil, err
		}

		return p, nil
	case config.LogSourceTypeVictoriaLogs:
		p, err := victorialogs.New(cfg, global, logger)
		if err != nil {
			return nil, err
		}

		return p, nil
	default:
		return nil, fmt.Errorf("unknown log source type %q", cfg.Type)
	}
}

func auditActor(ctx context.Context) string {
	if u := auth.UserFromContext(ctx); u != nil {
		return u.Name
	}

	return ""
}
