package discovery

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"go.uber.org/zap"

	"github.com/dbulashev/dasha/internal/config"
)

type fakeProvider struct {
	clusters []config.Cluster
	err      error
	calls    int
}

func (f *fakeProvider) Discover(context.Context) ([]config.Cluster, error) {
	f.calls++

	if f.err != nil {
		return nil, f.err
	}

	return f.clusters, nil
}

func (f *fakeProvider) Interval() time.Duration {
	return time.Minute
}

func newTestEngine(t *testing.T) (*Engine, config.Clusters) {
	t.Helper()

	clusters := config.NewClustersFromConfig(config.Config{}) //nolint:exhaustruct

	return NewEngine(nil, clusters, nil, zap.NewNop()), clusters
}

func clusterNames(t *testing.T, clusters config.Clusters) []string {
	t.Helper()

	all, err := clusters.Get(t.Context())
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}

	names := make([]string, 0, len(all))
	for _, cl := range all {
		names = append(names, cl.Name.String())
	}

	return names
}

func TestDiscoverPublishesClusters(t *testing.T) {
	t.Parallel()

	engine, clusters := newTestEngine(t)
	provider := &fakeProvider{ //nolint:exhaustruct
		clusters: []config.Cluster{{Name: "prod"}}, //nolint:exhaustruct
	}

	engine.discover(t.Context(), "folder_a", provider)

	if got := clusterNames(t, clusters); len(got) != 1 || got[0] != "prod" {
		t.Fatalf("got %v, want [prod]", got)
	}
}

func TestDiscoverBindsMetricsDatasource(t *testing.T) {
	t.Parallel()

	clusters := config.NewClustersFromConfig(config.Config{}) //nolint:exhaustruct
	entries := map[string]config.DiscoveryEntry{
		"dc-patroni": {MetricsDatasource: "onprem"}, //nolint:exhaustruct
	}
	engine := NewEngine(entries, clusters, nil, zap.NewNop())

	engine.discover(t.Context(), "dc-patroni", &fakeProvider{ //nolint:exhaustruct
		clusters: []config.Cluster{{Name: "a"}, {Name: "b"}}, //nolint:exhaustruct
	})
	engine.discover(t.Context(), "folder_a", &fakeProvider{ //nolint:exhaustruct
		clusters: []config.Cluster{{Name: "c"}}, //nolint:exhaustruct
	})

	all, err := clusters.Get(t.Context())
	if err != nil {
		t.Fatalf("Get() error = %v", err)
	}

	want := map[config.ClusterName]string{"a": "onprem", "b": "onprem", "c": ""}
	for _, cl := range all {
		if cl.MetricsDatasource != want[cl.Name] {
			t.Errorf("%s: MetricsDatasource = %q, want %q", cl.Name, cl.MetricsDatasource, want[cl.Name])
		}
	}

	if len(all) != len(want) {
		t.Errorf("got %d clusters, want %d", len(all), len(want))
	}
}

func TestDiscoverKeepsPreviousStateOnError(t *testing.T) {
	t.Parallel()

	engine, clusters := newTestEngine(t)
	provider := &fakeProvider{ //nolint:exhaustruct
		clusters: []config.Cluster{{Name: "prod"}}, //nolint:exhaustruct
	}

	engine.discover(t.Context(), "folder_a", provider)

	// A failed cycle must not wipe what the source published before.
	provider.err = errors.New("api unavailable")
	engine.discover(t.Context(), "folder_a", provider)

	if got := clusterNames(t, clusters); len(got) != 1 || got[0] != "prod" {
		t.Fatalf("got %v, want [prod]", got)
	}

	if provider.calls != 2 {
		t.Errorf("Discover called %d times, want 2", provider.calls)
	}
}

func TestDiscoverCallsOnUpdate(t *testing.T) {
	t.Parallel()

	engine, _ := newTestEngine(t)

	var got []string

	engine.OnUpdate = func(entry string) { got = append(got, entry) }

	provider := &fakeProvider{ //nolint:exhaustruct
		clusters: []config.Cluster{{Name: "prod"}}, //nolint:exhaustruct
	}

	engine.discover(t.Context(), "folder_a", provider)
	engine.discover(t.Context(), "folder_a", provider)

	provider.err = errors.New("api unavailable")
	engine.discover(t.Context(), "folder_a", provider)

	// An unchanged pass still reports, a failed one does not.
	if len(got) != 2 || got[0] != "folder_a" || got[1] != "folder_a" {
		t.Fatalf("OnUpdate calls = %v, want [folder_a folder_a]", got)
	}
}

