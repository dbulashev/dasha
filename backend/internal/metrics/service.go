package metrics

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/dbulashev/dasha/internal/health"
)

// Service is the application-facing facade over the metrics data path. It is
// nil when the feature is disabled; all methods are nil-safe enough that callers
// gate on Enabled() before using the rest.
type Service struct {
	cfg      Config
	matcher  *Matcher
	catalog  *QueryCatalog
	backends map[string]*backend
	log      *zap.Logger

	mu         sync.Mutex
	baseCache  map[baseKey]baselineEntry
	baseFlight map[baseKey]chan struct{}

	onFlightWait func() // test hook: called before awaiting another caller's refresh
}

// backend is everything bound to one datasource; its collector has its own
// glue size and concurrency limit.
type backend struct {
	name      string
	client    DatasourceClient
	collector *Collector
}

// baseKey scopes a cached baseline to the datasource it was read from.
type baseKey struct {
	Datasource string
	batchKey
}

type baselineEntry struct {
	b       Baseline
	expires time.Time
}

// RawResult is CurrentRaw for one target of CurrentRawMany.
type RawResult struct {
	Raw     health.RawMetrics
	Signals Signals
	Err     error
}

// DatasourceError is a failed request to one datasource. Error() omits the
// name: the text can reach the API, the datasource name must not.
type DatasourceError struct {
	Datasource string
	Err        error
}

func (e *DatasourceError) Error() string { return e.Err.Error() }

func (e *DatasourceError) Unwrap() error { return e.Err }

// NewService builds the facade from config. Returns (nil, nil) when disabled so
// the DI container can hand callers a nil that still answers Enabled()==false.
// meta is optional: when provided, discovered clusters absent from Targets are
// auto-mapped from their discovery metadata. A nil logger is replaced with a no-op.
func NewService(cfg Config, meta MetadataProvider, logger *zap.Logger) (*Service, error) {
	if !cfg.Enabled {
		return nil, nil //nolint:nilnil
	}

	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	matcher, err := NewMatcher(cfg, meta)
	if err != nil {
		return nil, err
	}

	if logger == nil {
		logger = zap.NewNop()
	}

	clients := make(map[string]DatasourceClient, len(cfg.Datasources)+1)
	for _, name := range cfg.datasourceNames() {
		clients[name] = NewVMClient(cfg.datasourceConfig(name), logger.With(zap.String("datasource", name)))
	}

	return newService(cfg, matcher, clients, logger), nil
}

func newService(cfg Config, matcher *Matcher, clients map[string]DatasourceClient, logger *zap.Logger) *Service {
	if logger == nil {
		logger = zap.NewNop()
	}

	s := &Service{
		cfg:        cfg,
		matcher:    matcher,
		catalog:    NewQueryCatalog(),
		backends:   make(map[string]*backend, len(clients)),
		log:        logger,
		baseCache:  make(map[baseKey]baselineEntry),
		baseFlight: make(map[baseKey]chan struct{}),
	}

	for name, c := range clients {
		dc := cfg.datasourceConfig(name)
		client := countingClient{inner: newInstrumentedClient(c, name)}
		limits := BatchLimits{MaxQueryBytes: dc.MaxQueryBytes, MaxConcurrency: dc.MaxConcurrency}
		co := NewCollector(matcher, s.catalog, client, "5m", cfg.roleExclusion(), limits, logger.With(zap.String("datasource", name)))
		co.datasource = name
		co.batch.instrument(name)
		s.backends[name] = &backend{name: name, client: client, collector: co}
	}

	return s
}

// Enabled reports whether the metrics path is active (nil-safe).
func (s *Service) Enabled() bool {
	return s != nil
}

