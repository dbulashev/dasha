package mcpserver

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestDashaClient_CrossOriginRedirectKeepsTheToken(t *testing.T) {
	t.Parallel()

	var gotKey atomic.Value

	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKey.Store(r.Header.Get("X-API-Key"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[]`))
	}))
	t.Cleanup(target.Close)

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+r.URL.Path, http.StatusFound)
	}))
	t.Cleanup(origin.Close)

	c, err := NewDashaClient(Config{DashaURL: origin.URL, Token: "dasha_pat_secret"}) //nolint:exhaustruct
	if err != nil {
		t.Fatalf("NewDashaClient: %v", err)
	}

	if _, err = c.Clusters(context.Background()); err == nil {
		t.Error("Clusters must fail rather than follow a redirect to another origin")
	}

	if k, _ := gotKey.Load().(string); k != "" {
		t.Errorf("redirect target received X-API-Key %q, want none", k)
	}
}

func TestDashaClient_SameOriginRedirectIsFollowed(t *testing.T) {
	t.Parallel()

	var gotKey atomic.Value

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/moved" {
			http.Redirect(w, r, "/moved", http.StatusFound)

			return
		}

		gotKey.Store(r.Header.Get("X-API-Key"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[]`))
	}))
	t.Cleanup(srv.Close)

	c, err := NewDashaClient(Config{DashaURL: srv.URL, Token: "dasha_pat_secret"}) //nolint:exhaustruct
	if err != nil {
		t.Fatalf("NewDashaClient: %v", err)
	}

	if _, err = c.Clusters(context.Background()); err != nil {
		t.Fatalf("Clusters over a same-origin redirect: %v", err)
	}

	if k, _ := gotKey.Load().(string); k != "dasha_pat_secret" {
		t.Errorf("same-origin redirect target received X-API-Key %q, want the token", k)
	}
}

func TestStatusError_ServiceUnavailable(t *testing.T) {
	t.Parallel()

	resp := func(retryAfter string) *http.Response {
		h := http.Header{}
		if retryAfter != "" {
			h.Set("Retry-After", retryAfter)
		}

		return &http.Response{StatusCode: http.StatusServiceUnavailable, Header: h} //nolint:exhaustruct
	}

	for _, tc := range []struct {
		name       string
		retryAfter string
		body       string
		want       string
	}{
		{"busy with Retry-After", "30", `{"message":"fleet is being scored"}`, "dasha: busy (503) on op — retry in 30 s"},
		{"busy without Retry-After", "", `{"message":"fleet is being scored"}`, "dasha: busy (503) on op — retry later"},
		{"busy without a body", "", "", "dasha: busy (503) on op — retry later"},
		{"starting up", "", `{"message":"m","reason":"starting_up"}`, "starting up — "},
		{"out of connections", "", `{"message":"m","reason":"too_many_connections"}`, "out of connections — "},
		{"not responding", "", `{"message":"m","reason":"not_responding"}`, "not responding — "},
		{"unknown reason", "", `{"message":"m","reason":"melted"}`, "dasha: instance unavailable (503) on op"},
		{"reason wins over Retry-After", "30", `{"message":"m","reason":"starting_up"}`, "starting up — "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got := statusError("op", resp(tc.retryAfter), []byte(tc.body)).Error()

			if !strings.Contains(got, tc.want) {
				t.Errorf("got %q, want it to contain %q", got, tc.want)
			}

			if !strings.Contains(tc.body, "reason") {
				return
			}

			if !strings.HasPrefix(got, "dasha: instance unavailable (503) on op") {
				t.Errorf("got %q, want an instance-unavailable message", got)
			}

			for _, banned := range []string{"busy", "retry in"} {
				if strings.Contains(got, banned) {
					t.Errorf("got %q, must not mention %q", got, banned)
				}
			}
		})
	}
}

// Undeclared on most operations, the 503 still reaches statusError with its body.
func TestDashaClient_InstanceUnavailableThroughPick(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"message":"m","reason":"not_responding"}`))
	}))
	t.Cleanup(srv.Close)

	c, err := NewDashaClient(Config{DashaURL: srv.URL, Token: "dasha_pat_secret"}) //nolint:exhaustruct
	if err != nil {
		t.Fatalf("NewDashaClient: %v", err)
	}

	_, err = c.InstanceInfo(t.Context(), "c", "i")
	if err == nil || !strings.Contains(err.Error(), "instance unavailable (503) on instance_info: not responding") {
		t.Fatalf("got %v, want an instance-unavailable error", err)
	}
}