func TestNewProviderUnknownType(t *testing.T) {
	t.Parallel()

	engine, _ := newTestEngine(t)

	_, err := engine.newProvider("entry", config.DiscoveryEntry{Type: "redis-mdb"}, false) //nolint:exhaustruct
	if err == nil {
		t.Fatal("newProvider() error = nil, want unknown type error")
	}
}

func TestNewProviderYandexInvalidConfig(t *testing.T) {
	t.Parallel()

	engine, _ := newTestEngine(t)

	// No authorized_key: the entry must fail before any SDK is built.
	_, err := engine.newProvider("entry", config.DiscoveryEntry{
		Type:   discoveryTypeYandexMDB,
		Config: map[string]any{"folder_id": "b1g123"},
	}, false)
	if err == nil {
		t.Fatal("newProvider() error = nil, want a validation error")
	}
}

func TestNewProviderPostgres(t *testing.T) {
	t.Parallel()

	engine, _ := newTestEngine(t)

	provider, err := engine.newProvider("onprem", config.DiscoveryEntry{
		Type: discoveryTypePostgres,
		Config: map[string]any{
			"hosts": []any{"pg-01.local"},
			"user":  "dasha",
		},
	}, false)
	if err != nil {
		t.Fatalf("newProvider() error = %v", err)
	}

	if got, want := provider.Interval(), 5*time.Minute; got != want {
		t.Errorf("Interval() = %v, want %v", got, want)
	}
}

func TestPrefixByType(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		cfg  map[string]config.DiscoveryEntry
		want map[string]bool
	}{
		{
			name: "one entry of each type",
			cfg: map[string]config.DiscoveryEntry{
				"prod":   {Type: discoveryTypeYandexMDB}, //nolint:exhaustruct
				"onprem": {Type: discoveryTypePostgres},  //nolint:exhaustruct
				"etcd":   {Type: discoveryTypePatroni},   //nolint:exhaustruct
			},
			want: map[string]bool{discoveryTypeYandexMDB: false, discoveryTypePatroni: false},
		},
		{
			name: "two folders, one patroni",
			cfg: map[string]config.DiscoveryEntry{
				"prod":    {Type: discoveryTypeYandexMDB}, //nolint:exhaustruct
				"staging": {Type: discoveryTypeYandexMDB}, //nolint:exhaustruct
				"etcd":    {Type: discoveryTypePatroni},   //nolint:exhaustruct
			},
			want: map[string]bool{discoveryTypeYandexMDB: true, discoveryTypePatroni: false},
		},
		{
			name: "two patroni, one folder",
			cfg: map[string]config.DiscoveryEntry{
				"prod":   {Type: discoveryTypeYandexMDB}, //nolint:exhaustruct
				"etcd":   {Type: discoveryTypePatroni},   //nolint:exhaustruct
				"consul": {Type: discoveryTypePatroni},   //nolint:exhaustruct
			},
			want: map[string]bool{discoveryTypeYandexMDB: false, discoveryTypePatroni: true},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := prefixByType(tt.cfg)

			for typ, want := range tt.want {
				if got[typ] != want {
					t.Errorf("prefixByType()[%q] = %v, want %v", typ, got[typ], want)
				}
			}

			if got[discoveryTypePostgres] {
				t.Errorf("prefixByType()[%q] = true, postgres names are never prefixed", discoveryTypePostgres)
			}
		})
	}
}