// ValidateTarget runs label-matching diagnostics for a Dasha target and lists,
// per matched role, the catalogued signals the datasource did not return.
func (s *Service) ValidateTarget(ctx context.Context, cluster, instance string) (Diagnostics, error) {
	b, err := s.backendFor(TargetRef{Cluster: cluster, Instance: instance})
	if err != nil {
		return Diagnostics{}, err
	}

	diag, err := s.matcher.validateOn(ctx, b.name, b.client, cluster, instance)
	if err != nil {
		return diag, err
	}

	var sigs []SignalKind

	for _, rd := range diag.Roles {
		if rd.OK {
			sigs = append(sigs, s.catalog.Signals(rd.Provider, rd.Role)...)
		}
	}

	if len(sigs) == 0 {
		return diag, nil
	}

	got, err := b.collector.Instant(ctx, cluster, instance, time.Now(), sigs...)
	if err != nil {
		s.log.Warn("metrics: missing-signal check failed",
			zap.String("target", diag.Target), zap.String("datasource", b.name), zap.Error(err))

		return diag, nil
	}

	for i := range diag.Roles {
		rd := &diag.Roles[i]
		if !rd.OK {
			continue
		}

		for _, sig := range s.catalog.Signals(rd.Provider, rd.Role) {
			if got.Has(sig) || conditionalSignals[sig] {
				continue
			}

			ms := MissingSignal{Signal: sig}
			if rd.Provider == ProviderPostgresExporter {
				ms.Flag = exporterFlags[sig]
			}

			rd.Missing = append(rd.Missing, ms)
		}
	}

	return diag, nil
}

// conditionalSignals are absent in normal operation (no replicas, no table
// above the dead-ratio cut), so their absence is not a collector gap.
var conditionalSignals = map[SignalKind]bool{
	SigReplLagBytes:   true,
	SigReplLagSeconds: true,
	SigMaxDeadRatio:   true,
	SigAvgDeadRatio:   true,
}

// Shard is the part of a target list served by one datasource.
type Shard struct {
	Datasource string
	Targets    []TargetRef
}

// Shards groups targets by datasource, default first, then by name; targets
// keep their input order. It only resolves the targets locally, without
// querying any datasource. Unmapped targets come back in the error map with
// ErrTargetNotMapped.
func (s *Service) Shards(targets []TargetRef) ([]Shard, map[TargetRef]error) {
	byDS := make(map[string][]TargetRef)
	errs := make(map[TargetRef]error)

	for _, t := range targets {
		b, err := s.backendFor(t)
		if err != nil {
			errs[t] = err

			continue
		}

		byDS[b.name] = append(byDS[b.name], t)
	}

	shards := make([]Shard, 0, len(byDS))

	for _, name := range s.cfg.datasourceNames() {
		if ts, ok := byDS[name]; ok {
			shards = append(shards, Shard{Datasource: name, Targets: ts})
		}
	}

	return shards, errs
}

// BindingStats counts clusters per datasource. A cluster whose instances sit
// on several datasources counts once in each; Unmapped has no resolvable
// instance, a cluster without instances included.
type BindingStats struct {
	Clusters map[string]int
	Unmapped int
}

// Equal reports whether both stats hold the same counts.
func (b BindingStats) Equal(o BindingStats) bool {
	return b.Unmapped == o.Unmapped && maps.Equal(b.Clusters, o.Clusters)
}

// Bindings counts where the clusters' instances are served, every configured
// datasource included. Like Shards, it does not query any datasource.
func (s *Service) Bindings(clusters map[string][]string) BindingStats {
	names := s.cfg.datasourceNames()
	stats := BindingStats{Clusters: make(map[string]int, len(names)), Unmapped: 0}

	for _, name := range names {
		stats.Clusters[name] = 0
	}

	var targets []TargetRef

	for cluster, instances := range clusters {
		for _, inst := range instances {
			targets = append(targets, TargetRef{Cluster: cluster, Instance: inst})
		}
	}

	shards, _ := s.Shards(targets)
	mapped := make(map[string]bool)

	for _, sh := range shards {
		seen := make(map[string]bool)

		for _, t := range sh.Targets {
			if !seen[t.Cluster] {
				seen[t.Cluster] = true
				mapped[t.Cluster] = true
				stats.Clusters[sh.Datasource]++
			}
		}
	}

	for cluster := range clusters {
		if !mapped[cluster] {
			stats.Unmapped++
		}
	}

	return stats
}

