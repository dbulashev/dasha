package autosnapshot

import (
	"time"

	"github.com/robfig/cron/v3"

	"github.com/dbulashev/dasha/internal/pkg/cronsched"
)

// Judged by the newer of the stored snapshot and the last attempt, so a target that
// keeps failing to store is not retried on every daemon tick.
func (d *Daemon) dueForCapture(
	attempts map[string]time.Time,
	sched cron.Schedule,
	last map[string]time.Time,
	key string,
	now time.Time,
) bool {
	d.mu.Lock()
	defer d.mu.Unlock()

	t, ok := last[key]
	if a, tried := attempts[key]; tried && (!ok || a.After(t)) {
		t, ok = a, true
	}

	if ok && !cronsched.Due(sched, t, now) {
		return false
	}

	attempts[key] = now

	return true
}