func TestNewProviderPatroni(t *testing.T) {
	t.Parallel()

	engine, _ := newTestEngine(t)

	// The etcd client connects lazily: an unreachable endpoint must not fail the entry.
	provider, err := engine.newProvider("etcd", config.DiscoveryEntry{
		Type: discoveryTypePatroni,
		Config: map[string]any{
			"dcs":   "etcd3",
			"etcd3": map[string]any{"endpoints": []any{"http://127.0.0.1:1"}},
			"user":  "dasha",
		},
	}, true)
	if err != nil {
		t.Fatalf("newProvider() error = %v", err)
	}

	if got, want := provider.Interval(), 5*time.Minute; got != want {
		t.Errorf("Interval() = %v, want %v", got, want)
	}

	closer, ok := provider.(io.Closer)
	if !ok {
		t.Fatal("patroni provider does not implement io.Closer")
	}

	if err := closer.Close(); err != nil {
		t.Errorf("Close() error = %v", err)
	}
}

func TestNewProviderPatroniInvalidConfig(t *testing.T) {
	t.Parallel()

	engine, _ := newTestEngine(t)

	_, err := engine.newProvider("etcd", config.DiscoveryEntry{
		Type:   discoveryTypePatroni,
		Config: map[string]any{"user": "dasha"},
	}, false)
	if err == nil {
		t.Fatal("newProvider() error = nil, want a validation error")
	}
}

type closingProvider struct {
	fakeProvider

	closed chan struct{}
}

func (c *closingProvider) Close() error {
	close(c.closed)

	return nil
}

func TestRunLoopClosesProvider(t *testing.T) {
	t.Parallel()

	engine, _ := newTestEngine(t)
	provider := &closingProvider{closed: make(chan struct{})} //nolint:exhaustruct

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})

	go func() {
		engine.runLoop(ctx, "etcd", provider)
		close(done)
	}()

	cancel()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("runLoop did not stop after cancel")
	}

	select {
	case <-provider.closed:
	default:
		t.Fatal("Close() was not called when the loop stopped")
	}
}

func TestStartWithoutEntries(t *testing.T) {
	t.Parallel()

	engine, _ := newTestEngine(t)

	if err := engine.Start(t.Context()); err != nil {
		t.Fatalf("Start() error = %v", err)
	}

	waitDone(t, engine)
}

// hangingProvider blocks until ctx is done, then returns clusters and err.
type hangingProvider struct {
	clusters []config.Cluster
	err      error
}

func (h *hangingProvider) Discover(ctx context.Context) ([]config.Cluster, error) {
	<-ctx.Done()

	return h.clusters, h.err
}

func (h *hangingProvider) Interval() time.Duration {
	return time.Minute
}

func TestDiscoverPassTimeout(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		entry    string
		provider *hangingProvider
	}{
		{
			name:     "provider returns ctx error",
			entry:    "timeout-error",
			provider: &hangingProvider{clusters: nil, err: context.DeadlineExceeded},
		},
		{
			name:  "provider returns partial list without error",
			entry: "timeout-partial",
			provider: &hangingProvider{
				clusters: []config.Cluster{{Name: "partial"}}, //nolint:exhaustruct
				err:      nil,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			engine, clusters := newTestEngine(t)
			engine.passTimeout = 50 * time.Millisecond

			var updates int

			engine.OnUpdate = func(string) { updates++ }

			engine.discover(t.Context(), tt.entry, &fakeProvider{ //nolint:exhaustruct
				clusters: []config.Cluster{{Name: "prod"}}, //nolint:exhaustruct
			})

			failed := discoveryRuns.WithLabelValues(tt.entry, "error")
			before := testutil.ToFloat64(failed)

			done := make(chan struct{})

			go func() {
				engine.discover(t.Context(), tt.entry, tt.provider)
				close(done)
			}()

			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("discover did not return after the pass timeout")
			}

			if got := testutil.ToFloat64(failed) - before; got != 1 {
				t.Errorf("runs error delta = %v, want 1", got)
			}

			if got := clusterNames(t, clusters); len(got) != 1 || got[0] != "prod" {
				t.Errorf("clusters = %v, want [prod]", got)
			}

			if updates != 1 {
				t.Errorf("OnUpdate called %d times, want 1", updates)
			}
		})
	}
}

// blockingProvider holds its pass until release is closed or ctx is done.
// closed is closed when the loop stops.
type blockingProvider struct {
	release chan struct{}
	closed  chan struct{}
}

func newBlockingProvider() *blockingProvider {
	return &blockingProvider{release: make(chan struct{}), closed: make(chan struct{})}
}