// backendFor resolves the datasource serving t. A binding to a datasource the
// service does not know leaves the target unmapped.
func (s *Service) backendFor(t TargetRef) (*backend, error) {
	rt, err := s.matcher.Resolve(t.Cluster, t.Instance)
	if err != nil {
		return nil, err
	}

	b, ok := s.backends[rt.Datasource]
	if !ok {
		s.log.Warn("metrics: target bound to unknown datasource",
			zap.String("cluster", t.Cluster), zap.String("instance", t.Instance), zap.String("datasource", rt.Datasource))

		return nil, fmt.Errorf("%w: %s/%s: unknown datasource", ErrTargetNotMapped, t.Cluster, t.Instance)
	}

	return b, nil
}

// eachShard runs fn for every shard concurrently.
func eachShard(shards []Shard, fn func(Shard)) {
	var wg sync.WaitGroup

	for _, sh := range shards {
		wg.Go(func() { fn(sh) })
	}

	wg.Wait()
}

// wrapFailures wraps the shard's request failures in DatasourceError and logs
// them once per shard. Unmapped and rebound targets are left as is; failures
// caused by ctx ending are wrapped but not logged, the datasource is not at fault.
func (s *Service) wrapFailures(ctx context.Context, ds string, errs map[TargetRef]error) {
	var (
		first error
		n     int
	)

	for t, err := range errs {
		if !datasourceFailure(err) {
			continue
		}

		errs[t] = &DatasourceError{Datasource: ds, Err: err}

		if ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
			continue
		}

		if first == nil {
			first = err
		}

		n++
	}

	if n > 0 {
		s.log.Warn("metrics: datasource request failed",
			zap.String("datasource", ds), zap.Int("targets", n), zap.Error(first))
	}
}

// datasourceFailure reports whether err came from a datasource request rather
// than from resolving the target.
func datasourceFailure(err error) bool {
	return !errors.Is(err, ErrTargetNotMapped) && !errors.Is(err, ErrTargetRebound)
}

// CurrentRaw returns the instant signals as health.RawMetrics with the
// regression ratios (latency, seq-scan) folded in against their seasonal
// baselines — for the rules engine / recommendations.
// The signals themselves come back alongside so the caller can tell which inputs
// the datasource actually carried: absent ones keep ToRawMetrics' neutral seeds
// (a healthy-looking value), and only presence distinguishes those from a real
// reading. An empty Have means the target resolved but no selector matched
// anything (likely a label-scheme mismatch).
func (s *Service) CurrentRaw(ctx context.Context, cluster, instance string) (health.RawMetrics, Signals, error) {
	t := TargetRef{Cluster: cluster, Instance: instance}
	r := s.CurrentRawMany(ctx, []TargetRef{t})[t]

	return r.Raw, r.Signals, r.Err
}

// InstantMany collects sigs for every target at the current time, each from
// its own datasource; datasources are queried concurrently.
func (s *Service) InstantMany(ctx context.Context, targets []TargetRef, sigs ...SignalKind) (map[TargetRef]Signals, map[TargetRef]error) {
	shards, errs := s.Shards(targets)
	out := make(map[TargetRef]Signals, len(targets))
	at := time.Now()

	var mu sync.Mutex

	eachShard(shards, func(sh Shard) {
		got, shErrs := s.backends[sh.Datasource].collector.InstantMany(ctx, sh.Targets, at, sigs...)
		s.wrapFailures(ctx, sh.Datasource, shErrs)

		mu.Lock()
		defer mu.Unlock()

		maps.Copy(out, got)
		maps.Copy(errs, shErrs)
	})

	return out, errs
}

// CurrentRawMany is CurrentRaw for many targets in glued requests. Each
// datasource reads its signals and baselines independently of the others.
func (s *Service) CurrentRawMany(ctx context.Context, targets []TargetRef) map[TargetRef]RawResult {
	shards, errs := s.Shards(targets)
	out := make(map[TargetRef]RawResult, len(targets))

	for t, err := range errs {
		out[t] = RawResult{Err: err}
	}

	var mu sync.Mutex

	eachShard(shards, func(sh Shard) {
		got := s.currentRawShard(ctx, s.backends[sh.Datasource], sh.Targets)

		mu.Lock()
		defer mu.Unlock()

		maps.Copy(out, got)
	})

	return out
}

