package mcpserver

import (
	"container/list"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// LRU: a flood of distinct tokens evicts cold entries (including revoked ones)
// instead of growing without limit or rebuilding per request once full.
const maxCachedServers = 1024

// A request without a token falls back to the configured one (DASHA_MCP_TOKEN),
// if set. One server is cached per distinct token, keyed by its hash.
func HTTPHandler(base *DashaClient, version, lang string) http.Handler {
	// Tool input schemas are identical for every identity, so share one cache.
	schemas := mcp.NewSchemaCache()
	cache := newServerCache(maxCachedServers)

	return mcp.NewStreamableHTTPHandler(func(req *http.Request) *mcp.Server {
		token := tokenFromRequest(req)

		return cache.get(tokenCacheKey(token), func() *mcp.Server {
			return newServer(base.withToken(token), version, lang, schemas)
		})
	}, &mcp.StreamableHTTPOptions{Stateless: true}) //nolint:exhaustruct
}

type serverCache struct {
	mu    sync.Mutex
	ll    *list.List // front = most recently used
	items map[string]*list.Element
	cap   int
}

type serverCacheItem struct {
	key    string
	server *mcp.Server
}

func newServerCache(capacity int) *serverCache {
	return &serverCache{
		ll:    list.New(),
		items: make(map[string]*list.Element, capacity),
		cap:   capacity,
	}
}

// build runs outside the lock so concurrent misses for distinct tokens don't serialize.
func (c *serverCache) get(key string, build func() *mcp.Server) *mcp.Server {
	c.mu.Lock()
	if el, ok := c.items[key]; ok {
		c.ll.MoveToFront(el)
		srv := el.Value.(*serverCacheItem).server
		c.mu.Unlock()

		return srv
	}
	c.mu.Unlock()

	srv := build()

	c.mu.Lock()
	defer c.mu.Unlock()

	// Another goroutine may have inserted this key while we were building.
	if el, ok := c.items[key]; ok {
		c.ll.MoveToFront(el)

		return el.Value.(*serverCacheItem).server
	}

	c.items[key] = c.ll.PushFront(&serverCacheItem{key: key, server: srv})

	if c.ll.Len() > c.cap {
		if oldest := c.ll.Back(); oldest != nil {
			c.ll.Remove(oldest)
			delete(c.items, oldest.Value.(*serverCacheItem).key)
		}
	}

	return srv
}

// The auth scheme is matched case-insensitively per RFC 7235.
func tokenFromRequest(r *http.Request) string {
	const scheme = "bearer "
	if h := r.Header.Get("Authorization"); len(h) >= len(scheme) && strings.EqualFold(h[:len(scheme)], scheme) {
		return strings.TrimSpace(h[len(scheme):])
	}

	return r.Header.Get("X-API-Key")
}

// Keeps the raw secret out of memory as a map key.
func tokenCacheKey(token string) string {
	sum := sha256.Sum256([]byte(token))

	return hex.EncodeToString(sum[:])
}
