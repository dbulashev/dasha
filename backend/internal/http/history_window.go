package http

import "time"

const (
	defaultHistoryPoints = 200
	maxHistoryPoints     = 1000

	// Bodies are read per bucket but capture headers whole, hence the cap.
	maxHistoryWindow = 31 * 24 * time.Hour
)

// An inverted period collapses to empty rather than meaning "everything".
func historyWindow(from, to time.Time) (time.Time, time.Time) {
	if to.Before(from) {
		return to, to
	}

	if to.Sub(from) > maxHistoryWindow {
		from = to.Add(-maxHistoryWindow)
	}

	return from, to
}

func historyPoints(p *int) int {
	if p == nil || *p <= 0 {
		return defaultHistoryPoints
	}

	if *p > maxHistoryPoints {
		return maxHistoryPoints
	}

	return *p
}
