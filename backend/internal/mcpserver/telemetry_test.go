package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	clientmodel "github.com/prometheus/client_model/go"
)

type telArgs struct{}

func addTelTool(s *mcp.Server, name string, h func(ctx context.Context) *mcp.CallToolResult) {
	addTool(s, &mcp.Tool{Name: name}, //nolint:exhaustruct
		func(ctx context.Context, _ *mcp.CallToolRequest, _ telArgs) (*mcp.CallToolResult, any, error) {
			return h(ctx), nil, nil
		})
}

func textResult(text string) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}} //nolint:exhaustruct
}

// Not parallel: the unknown tool shares its label with any other test.
func TestToolTelemetry(t *testing.T) { //nolint:paralleltest
	ctx := context.Background()
	s := mcp.NewServer(&mcp.Implementation{Name: "tel", Version: "v0"}, nil) //nolint:exhaustruct

	addTelTool(s, "tel_ok", func(context.Context) *mcp.CallToolResult {
		return textResult(strings.Repeat("x", 5000))
	})
	addTelTool(s, "tel_is_error", func(context.Context) *mcp.CallToolResult {
		return errResult("boom")
	})
	addTelTool(s, "tel_shrunk", func(ctx context.Context) *mcp.CallToolResult {
		recordFrom(ctx).markShaped(true, []string{"limit=5"})

		return textResult("{}")
	})
	addTelTool(s, "tel_refused", func(ctx context.Context) *mcp.CallToolResult {
		recordFrom(ctx).markRefused()

		return errResult("too big")
	})

	s.AddReceivingMiddleware(budgetMiddleware(&DashaClient{}, nil)) //nolint:exhaustruct

	st, ct := mcp.NewInMemoryTransports()

	ss, err := s.Connect(ctx, st, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	defer ss.Close()

	cs, err := mcp.NewClient(&mcp.Implementation{Name: "c", Version: "v0"}, nil).Connect(ctx, ct, nil) //nolint:exhaustruct
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer cs.Close()

	unknownCalls := testutil.ToFloat64(toolCalls.WithLabelValues(unknownTool))
	unknownErrors := testutil.ToFloat64(toolErrors.WithLabelValues(unknownTool))

	for _, name := range []string{"tel_ok", "tel_is_error", "tel_shrunk", "tel_refused", "tel_missing"} {
		_, _ = cs.CallTool(ctx, &mcp.CallToolParams{Name: name}) //nolint:exhaustruct
	}

	for _, tc := range []struct {
		tool                             string
		calls, errs, shrunk, refused, rb float64
	}{
		{tool: "tel_ok", calls: 1, rb: 1},
		{tool: "tel_is_error", calls: 1, errs: 1, rb: 1},
		{tool: "tel_shrunk", calls: 1, shrunk: 1, rb: 1},
		{tool: "tel_refused", calls: 1, errs: 1, refused: 1, rb: 1},
	} {
		for _, m := range []struct {
			name string
			got  float64
			want float64
		}{
			{"calls", testutil.ToFloat64(toolCalls.WithLabelValues(tc.tool)), tc.calls},
			{"errors", testutil.ToFloat64(toolErrors.WithLabelValues(tc.tool)), tc.errs},
			{"shrunk", testutil.ToFloat64(toolShrunk.WithLabelValues(tc.tool)), tc.shrunk},
			{"refused", testutil.ToFloat64(toolRefused.WithLabelValues(tc.tool)), tc.refused},
			{"result_bytes count", float64(resultBytes(t, tc.tool).GetSampleCount()), tc.rb},
		} {
			if m.got != m.want {
				t.Errorf("%s{tool=%q} = %v, want %v", m.name, tc.tool, m.got, m.want)
			}
		}
	}

	if got := resultBytes(t, "tel_ok").GetSampleSum(); got != 5000 {
		t.Errorf("result_bytes sum{tool=tel_ok} = %v, want 5000", got)
	}

	if got := testutil.ToFloat64(toolCalls.WithLabelValues("tel_missing")); got != 0 {
		t.Errorf("calls{tool=tel_missing} = %v, want 0: a name the server does not know goes to %q", got, unknownTool)
	}

	if got := testutil.ToFloat64(toolCalls.WithLabelValues(unknownTool)) - unknownCalls; got != 1 {
		t.Errorf("calls{tool=unknown} grew by %v, want 1", got)
	}

	if got := testutil.ToFloat64(toolErrors.WithLabelValues(unknownTool)) - unknownErrors; got != 1 {
		t.Errorf("errors{tool=unknown} grew by %v, want 1", got)
	}
}

func resultBytes(t *testing.T, tool string) *clientmodel.Histogram {
	t.Helper()

	h, ok := toolResultBytes.WithLabelValues(tool).(prometheus.Histogram)
	if !ok {
		t.Fatalf("result_bytes{tool=%q} is not a histogram", tool)
	}

	ch := make(chan prometheus.Metric, 1)
	h.Collect(ch)

	var m clientmodel.Metric
	if err := (<-ch).Write(&m); err != nil {
		t.Fatal(err)
	}

	return m.GetHistogram()
}

func TestAPICode(t *testing.T) {
	t.Parallel()

	resp := func(code int) *http.Response {
		return &http.Response{StatusCode: code} //nolint:exhaustruct
	}

	for _, tc := range []struct {
		resp *http.Response
		err  error
		want string
	}{
		{resp: resp(http.StatusOK), want: "2xx"},
		{resp: resp(http.StatusFound), want: "3xx"},
		{resp: resp(http.StatusUnauthorized), want: "4xx"},
		{resp: resp(http.StatusServiceUnavailable), want: "5xx"},
		{err: fmt.Errorf("get: %w", context.DeadlineExceeded), want: "timeout"},
		{err: &net.DNSError{IsTimeout: true}, want: "timeout"}, //nolint:exhaustruct
		{err: context.Canceled, want: "error"},
		{err: errors.New("connection refused"), want: "error"},
	} {
		if got := apiCode(tc.resp, tc.err); got != tc.want {
			t.Errorf("apiCode(%v, %v) = %q, want %q", tc.resp, tc.err, got, tc.want)
		}
	}
}

// Not parallel: other tests in the package call the API too.
func TestAPIRequestsCounted(t *testing.T) { //nolint:paralleltest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	c, err := NewDashaClient(Config{DashaURL: srv.URL, Token: "t"}) //nolint:exhaustruct
	if err != nil {
		t.Fatalf("NewDashaClient: %v", err)
	}

	before5xx := testutil.ToFloat64(apiRequests.WithLabelValues("5xx"))
	beforeCount := histogramSamples(t)

	_, _ = c.Clusters(context.Background())

	if got := testutil.ToFloat64(apiRequests.WithLabelValues("5xx")) - before5xx; got != 1 {
		t.Errorf("api_requests_total{code=5xx} grew by %v, want 1", got)
	}

	if got := histogramSamples(t) - beforeCount; got != 1 {
		t.Errorf("api_request_duration_seconds count grew by %d, want 1", got)
	}
}

func histogramSamples(t *testing.T) uint64 {
	t.Helper()

	var m clientmodel.Metric
	if err := apiDuration.Write(&m); err != nil {
		t.Fatal(err)
	}

	return m.GetHistogram().GetSampleCount()
}
