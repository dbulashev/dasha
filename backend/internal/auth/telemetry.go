package auth

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/dbulashev/dasha/internal/telemetry"
)

// Limiter names of dasha_http_rate_limited_total.
const (
	LimiterAPI         = "api"
	LimiterLogs        = "logs"
	LimiterLogsCompare = "logs_compare"
)

const (
	reasonUnauthenticated = "unauthenticated"
	reasonCasbin          = "casbin"
	reasonPIIGate         = "pii_gate"
	reasonHTTPSRequired   = "https_required"
)

//nolint:gochecknoglobals
var (
	rateLimited = promauto.With(telemetry.Registry).NewCounterVec(prometheus.CounterOpts{ //nolint:exhaustruct
		Name: "dasha_http_rate_limited_total",
		Help: "API requests answered 429, by limiter.",
	}, []string{"limiter"})

	authRejections = promauto.With(telemetry.Registry).NewCounterVec(prometheus.CounterOpts{ //nolint:exhaustruct
		Name: "dasha_http_auth_rejections_total",
		Help: "Requests refused by authentication or authorization, by reason; an OIDC redirect to the login page counts as unauthenticated.",
	}, []string{"reason"})
)

func countRejection(reason string) {
	authRejections.WithLabelValues(reason).Inc()
}
