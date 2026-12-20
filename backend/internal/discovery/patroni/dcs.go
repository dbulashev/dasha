package patroni

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"time"

	"go.uber.org/zap"
)

const dcsTimeout = 10 * time.Second

type kv struct {
	Key   string
	Value []byte
}

type store interface {
	// One request; a prefix with no keys is an empty result, not an error.
	list(ctx context.Context, prefix string) ([]kv, error)
	Close() error
}

func newStore(cfg Config, logger *zap.Logger) (store, error) {
	switch cfg.DCS {
	case dcsEtcd3:
		return newEtcdStore(cfg.Etcd3, logger)
	case dcsConsul:
		return newConsulStore(cfg.Consul, logger)
	default:
		return nil, fmt.Errorf("%w: %q", errDCSUnknown, cfg.DCS)
	}
}

// Like Patroni's base path: "service", "/service/" and "//service" give "/service"; "/" stays "/".
func normalizeNamespace(ns string) string {
	parts := strings.FieldsFunc(ns, func(r rune) bool { return r == '/' })

	return "/" + strings.Join(parts, "/")
}

// Consul keys have no leading slash. The trailing slash keeps "/service" from matching "/service2".
func namespacePrefix(ns, dcs string) string {
	prefix := normalizeNamespace(ns)
	if prefix != "/" {
		prefix += "/"
	}

	if dcs == dcsConsul {
		prefix = strings.TrimPrefix(prefix, "/")
	}

	return prefix
}

func usesHTTPS(endpoints []string) bool {
	for _, e := range endpoints {
		if u, err := url.Parse(e); err == nil && strings.EqualFold(u.Scheme, "https") {
			return true
		}
	}

	return false
}
