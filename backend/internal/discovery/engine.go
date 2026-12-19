// Package discovery implements service discovery for PostgreSQL clusters.
package discovery

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/dbulashev/dasha/internal/config"
	"github.com/dbulashev/dasha/internal/discovery/patroni"
	"github.com/dbulashev/dasha/internal/discovery/postgres"
	"github.com/dbulashev/dasha/internal/discovery/yandex"
)

const (
	discoveryTypeYandexMDB = config.SourceYandexMDB
	discoveryTypePostgres  = config.SourcePostgres
	discoveryTypePatroni   = config.SourcePatroni
)

const defaultPassTimeout = 4 * time.Minute

var errPassTimeout = errors.New("discovery pass timed out")

// Provider discovers clusters from a single configured source. A provider that
// also implements io.Closer is closed when its loop stops.
type Provider interface {
	// Discover returns the current set of clusters for this source. A non-nil
	// error means the cycle failed: the engine then keeps whatever the source
	// published last instead of replacing it. Discover must return soon after
	// ctx is cancelled: a pass that outlives the engine's timeout is discarded.
	Discover(ctx context.Context) ([]config.Cluster, error)
	// Interval is how often Discover is called.
	Interval() time.Duration
}

// Engine runs periodic discovery and updates the Clusters provider.
type Engine struct {
	cfg      map[string]config.DiscoveryEntry
	clusters config.Clusters
	registry *yandex.Registry
	logger   *zap.Logger

	passTimeout time.Duration

	started time.Time
	mu      sync.Mutex
	pending map[string]struct{} // entries with a provider and no finished first pass
	settled chan struct{}

	// OnUpdate, if set before Start, is called after every successful pass of
	// an entry, even when the pass changed nothing.
	OnUpdate func(entry string)
}

// NewEngine creates a discovery engine from the config's discovery section.
// The registry is populated with each folder's SDK so that other components
// (e.g. the logs service) can reuse the same credentials.
func NewEngine(
	cfg map[string]config.DiscoveryEntry,
	clusters config.Clusters,
	registry *yandex.Registry,
	logger *zap.Logger,
) *Engine {
	return &Engine{
		cfg:      cfg,
		clusters: clusters,
		registry: registry,
		logger:   logger,

		passTimeout: defaultPassTimeout,
		started:     time.Time{},
		mu:          sync.Mutex{},
		pending:     make(map[string]struct{}),
		settled:     make(chan struct{}),
		OnUpdate:    nil,
	}
}

// Start launches background goroutines for each discovery entry.
// It returns immediately. Cancel the context to stop all discovery loops.
func (e *Engine) Start(ctx context.Context) error {
	prefixNames := prefixByType(e.cfg)
	providers := make(map[string]Provider, len(e.cfg))

	for name, entry := range e.cfg {
		provider, err := e.newProvider(name, entry, prefixNames[entry.Type])
		if err != nil {
			e.logger.Warn("failed to start discovery",
				zap.String("entry", name),
				zap.String("type", entry.Type),
				zap.Error(err),
			)

			continue
		}

		providers[name] = provider
	}

	e.run(ctx, providers)

	return nil
}

// run registers every provider as pending before starting any loop: otherwise
// a fast entry could finish its first pass before a slow one is registered and
// close settled too early.
func (e *Engine) run(ctx context.Context, providers map[string]Provider) {
	e.mu.Lock()
	e.started = time.Now()

	for name := range providers {
		e.pending[name] = struct{}{}
	}

	if len(e.pending) == 0 {
		close(e.settled)
	}

	e.mu.Unlock()

	for name, provider := range providers {
		go e.runLoop(ctx, name, provider)

		e.logger.Info("discovery started",
			zap.String("entry", name),
			zap.String("type", e.cfg[name].Type),
			zap.Duration("interval", provider.Interval()),
		)
	}
}

// Done is closed once every entry with a provider has finished its first pass,
// failed or not.
func (e *Engine) Done() <-chan struct{} {
	return e.settled
}

// Pending returns the sorted names of entries still waiting for their first pass.
func (e *Engine) Pending() []string {
	e.mu.Lock()
	defer e.mu.Unlock()

	return slices.Sorted(maps.Keys(e.pending))
}

