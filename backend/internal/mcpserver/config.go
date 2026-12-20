// Package mcpserver implements dasha-mcp: a read-only MCP server over the Dasha
// REST API that forwards each caller's token to Dasha, preserving its RBAC.
// It depends only on the generated API client, never on backend internals.
package mcpserver

import (
	"time"

	"go.uber.org/zap"
)

type Config struct {
	DashaURL string

	// In HTTP mode only a fallback for requests without an auth header;
	// leave unset there to require per-user credentials.
	Token string

	Timeout time.Duration

	// For calls Dasha builds on demand (the index advisor). Must stay above
	// index_advisor.timeout (60s by default), or the connection drops before Dasha answers.
	SlowTimeout time.Duration

	// Keep below the client's inline limit, above which the client moves a result to a file.
	MaxResultBytes int

	// Arguments and tokens are never logged. Nil disables logging.
	Logger *zap.Logger
}

func (c Config) withDefaults() Config {
	if c.Timeout <= 0 {
		c.Timeout = 15 * time.Second
	}

	if c.SlowTimeout <= 0 {
		c.SlowTimeout = 90 * time.Second
	}

	if c.MaxResultBytes <= 0 {
		c.MaxResultBytes = defaultMaxResultBytes
	}

	if c.Logger == nil {
		c.Logger = zap.NewNop()
	}

	return c
}