func (b *blockingProvider) Discover(ctx context.Context) ([]config.Cluster, error) {
	select {
	case <-b.release:
		return []config.Cluster{}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (b *blockingProvider) Interval() time.Duration {
	return time.Minute
}

func (b *blockingProvider) Close() error {
	close(b.closed)

	return nil
}

func isDone(engine *Engine) bool {
	select {
	case <-engine.Done():
		return true
	default:
		return false
	}
}

func waitDone(t *testing.T, engine *Engine) {
	t.Helper()

	select {
	case <-engine.Done():
	case <-time.After(5 * time.Second):
		t.Fatalf("Done() not closed, pending %v", engine.Pending())
	}
}

// waitPending waits until only the want entries are left without a first pass.
func waitPending(t *testing.T, engine *Engine, want ...string) {
	t.Helper()

	deadline := time.Now().Add(5 * time.Second)

	for !slices.Equal(engine.Pending(), want) {
		if time.Now().After(deadline) {
			t.Fatalf("Pending() = %v, want %v", engine.Pending(), want)
		}

		time.Sleep(time.Millisecond)
	}
}

func TestEngineDoneWaitsForEveryEntry(t *testing.T) {
	t.Parallel()

	engine, _ := newTestEngine(t)
	slow := newBlockingProvider()

	engine.run(t.Context(), map[string]Provider{
		"fast": &fakeProvider{}, //nolint:exhaustruct
		"slow": slow,
	})

	waitPending(t, engine, "slow")

	if isDone(engine) {
		t.Fatal("Done() closed while slow has not finished its first pass")
	}

	close(slow.release)
	waitDone(t, engine)

	if got := engine.Pending(); len(got) != 0 {
		t.Errorf("Pending() = %v after Done(), want none", got)
	}
}

func TestEngineDoneWaitsForSlowAmongMany(t *testing.T) {
	t.Parallel()

	engine, _ := newTestEngine(t)
	slow := newBlockingProvider()

	providers := map[string]Provider{"slow": slow}
	for i := range 50 {
		providers[fmt.Sprintf("fast-%02d", i)] = &fakeProvider{} //nolint:exhaustruct
	}

	engine.run(t.Context(), providers)

	waitPending(t, engine, "slow")

	if isDone(engine) {
		t.Fatal("Done() closed before the slow entry")
	}

	close(slow.release)
	waitDone(t, engine)
}

func TestEngineDoneSkipsInvalidEntry(t *testing.T) {
	t.Parallel()

	clusters := config.NewClustersFromConfig(config.Config{}) //nolint:exhaustruct
	engine := NewEngine(map[string]config.DiscoveryEntry{
		"broken": {Type: "redis-mdb"}, //nolint:exhaustruct
	}, clusters, nil, zap.NewNop())

	if err := engine.Start(t.Context()); err != nil {
		t.Fatalf("Start() error = %v", err)
	}

	waitDone(t, engine)
}

func TestEngineFailedFirstPassCounts(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		provider Provider
	}{
		{name: "provider error", provider: &fakeProvider{err: errors.New("api unavailable")}}, //nolint:exhaustruct
		{name: "pass timeout", provider: &hangingProvider{clusters: nil, err: context.DeadlineExceeded}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			engine, _ := newTestEngine(t)
			engine.passTimeout = 50 * time.Millisecond

			engine.run(t.Context(), map[string]Provider{"entry-" + tt.name: tt.provider})

			waitDone(t, engine)
		})
	}
}

func TestEngineShutdownDoesNotCountFirstPass(t *testing.T) {
	t.Parallel()

	engine, _ := newTestEngine(t)
	slow := newBlockingProvider()

	ctx, cancel := context.WithCancel(t.Context())
	engine.run(ctx, map[string]Provider{"slow": slow})
	cancel()

	select {
	case <-slow.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("runLoop did not stop after cancel")
	}

	if isDone(engine) {
		t.Error("Done() closed by a first pass cut by the shutdown")
	}

	if got := engine.Pending(); !slices.Equal(got, []string{"slow"}) {
		t.Errorf("Pending() = %v, want [slow]", got)
	}
}
