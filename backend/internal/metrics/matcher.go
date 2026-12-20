package metrics

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"regexp"
	"strings"
	"sync"
	"text/template"
	"time"
)

type ResolvedTarget struct {
	Cluster   string
	Env       string
	Service   string // {{.Service}}: cluster name for discovered targets (most YC/pgscv metrics key by name)
	ServiceID string // {{.ServiceID}}: cloud resource id (MDB cluster UUID), for metrics keyed by id
	Host      string
	Container string
	Instance  string
	HostShort string // first DNS label of Host; an IP stays as is
	Port      string // PostgreSQL port; empty for targets[] entries
	Providers ProvidersConfig
	Scrape    map[Role]string // instance/job selector found by the anchor lookup
	// Datasource serving the target; never empty after Resolve.
	Datasource string
}

var ErrTargetNotMapped = errors.New("metrics: target has no label mapping")

// Patroni discovery values; metrics cannot import config, which imports metrics.
const (
	sourcePatroni     = "patroni"       // config.SourcePatroni
	labelPatroniScope = "patroni.scope" // config.LabelPatroniScope
)

type DiscoveryMeta struct {
	Source     string // "static" | "yandex-mdb" | ...
	ProviderID string
	Labels     map[string]string
	Alias      string // host display name, e.g. the Patroni member name
	Address    string // address to connect to; empty: the instance name itself
	Port       string // PostgreSQL port; empty: 5432
	Datasource string // metrics_datasource binding; empty: default
}

type MetadataProvider interface {
	LookupMeta(cluster, instance string) (DiscoveryMeta, bool)
}

type Matcher struct {
	cfg   Config
	tmpls map[string]*template.Template
	meta  MetadataProvider
	now   func() time.Time

	anchorMu sync.Mutex
	anchors  map[anchorKey]anchorSnap
}

var selectorFuncs = template.FuncMap{"promre": promRegexLiteral}

// promRegexLiteral quotes s as a regex literal inside a PromQL string.
func promRegexLiteral(s string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(regexp.QuoteMeta(s))
}

// meta is optional; with it, discovered clusters absent from Targets are auto-mapped.
func NewMatcher(cfg Config, meta MetadataProvider) (*Matcher, error) {
	tmpls := make(map[string]*template.Template, len(cfg.Selectors))

	for key, raw := range cfg.Selectors {
		t, err := template.New(key).Funcs(selectorFuncs).Option("missingkey=error").Parse(raw)
		if err != nil {
			return nil, fmt.Errorf("metrics: selector template %q: %w", key, err)
		}

		tmpls[key] = t
	}

	return &Matcher{cfg: cfg, tmpls: tmpls, meta: meta, now: time.Now, anchors: map[anchorKey]anchorSnap{}}, nil
}

// A static Targets[] entry wins, then discovery metadata. The datasource is the
// target's own binding, then the cluster's, then the default one.
func (m *Matcher) Resolve(cluster, instance string) (ResolvedTarget, error) {
	for i := range m.cfg.Targets {
		t := &m.cfg.Targets[i]
		if t.Cluster == cluster && t.Instance == instance {
			ds := t.Datasource
			if ds == "" && len(m.cfg.Datasources) > 0 && m.meta != nil {
				if md, ok := m.meta.LookupMeta(cluster, instance); ok {
					ds = md.Datasource
				}
			}

			ds = cmp.Or(ds, DefaultDatasource)

			return ResolvedTarget{
				Cluster:    cluster,
				Env:        t.Env,
				Service:    t.Service,
				ServiceID:  t.Service,
				Host:       t.Host,
				Container:  t.Container,
				Instance:   instance,
				HostShort:  shortHost(t.Host),
				Providers:  m.cfg.providersFor(ds, t),
				Datasource: ds,
			}, nil
		}
	}

	// An unmapped target makes the caller fall back to the SQL snapshot.
	if m.meta != nil {
		if md, ok := m.meta.LookupMeta(cluster, instance); ok {
			ds := cmp.Or(md.Datasource, DefaultDatasource)

			switch {
			case isDiscovered(md.Source) && m.cfg.autoMapEnabled():
				return m.deriveTarget(cluster, instance, md, ds), nil
			case !isDiscovered(md.Source) && m.cfg.autoMapStaticEnabled(ds):
				return ResolvedTarget{
					Cluster:    cluster,
					Host:       instance,
					Instance:   instance,
					HostShort:  shortHost(instance),
					Port:       cmp.Or(md.Port, defaultPGPort),
					Providers:  m.cfg.providersFor(ds, nil),
					Datasource: ds,
				}, nil
			}
		}
	}

	return ResolvedTarget{}, fmt.Errorf("%w: %s/%s", ErrTargetNotMapped, cluster, instance)
}

