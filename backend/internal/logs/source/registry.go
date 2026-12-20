package source

import (
	"slices"

	"github.com/dbulashev/dasha/internal/config"
)

// Providers are registered at startup, so lookup is read-only.
type Registry struct {
	names       []string
	providers   map[string]Provider
	defaultName string
}

func NewRegistry() *Registry {
	return &Registry{
		names:       nil,
		providers:   map[string]Provider{},
		defaultName: "",
	}
}

func (r *Registry) Register(name string, p Provider) {
	if _, exists := r.providers[name]; !exists {
		r.names = append(r.names, name)
	}

	r.providers[name] = p
}

func (r *Registry) SetDefault(name string) {
	r.defaultName = name
}

// A provider claiming the cluster by shape reads logs the default source does
// not hold, so it wins over the default.
func (r *Registry) For(cluster config.Cluster) (Provider, string, bool) {
	if name := cluster.LogSource; name != "" {
		p, ok := r.providers[name]

		return p, name, ok
	}

	for _, name := range r.names {
		m, ok := r.providers[name].(ClusterMatcher)
		if ok && m.Matches(cluster) {
			return r.providers[name], name, true
		}
	}

	if r.defaultName != "" {
		if p, ok := r.providers[r.defaultName]; ok {
			return p, r.defaultName, true
		}
	}

	return nil, "", false
}

func (r *Registry) Supports(cluster config.Cluster) bool {
	_, _, ok := r.For(cluster)

	return ok
}

func (r *Registry) WordSearch(cluster config.Cluster) bool {
	p, _, ok := r.For(cluster)
	if !ok {
		return false
	}

	w, ok := p.(WordSearcher)

	return ok && w.WordSearch()
}

// Values are in the casing the source stores them.
func (r *Registry) Severities(cluster config.Cluster) map[string][]string {
	p, _, ok := r.For(cluster)
	if !ok {
		return nil
	}

	out := make(map[string][]string)

	for _, stream := range p.Streams() {
		fm := p.Fields(stream)
		if len(fm.Severities) > 0 {
			out[stream] = slices.Clone(fm.Severities)
		}
	}

	return out
}

func (r *Registry) Streams(cluster config.Cluster) []string {
	p, _, ok := r.For(cluster)
	if !ok {
		return nil
	}

	return p.Streams()
}
