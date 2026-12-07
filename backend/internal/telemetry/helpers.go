package telemetry

//nolint:gochecknoglobals
var (
	HTTPBuckets = []float64{0.025, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 25, 60}
	SQLBuckets  = []float64{0.005, 0.025, 0.1, 0.25, 1, 2.5, 10, 30}
	// UpstreamBuckets cover VictoriaMetrics, log sources and the API behind dasha-mcp.
	UpstreamBuckets = []float64{0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30}
	// TickBuckets cover one autosnapshot tick.
	TickBuckets = []float64{0.5, 1, 2.5, 5, 10, 20, 30, 60, 120}
)

var codeClasses = [...]string{"1xx", "2xx", "3xx", "4xx", "5xx"} //nolint:gochecknoglobals

// CodeClass maps an HTTP status to its class label; anything outside 100–599 is "other".
func CodeClass(code int) string {
	if code < 100 || code >= 600 {
		return "other"
	}

	return codeClasses[code/100-1]
}