// Service defaults to the cluster name: most YC MDB + pgscv schemes key by name;
// the MDB cluster UUID goes to ServiceID for schemes keyed by id. Patroni keys by
// scope (without the entry prefix) and member name instead.
func (m *Matcher) deriveTarget(cluster, instance string, md DiscoveryMeta, ds string) ResolvedTarget {
	if md.Source == sourcePatroni {
		scope := cmp.Or(md.Labels[labelPatroniScope], cluster)
		host := cmp.Or(md.Address, instance)

		return ResolvedTarget{
			Cluster:    cluster,
			Env:        md.Labels[m.cfg.envLabelKey()],
			Service:    scope,
			ServiceID:  scope,
			Host:       host,
			Container:  cmp.Or(md.Alias, shortHost(instance)),
			Instance:   instance,
			HostShort:  shortHost(host),
			Port:       cmp.Or(md.Port, defaultPGPort),
			Providers:  m.cfg.providersFor(ds, nil),
			Datasource: ds,
		}
	}

	return ResolvedTarget{
		Cluster:    cluster,
		Env:        md.Labels[m.cfg.envLabelKey()],
		Service:    cluster,
		ServiceID:  md.ProviderID,
		Host:       instance,
		Container:  shortHost(instance),
		Instance:   instance,
		HostShort:  shortHost(instance),
		Port:       cmp.Or(md.Port, defaultPGPort),
		Providers:  m.cfg.providersFor(ds, nil),
		Datasource: ds,
	}
}

const defaultPGPort = "5432"

func isDiscovered(source string) bool {
	return source != "" && source != "static"
}

// First DNS label of an FQDN (rc1a-abc.mdb… -> rc1a-abc); an IP, with or without a port, stays as is.
func shortHost(fqdn string) string {
	host := fqdn
	if h, _, err := net.SplitHostPort(fqdn); err == nil {
		host = h
	}

	if net.ParseIP(host) != nil {
		return fqdn
	}

	if i := strings.IndexByte(fqdn, '.'); i > 0 {
		return fqdn[:i]
	}

	return fqdn
}

// Renders the label selector without braces.
func (m *Matcher) Selector(p Provider, role Role, rt ResolvedTarget) (string, error) {
	if s := rt.Scrape[role]; s != "" {
		return s, nil
	}

	key := selectorKey(p, role)

	t, ok := m.tmpls[key]
	if !ok {
		return "", fmt.Errorf("metrics: no selector template for %q", key)
	}

	var sb strings.Builder
	if err := t.Execute(&sb, rt); err != nil {
		return "", fmt.Errorf("metrics: render selector %q: %w", key, err)
	}

	return sb.String(), nil
}

func selectorKey(p Provider, role Role) string {
	switch p {
	case ProviderPgSCV:
		return SelectorPgSCV
	case ProviderPgBouncer:
		return SelectorPgBouncer
	case ProviderPgSCVSystem:
		return SelectorPgSCVSystem
	case ProviderPostgresExporter, ProviderNodeExporter, ProviderPgBouncerExporter:
		return string(p)
	case ProviderYCNative:
		if role == RolePooler {
			return SelectorYCNativePooler
		}

		return SelectorYCNativeHost
	default:
		return SelectorPgSCV
	}
}

type Diagnostics struct {
	Target string
	Roles  []RoleDiagnostic
}

type RoleDiagnostic struct {
	Role     Role
	Provider Provider
	Metric   string
	Selector string
	Matched  int
	OK       bool
	Sample   map[string]string
	Err      string
	Match    string
	Missing  []MissingSignal
}

// Flag is the exporter flag that enables the signal, when known.
type MissingSignal struct {
	Signal SignalKind
	Flag   string
}

type roleAssignment struct {
	role     Role
	provider Provider
}

// The anchor lookup bypasses its cache and refreshes it.
func (m *Matcher) Validate(ctx context.Context, client DatasourceClient, cluster, instance string) (Diagnostics, error) {
	return m.validateOn(ctx, "", client, cluster, instance)
}

// client must serve datasource ds (see resolveOn).
func (m *Matcher) validateOn(ctx context.Context, ds string, client DatasourceClient, cluster, instance string) (Diagnostics, error) {
	rt, err := m.resolveOn(ctx, ds, client, cluster, instance, true)
	if err != nil {
		return Diagnostics{}, err
	}

	diag := Diagnostics{Target: cluster + "/" + instance}

	for _, a := range roleAssignments(rt.Providers) {
		if a.provider == ProviderNone {
			continue
		}

		diag.Roles = append(diag.Roles, m.validateRole(ctx, client, rt, a))
	}

	return diag, nil
}

func (m *Matcher) validateRole(ctx context.Context, client DatasourceClient, rt ResolvedTarget, a roleAssignment) RoleDiagnostic {
	rd := RoleDiagnostic{Role: a.role, Provider: a.provider, Match: m.matchKind(a.provider, a.role, rt)}

	metric := validationMetricFor(a.provider, a.role)
	if metric == "" {
		rd.Err = "no validation metric defined for provider"

		return rd
	}

	rd.Metric = metric

	sel, err := m.Selector(a.provider, a.role, rt)
	if err != nil {
		rd.Err = err.Error()

		return rd
	}

	rd.Selector = sel

	samples, err := client.QueryInstant(ctx, fmt.Sprintf("%s{%s}", metric, sel), time.Time{})
	if err != nil {
		rd.Err = err.Error()

		return rd
	}

	rd.Matched = len(samples)
	rd.OK = rd.Matched == 1

	if rd.Matched > 0 {
		rd.Sample = samples[0].Labels
	}

	return rd
}

// The YC pooler has its own liveness series.
func validationMetricFor(p Provider, role Role) string {
	if p == ProviderYCNative && role == RolePooler {
		return "pooler_is_alive"
	}

	return ValidationMetric(p)
}
