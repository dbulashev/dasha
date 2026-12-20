package httpx

import (
	"net"
	"net/http"
	"strings"
)

// Same algorithm and trusted ranges as echo.ExtractIPFromXFFHeader defaults:
// anything unparsable makes the whole header untrusted. The rate limiter keys
// anonymous callers by this address, so a forged header must not move it.
func ClientIP(r *http.Request) string {
	direct, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		direct = r.RemoteAddr
	}

	xffs := r.Header.Values("X-Forwarded-For")
	if len(xffs) == 0 {
		return direct
	}

	ips := append(strings.Split(strings.Join(xffs, ","), ","), direct)

	for i := len(ips) - 1; i >= 0; i-- {
		s := strings.TrimSpace(ips[i])
		s = strings.TrimPrefix(s, "[")
		s = strings.TrimSuffix(s, "]")
		ips[i] = s

		ip := net.ParseIP(s)
		if ip == nil {
			return direct
		}

		if !trustedProxy(ip) {
			return ip.String()
		}
	}

	// Every hop is trusted: the farthest one is the best guess.
	return ips[0]
}

func trustedProxy(ip net.IP) bool {
	return ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsPrivate()
}
