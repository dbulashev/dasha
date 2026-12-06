package httpx

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestClientIP(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		remote string
		xff    []string
		want   string
	}{
		{"no header", "203.0.113.7:5000", nil, "203.0.113.7"},
		{"remote address without port", "203.0.113.7", nil, "203.0.113.7"},
		{"public peer, forged header", "203.0.113.7:5000", []string{"198.51.100.1"}, "203.0.113.7"},
		{"private proxy", "10.0.0.2:5000", []string{"198.51.100.1"}, "198.51.100.1"},
		{"chain of private proxies", "10.0.0.2:5000", []string{"198.51.100.1, 192.168.1.5", "172.16.0.9"}, "198.51.100.1"},
		{"forged hop left of a public one", "127.0.0.1:5000", []string{"1.2.3.4, 198.51.100.1"}, "198.51.100.1"},
		{"loopback and link-local proxies", "127.0.0.1:5000", []string{"198.51.100.1, 169.254.1.1"}, "198.51.100.1"},
		{"garbage in the header", "10.0.0.2:5000", []string{"198.51.100.1, not-an-ip"}, "10.0.0.2"},
		{"empty header", "10.0.0.2:5000", []string{""}, "10.0.0.2"},
		{"all hops trusted", "10.0.0.2:5000", []string{" 192.168.1.5 ,10.0.0.3"}, "192.168.1.5"},
		{"ipv6 peer", "[2001:db8::1]:5000", nil, "2001:db8::1"},
		{"ipv6 behind private ipv6 proxy", "[fd00::2]:5000", []string{"[2001:db8::1]"}, "2001:db8::1"},
		{"ipv6 public peer, forged header", "[2001:db8::1]:5000", []string{"198.51.100.1"}, "2001:db8::1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			r := httptest.NewRequest(http.MethodGet, "/", nil)
			r.RemoteAddr = tc.remote

			for _, v := range tc.xff {
				r.Header.Add("X-Forwarded-For", v)
			}

			assert.Equal(t, tc.want, ClientIP(r))
		})
	}
}
