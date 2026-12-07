package auth

import (
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"
	"golang.org/x/time/rate"

	"github.com/dbulashev/dasha/internal/config"
	"github.com/dbulashev/dasha/internal/httpx"
)

type rateLimiterStore struct {
	limiters sync.Map // key -> *limiterEntry
	rps      rate.Limit
	burst    int
	stopCh   chan struct{}
}

type limiterEntry struct {
	lim      *rate.Limiter
	lastSeen atomic.Int64 // UnixNano
}

func newRateLimiterStore(rps float64, burst int) *rateLimiterStore {
	s := &rateLimiterStore{
		rps:    rate.Limit(rps),
		burst:  burst,
		stopCh: make(chan struct{}),
	}

	go s.cleanupLoop()

	return s
}

func (s *rateLimiterStore) Stop() {
	close(s.stopCh)
}

func (s *rateLimiterStore) get(key string) *rate.Limiter {
	now := time.Now().UnixNano()

	if val, ok := s.limiters.Load(key); ok {
		entry := val.(*limiterEntry)
		entry.lastSeen.Store(now)

		return entry.lim
	}

	entry := &limiterEntry{lim: rate.NewLimiter(s.rps, s.burst)}
	entry.lastSeen.Store(now)

	actual, _ := s.limiters.LoadOrStore(key, entry)

	return actual.(*limiterEntry).lim
}

const cleanupInterval = 5 * time.Minute
const staleThreshold = 10 * time.Minute

func (s *rateLimiterStore) cleanupLoop() {
	ticker := time.NewTicker(cleanupInterval)
	defer ticker.Stop()

	for {
		select {
		case <-s.stopCh:
			return
		case <-ticker.C:
			threshold := time.Now().Add(-staleThreshold).UnixNano()

			s.limiters.Range(func(key, value any) bool {
				entry := value.(*limiterEntry)
				if entry.lastSeen.Load() < threshold {
					s.limiters.Delete(key)
				}

				return true
			})
		}
	}
}

type RateLimiter struct {
	Middleware httpx.Middleware
	store      *rateLimiterStore
}

func (rl *RateLimiter) Stop() {
	if rl.store != nil {
		rl.store.Stop()
	}
}

func NewRateLimiter(cfg config.AuthConfig, logger *zap.Logger) *RateLimiter {
	if cfg.RateLimit == nil || cfg.RateLimit.RequestsPerSecond <= 0 {
		return &RateLimiter{
			Middleware: func(next httpx.HandlerFunc) httpx.HandlerFunc { return next },
		}
	}

	store := newRateLimiterStore(cfg.RateLimit.RequestsPerSecond, cfg.RateLimit.Burst)

	mw := func(next httpx.HandlerFunc) httpx.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) error {
			key := rateLimitKey(r)

			if !store.get(key).Allow() {
				logger.Debug("rate limit exceeded", zap.String("key", key))
				rateLimited.WithLabelValues(LimiterAPI).Inc()

				return errRateLimitExceed
			}

			return next(w, r)
		}
	}

	return &RateLimiter{Middleware: mw, store: store}
}

// PathRateLimiter throttles a set of routes with separate limits for admins and
// everyone else, keyed like the global rate limiter (user name, else client IP).
// Requests are split into groups — one per log source — so a store whose limits
// suit a local index does not inherit the budget of a metered cloud API.
type PathRateLimiter struct {
	Middleware httpx.Middleware
	stores     []*rateLimiterStore
}

func (p *PathRateLimiter) Stop() {
	for _, s := range p.stores {
		s.Stop()
	}
}

// RateLimitGroup holds the two limits of one group.
type RateLimitGroup struct {
	User, Admin *config.RateLimitConfig
}

type groupStores struct {
	user, admin *rateLimiterStore
}

// NewPathRateLimiter builds a middleware limiting requests to paths. Must run
// after the auth middleware so the admin role is visible. A nil config or
// requests_per_second <= 0 disables the corresponding limit. group names the
// request's group; a name with no configured group falls back to def. name
// labels the rejections in dasha_http_rate_limited_total, one of Limiter*.
func NewPathRateLimiter(
	name string,
	paths []string,
	def RateLimitGroup,
	groups map[string]RateLimitGroup,
	group func(*http.Request) string,
	logger *zap.Logger,
) *PathRateLimiter {
	p := &PathRateLimiter{ //nolint:exhaustruct
		stores: nil,
	}

	build := func(g RateLimitGroup) groupStores {
		s := groupStores{user: newStoreFor(g.User), admin: newStoreFor(g.Admin)}

		for _, store := range []*rateLimiterStore{s.user, s.admin} {
			if store != nil {
				p.stores = append(p.stores, store)
			}
		}

		return s
	}

	defStores := build(def)
	byGroup := make(map[string]groupStores, len(groups))

	for name, g := range groups {
		byGroup[name] = build(g)
	}

	p.Middleware = func(next httpx.HandlerFunc) httpx.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) error {
			path := httpx.Pattern(r)
			if !slices.Contains(paths, path) {
				return next(w, r)
			}

			stores := defStores
			if group != nil {
				if g, ok := byGroup[group(r)]; ok {
					stores = g
				}
			}

			store := stores.user
			if u := GetUser(r); u != nil && u.Role == config.RoleAdmin {
				store = stores.admin
			}

			if store == nil {
				return next(w, r)
			}

			key := rateLimitKey(r)
			if !store.get(key).Allow() {
				logger.Debug("rate limit exceeded",
					zap.String("path", path),
					zap.String("key", key),
				)
				rateLimited.WithLabelValues(name).Inc()

				return errRateLimitExceed
			}

			return next(w, r)
		}
	}

	return p
}

// newStoreFor builds a limiter store from cfg; nil when the limit is disabled.
// Burst is clamped to >= 1: a zero-burst token bucket would reject everything.
func newStoreFor(cfg *config.RateLimitConfig) *rateLimiterStore {
	if cfg == nil || cfg.RequestsPerSecond <= 0 {
		return nil
	}

	burst := max(cfg.Burst, 1)

	return newRateLimiterStore(cfg.RequestsPerSecond, burst)
}

func rateLimitKey(r *http.Request) string {
	if user := GetUser(r); user != nil {
		return "user:" + user.Name
	}

	return "ip:" + httpx.ClientIP(r)
}