func (s *Service) currentRawShard(ctx context.Context, b *backend, targets []TargetRef) map[TargetRef]RawResult {
	sigs, errs := b.collector.InstantMany(ctx, targets, time.Now())
	s.wrapFailures(ctx, b.name, errs)

	out := make(map[TargetRef]RawResult, len(targets))
	ok := make([]TargetRef, 0, len(sigs))

	for _, t := range targets {
		if err := errs[t]; err != nil {
			out[t] = RawResult{Err: err}

			continue
		}

		ok = append(ok, t)
	}

	bases := s.baselines(ctx, b, targetKeys(ok, []SignalKind{SigLatencyMs, SigSeqScanRate}))

	for _, t := range ok {
		sig := sigs[t]
		lb, _ := bases[batchKey{Target: t, Signal: SigLatencyMs}].Value(sig.At)
		sb, _ := bases[batchKey{Target: t, Signal: SigSeqScanRate}].Value(sig.At)

		out[t] = RawResult{Raw: rawWithRegression(sig, Baselines{Latency: lb, SeqScan: sb}), Signals: sig}
	}

	return out
}

// baselines returns the seasonal baseline per key from datasource b, refreshing
// stale ones in one glued range batch at most once per Baseline.CacheTTL. A key
// already being refreshed by another caller is awaited, not fetched again; if
// that refresh was cancelled, the key is refreshed again under ctx. A missing
// or empty baseline disables that regression penalty.
func (s *Service) baselines(ctx context.Context, b *backend, keys []batchKey) map[batchKey]Baseline {
	out := make(map[batchKey]Baseline, len(keys))

	for pending := s.baselineRound(ctx, b, keys, out); len(pending) > 0 && ctx.Err() == nil; {
		pending = s.baselineRound(ctx, b, pending, out)
	}

	return out
}

// baselineRound fills out with the keys it can resolve and returns those left
// uncached.
func (s *Service) baselineRound(ctx context.Context, b *backend, keys []batchKey, out map[batchKey]Baseline) []batchKey {
	now := time.Now()

	var (
		mine    []batchKey
		waitFor []chan struct{}
	)

	s.mu.Lock()

	for _, k := range keys {
		bk := baseKey{b.name, k}

		if e, ok := s.baseCache[bk]; ok && now.Before(e.expires) {
			out[k] = e.b

			continue
		}

		if ch, ok := s.baseFlight[bk]; ok {
			waitFor = append(waitFor, ch)

			continue
		}

		s.baseFlight[bk] = make(chan struct{})
		mine = append(mine, k)
	}

	s.mu.Unlock()

	if len(mine) > 0 {
		s.refreshBaselines(ctx, b, mine)
	}

	if len(waitFor) > 0 && s.onFlightWait != nil {
		s.onFlightWait()
	}

	for _, ch := range waitFor {
		select {
		case <-ch:
		case <-ctx.Done():
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	var left []batchKey

	for _, k := range keys {
		if _, done := out[k]; done {
			continue
		}

		if e, ok := s.baseCache[baseKey{b.name, k}]; ok {
			out[k] = e.b
		} else {
			left = append(left, k)
		}
	}

	return left
}

// refreshBaselines fetches the keys' history and caches the result. A failed key
// keeps its previous baseline for at most a minute; a cancelled refresh caches
// nothing.
func (s *Service) refreshBaselines(ctx context.Context, b *backend, keys []batchKey) {
	const step = 30 * time.Minute

	to := time.Now()

	pts, errs := b.collector.rangeKeys(ctx, keys, Range{Start: to.Add(-s.cfg.Baseline.Window), End: to, Step: step})
	cancelled := ctx.Err() != nil
	minPoints := int(s.cfg.Baseline.MinHistory / step)
	now := time.Now()

	s.mu.Lock()
	defer s.mu.Unlock()

	for _, k := range keys {
		bk := baseKey{b.name, k}

		if !cancelled {
			e := baselineEntry{expires: now.Add(s.cfg.Baseline.CacheTTL)}

			if _, failed := errs[k]; failed {
				e.expires = now.Add(min(s.cfg.Baseline.CacheTTL, time.Minute))
				e.b = s.baseCache[bk].b
			} else {
				e.b = BuildBaseline(pts[k], minPoints)
			}

			s.baseCache[bk] = e
		}

		close(s.baseFlight[bk])
		delete(s.baseFlight, bk)
	}
}
