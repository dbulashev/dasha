package telemetry

import "sync"

// RegisterProcess adds the metrics Serve registers, without serving them. Once
// per test binary: Registry outlives a run under -count=N.
var RegisterProcess = sync.OnceValue(func() error { //nolint:gochecknoglobals
	return registerProcess(Registry, ModeAPI)
})
