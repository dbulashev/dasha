package telemetry

import (
	"context"
	"errors"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestJobDoneSkipsShutdown(t *testing.T) {
	t.Parallel()

	const job = "test_job_shutdown"

	ctx, cancel := context.WithCancel(t.Context())

	errorsBefore := testutil.ToFloat64(jobErrors.WithLabelValues(job))
	successBefore := testutil.ToFloat64(jobLastSuccess.WithLabelValues(job))

	JobDone(ctx, job, errors.New("storage down"))

	if got := testutil.ToFloat64(jobErrors.WithLabelValues(job)) - errorsBefore; got != 1 {
		t.Fatalf("job errors grew by %v, want 1", got)
	}

	cancel()

	JobDone(ctx, job, context.Canceled)
	JobDone(ctx, job, nil)

	if got := testutil.ToFloat64(jobErrors.WithLabelValues(job)) - errorsBefore; got != 1 {
		t.Errorf("job errors after shutdown grew by %v, want 1", got)
	}

	if got := testutil.ToFloat64(jobLastSuccess.WithLabelValues(job)); got != successBefore {
		t.Errorf("last success after shutdown = %v, want %v", got, successBefore)
	}
}
