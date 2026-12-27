package background

import (
	"cmp"
	"slices"
	"strings"
	"time"
)

type Record struct {
	Timestamp time.Time
	Host      string // cluster host; "" when not identified
	Severity  string
	Text      string
	Context   string
}

// Units are those of pg_settings.
type Settings struct {
	LogCheckpoints             bool
	LogAutovacuumMinDurationMs int
	MaxWALSizeMB               int64
	CheckpointTimeoutS         int64
	LcMessages                 string
	InRecovery                 bool
}

// Settings is nil when the host did not answer. Vacuums leaves out the records
// counted in NotParsed. Canceled leaves out autoanalyze and BRIN summarization.
type HostSummary struct {
	Host                 string
	Settings             *Settings
	CheckpointsWAL       int
	CheckpointsTime      int
	CheckpointsRequested int
	CheckpointsOther     int
	Vacuums              int
	Canceled             int
	NotParsed            int
}

type Report struct {
	UnmatchedHost int
	Findings      []Finding
	Hosts         []HostSummary
}

type Collector struct {
	hosts     map[string]*hostStats
	unmatched int
}

func NewCollector() *Collector {
	return &Collector{hosts: map[string]*hostStats{}, unmatched: 0}
}

func (c *Collector) Add(r Record) {
	if r.Host == "" {
		if newHostStats().add(r) {
			c.unmatched++
		}

		return
	}

	h, ok := c.hosts[r.Host]
	if !ok {
		h = newHostStats()
		c.hosts[r.Host] = h
	}

	h.add(r)
}

// A host missing from settings did not answer. Records of a host missing from
// hosts are not reported.
func (c *Collector) Build(hosts []string, settings map[string]Settings) Report {
	rep := Report{
		UnmatchedHost: c.unmatched,
		Findings:      nil,
		Hosts:         make([]HostSummary, 0, len(hosts)),
	}

	stats := make([]*hostStats, 0, len(hosts))
	known := make([]*Settings, 0, len(hosts))

	for _, host := range hosts {
		h, ok := c.hosts[host]
		if !ok {
			h = newHostStats()
		}

		h.sort()

		var s *Settings
		if v, ok := settings[host]; ok {
			s = &v
		}

		stats = append(stats, h)
		known = append(known, s)
		rep.Hosts = append(rep.Hosts, h.summary(host, s))
	}

	for _, r := range rules {
		for i, h := range stats {
			for _, f := range r.find(h, known[i]) {
				f.Code = r.code
				f.Host = hosts[i]
				rep.Findings = append(rep.Findings, f)
			}
		}
	}

	return rep
}

type checkpoint struct {
	at    time.Time
	cause cause
}

type span struct {
	first, last time.Time
}

func (s *span) add(t time.Time) {
	if s.first.IsZero() || t.Before(s.first) {
		s.first = t
	}

	if t.After(s.last) {
		s.last = t
	}
}

type cancellations struct {
	count int
	seen  span
}

type hostStats struct {
	checkpoints    []checkpoint
	walSizeChanged time.Time
	canceled       map[string]*cancellations // "" holds those without a table name
	vacuums        []vacuum                  // only those that pass a threshold
	vacuumCount    int
	notParsed      int
}

func newHostStats() *hostStats {
	return &hostStats{canceled: map[string]*cancellations{}} //nolint:exhaustruct
}

// Returns false for a record the report does not use.
func (h *hostStats) add(r Record) bool {
	switch {
	case strings.HasPrefix(r.Text, checkpointPrefix):
		h.checkpoints = append(h.checkpoints, checkpoint{at: r.Timestamp, cause: parseCause(r.Text)})
	case isWALSizeChange(r.Text):
		if r.Timestamp.After(h.walSizeChanged) {
			h.walSizeChanged = r.Timestamp
		}
	case isVacuum(r.Text):
		h.addVacuum(r)
	case strings.HasPrefix(r.Text, canceledPrefix) && strings.EqualFold(r.Severity, severityError):
		return h.addCanceled(r)
	default:
		return false
	}

	return true
}

func (h *hostStats) addVacuum(r Record) {
	v, ok := parseVacuum(r.Timestamp, r.Text)
	if !ok {
		h.notParsed++

		return
	}

	h.vacuumCount++

	if v.holdsDead() || v.repeatsIndexScans() {
		h.vacuums = append(h.vacuums, v)
	}
}

func (h *hostStats) addCanceled(r Record) bool {
	table, ok := canceledTable(r.Context)
	if !ok {
		return false
	}

	c := h.canceled[table]
	if c == nil {
		c = &cancellations{} //nolint:exhaustruct
		h.canceled[table] = c
	}

	c.count++
	c.seen.add(r.Timestamp)

	return true
}

func (h *hostStats) sort() {
	slices.SortFunc(h.checkpoints, func(a, b checkpoint) int {
		return cmp.Or(a.at.Compare(b.at), cmp.Compare(a.cause, b.cause))
	})
}

func (h *hostStats) countCauses() (byCause [causeOther + 1]int) {
	for _, c := range h.checkpoints {
		byCause[c.cause]++
	}

	return byCause
}

func (h *hostStats) summary(host string, s *Settings) HostSummary {
	n := h.countCauses()

	canceled := 0
	for _, c := range h.canceled {
		canceled += c.count
	}

	return HostSummary{
		Host:                 host,
		Settings:             s,
		CheckpointsWAL:       n[causeWAL],
		CheckpointsTime:      n[causeTime],
		CheckpointsRequested: n[causeRequested],
		CheckpointsOther:     n[causeOther],
		Vacuums:              h.vacuumCount,
		Canceled:             canceled,
		NotParsed:            h.notParsed,
	}
}
