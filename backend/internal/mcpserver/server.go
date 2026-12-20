package mcpserver

import (
	"context"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.uber.org/zap"
)

// Output type is 'any' so each handler fully controls the text content.
// Unknown lang falls back to "en".
func NewMCPServer(client *DashaClient, version, lang string) *mcp.Server {
	return newServer(client, version, lang, nil)
}

// cache is nil for stdio, a shared one for HTTP (a server per token).
// Tool stats are per server: tool-stats is read without a Dasha call,
// so it must not span tokens.
func newServer(client *DashaClient, version, lang string, cache *mcp.SchemaCache) *mcp.Server {
	if !validLang(lang) {
		lang = kbDefaultLang
	}

	t := textsFor(lang)

	s := mcp.NewServer(&mcp.Implementation{ //nolint:exhaustruct
		Name:    "dasha-mcp",
		Title:   "Dasha PostgreSQL diagnostics",
		Version: version,
	}, &mcp.ServerOptions{ //nolint:exhaustruct
		Instructions: t.instructions,
		SchemaCache:  cache,
	})
	registerTools(s, client)
	registerPrompts(s, t)
	registerResources(s, lang)
	stats := newToolStats()
	registerStatsResource(s, stats, client.maxResultBytes)

	// Each call wraps the previous chain, so logging is outermost and sees the final result size.
	s.AddReceivingMiddleware(forwardedProtoMiddleware())
	s.AddReceivingMiddleware(budgetMiddleware(client, stats))

	if client.logger != nil {
		s.AddReceivingMiddleware(loggingMiddleware(client.logger))
	}

	return s
}

// Without it every call reaches Dasha as plain HTTP from this hop and
// auth.require_https refuses it. Stdio has no such header.
func forwardedProtoMiddleware() mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if e := req.GetExtra(); e != nil && e.Header != nil {
				if p := normalizeProto(e.Header.Get("X-Forwarded-Proto")); p != "" {
					ctx = withForwardedProto(ctx, p)
				}
			}

			return next(ctx, method, req)
		}
	}
}

// Arguments are never logged: they may embed user filters or query text.
func loggingMiddleware(logger *zap.Logger) mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			start := time.Now()

			var rec *callRecord
			if _, ok := req.GetParams().(*mcp.CallToolParamsRaw); ok {
				rec = &callRecord{} //nolint:exhaustruct
				ctx = withRecord(ctx, rec)
			}

			res, err := next(ctx, method, req)

			fields := []zap.Field{
				zap.String("method", method),
				zap.Duration("duration", time.Since(start)),
			}

			switch p := req.GetParams().(type) {
			case *mcp.CallToolParamsRaw:
				fields = append(fields,
					zap.String("tool", p.Name),
					zap.Int("result_bytes", rec.bytes),
					zap.Bool("shaped", rec.shaped),
					zap.String("step", rec.lastStep()))
			case *mcp.GetPromptParams:
				fields = append(fields, zap.String("prompt", p.Name))
			case *mcp.ReadResourceParams:
				fields = append(fields, zap.String("resource", p.URI))
			}

			switch {
			case err != nil:
				logger.Warn("mcp call failed", append(fields, zap.Error(err))...)
			default:
				if r, ok := res.(*mcp.CallToolResult); ok && r.IsError {
					// The message reaches the model; without it here an is_error is
					// undebuggable from outside.
					fields = append(fields, zap.Bool("is_error", true), zap.String("error", resultErrText(r)))
				}

				logger.Info("mcp call", fields...)
			}

			return res, err
		}
	}
}

func resultErrText(r *mcp.CallToolResult) string {
	for _, c := range r.Content {
		if t, ok := c.(*mcp.TextContent); ok {
			return clipTo(t.Text, maxLogFieldBytes)
		}
	}

	return ""
}
