package mcpserver

import (
	"context"
	"errors"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/dbulashev/dasha/internal/telemetry"
)

const unknownTool = "unknown"

//nolint:gochecknoglobals
var (
	toolCalls = promauto.With(telemetry.Registry).NewCounterVec(prometheus.CounterOpts{ //nolint:exhaustruct
		Name: "dasha_mcp_tool_calls_total",
		Help: "MCP tool calls across all tokens.",
	}, []string{"tool"})

	toolErrors = promauto.With(telemetry.Registry).NewCounterVec(prometheus.CounterOpts{ //nolint:exhaustruct
		Name: "dasha_mcp_tool_errors_total",
		Help: "MCP tool calls that failed or returned is_error.",
	}, []string{"tool"})

	toolShrunk = promauto.With(telemetry.Registry).NewCounterVec(prometheus.CounterOpts{ //nolint:exhaustruct
		Name: "dasha_mcp_tool_shrunk_total",
		Help: "MCP tool results narrowed at least one step to fit the budget.",
	}, []string{"tool"})

	toolRefused = promauto.With(telemetry.Registry).NewCounterVec(prometheus.CounterOpts{ //nolint:exhaustruct
		Name: "dasha_mcp_tool_refused_total",
		Help: "MCP tool results refused as over the budget.",
	}, []string{"tool"})

	toolResultBytes = promauto.With(telemetry.Registry).NewHistogramVec(prometheus.HistogramOpts{ //nolint:exhaustruct
		Name:    "dasha_mcp_tool_result_bytes",
		Help:    "Size of the text content of MCP tool results.",
		Buckets: []float64{4 << 10, 16 << 10, 64 << 10, 256 << 10, 1 << 20},
	}, []string{"tool"})

	apiRequests = promauto.With(telemetry.Registry).NewCounterVec(prometheus.CounterOpts{ //nolint:exhaustruct
		Name: "dasha_mcp_api_requests_total",
		Help: "Requests from dasha-mcp to the Dasha API by status class, timeout or error.",
	}, []string{"code"})

	apiDuration = promauto.With(telemetry.Registry).NewHistogram(prometheus.HistogramOpts{ //nolint:exhaustruct
		Name:    "dasha_mcp_api_request_duration_seconds",
		Help:    "Time from sending a request to the Dasha API to its response headers.",
		Buckets: telemetry.UpstreamBuckets,
	})

	// knownTools is filled by addTool; the tool name in a call comes from the client.
	knownTools sync.Map
)

func toolLabel(name string) string {
	if _, ok := knownTools.Load(name); ok {
		return name
	}

	return unknownTool
}

func recordToolCall(rec *callRecord, res *mcp.CallToolResult, err error) {
	tool := toolLabel(rec.tool)

	toolCalls.WithLabelValues(tool).Inc()

	if err != nil || (res != nil && res.IsError) {
		toolErrors.WithLabelValues(tool).Inc()
	}

	if len(rec.steps) > 0 {
		toolShrunk.WithLabelValues(tool).Inc()
	}

	if rec.refused {
		toolRefused.WithLabelValues(tool).Inc()
	}

	if res != nil {
		toolResultBytes.WithLabelValues(tool).Observe(float64(rec.bytes))
	}
}

// instrumentedTransport counts the requests to the Dasha API. A redirect is a
// request of its own.
type instrumentedTransport struct {
	inner http.RoundTripper
}

func (t instrumentedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	start := time.Now()
	resp, err := t.inner.RoundTrip(req)
	apiDuration.Observe(time.Since(start).Seconds())
	apiRequests.WithLabelValues(apiCode(resp, err)).Inc()

	return resp, err //nolint:wrapcheck
}

func apiCode(resp *http.Response, err error) string {
	if err == nil {
		return telemetry.CodeClass(resp.StatusCode)
	}

	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}

	if ne, ok := errors.AsType[net.Error](err); ok && ne.Timeout() {
		return "timeout"
	}

	return "error"
}