func (e *Engine) firstPassDone(name string) {
	e.mu.Lock()
	defer e.mu.Unlock()

	if _, ok := e.pending[name]; !ok {
		return
	}

	delete(e.pending, name)

	if len(e.pending) > 0 {
		return
	}

	close(e.settled)
	e.logger.Info("initial discovery complete", zap.Duration("elapsed", time.Since(e.started)))
}

// countEntries returns how many discovery entries have the given type.
func countEntries(cfg map[string]config.DiscoveryEntry, entryType string) int {
	count := 0

	for _, entry := range cfg {
		if entry.Type == entryType {
			count++
		}
	}

	return count
}

// prefixByType reports, per discovery type, whether its cluster names are
// qualified with the entry name. Only entries of the same type are counted:
// adding an entry of another type must not rename monitored clusters.
func prefixByType(cfg map[string]config.DiscoveryEntry) map[string]bool {
	return map[string]bool{
		discoveryTypeYandexMDB: countEntries(cfg, discoveryTypeYandexMDB) > 1,
		discoveryTypePatroni:   countEntries(cfg, discoveryTypePatroni) > 1,
	}
}

// newProvider builds the provider for one discovery entry.
func (e *Engine) newProvider(name string, entry config.DiscoveryEntry, prefixName bool) (Provider, error) {
	switch entry.Type {
	case discoveryTypeYandexMDB:
		return yandex.NewProvider(name, entry.Config, e.registry, prefixName, e.logger)
	case discoveryTypePostgres:
		// The entry name is the cluster name, so it needs no qualifying.
		return postgres.NewProvider(name, entry.Config, e.logger)
	case discoveryTypePatroni:
		return patroni.NewProvider(name, entry.Config, prefixName, e.logger)
	default:
		return nil, fmt.Errorf("unknown discovery type %q", entry.Type)
	}
}

func (e *Engine) runLoop(ctx context.Context, name string, provider Provider) {
	defer closeProvider(name, provider, e.logger)

	// Run first discovery immediately.
	e.discover(ctx, name, provider)

	// A pass cut by the shutdown must not be reported as the first one.
	if ctx.Err() == nil {
		e.firstPassDone(name)
	}

	ticker := time.NewTicker(provider.Interval())
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			e.logger.Info("discovery stopped", zap.String("entry", name))

			return
		case <-ticker.C:
			e.discover(ctx, name, provider)
		}
	}
}

func closeProvider(name string, provider Provider, logger *zap.Logger) {
	c, ok := provider.(io.Closer)
	if !ok {
		return
	}

	if err := c.Close(); err != nil {
		logger.Warn("failed to close discovery provider", zap.String("entry", name), zap.Error(err))
	}
}

func (e *Engine) discover(ctx context.Context, name string, provider Provider) {
	passCtx, cancel := context.WithTimeout(ctx, e.passTimeout)
	defer cancel()

	start := time.Now()
	discovered, err := provider.Discover(passCtx)

	// The order matters: a pass cut by the shutdown says nothing about the
	// provider, and an error after the deadline is usually the wrapped
	// DeadlineExceeded, less clear in the log than the timeout itself.
	switch {
	case ctx.Err() != nil:
		return
	case passCtx.Err() != nil:
		// The provider may return what it managed to collect: a partial list
		// must not be published.
		recordDiscovery(name, start, nil, errPassTimeout)
		e.logger.Warn("discovery pass timed out",
			zap.String("entry", name),
			zap.Duration("timeout", e.passTimeout),
		)

		return
	case err != nil:
		recordDiscovery(name, start, nil, err)
		e.logger.Warn("discovery cycle failed", zap.String("entry", name), zap.Error(err))

		return
	}

	if ds := e.cfg[name].MetricsDatasource; ds != "" {
		for i := range discovered {
			discovered[i].MetricsDatasource = ds
		}
	}

	rejected := e.clusters.UpdateSource(name, discovered)
	if len(rejected) > 0 {
		e.logger.Warn("discovered clusters skipped, name already in use",
			zap.String("entry", name),
			zap.Strings("clusters", rejected),
		)
	}

	recordDiscovery(name, start, published(discovered, rejected), nil)

	e.logger.Debug("discovery cycle completed",
		zap.String("entry", name),
		zap.Int("clusters", len(discovered)),
	)

	if e.OnUpdate != nil {
		e.OnUpdate(name)
	}
}
