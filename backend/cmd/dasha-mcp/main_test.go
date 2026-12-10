package main

import (
	"os"
	"testing"
)

func TestResolveMetricsListen(t *testing.T) {
	const env = "DASHA_MCP_METRICS_LISTEN"

	for _, tc := range []struct {
		name string
		opts options
		env  *string
		want string
	}{
		{name: "stdio default", want: ""},
		{name: "http default", opts: options{httpAddr: ":8765"}, want: ":9090"},
		{name: "env in stdio", env: ptr(":9300"), want: ":9300"},
		{name: "empty env turns off http", opts: options{httpAddr: ":8765"}, env: ptr(""), want: ""},
		{name: "flag wins over env", opts: options{metricsListen: ":9400", metricsListenSet: true}, env: ptr(":9300"), want: ":9400"},
		{name: "empty flag turns off http", opts: options{httpAddr: ":8765", metricsListenSet: true}, want: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(env, "")
			if tc.env == nil {
				os.Unsetenv(env)
			} else {
				t.Setenv(env, *tc.env)
			}

			if got := resolveMetricsListen(tc.opts); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func ptr(s string) *string { return &s }

func TestSharePort(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{":9090", ":9090", true},
		{"0.0.0.0:9090", ":9090", true},
		{"127.0.0.1:9090", "[::]:9090", true},
		{"127.0.0.1:9090", "127.0.0.1:9090", true},
		{"127.0.0.1:9090", "10.0.0.1:9090", false},
		{":8765", ":9090", false},
		{":0", ":0", false},
		{":8765", "", false},
		{"", ":9090", false},
	} {
		if got := sharePort(tc.a, tc.b); got != tc.want {
			t.Errorf("sharePort(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
}
