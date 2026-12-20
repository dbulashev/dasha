package dto

import "time"

// pg_stat_statements is a per-database view with instance-wide contents, so both
// scopes are valid readings of the same data.
const (
	ScopeDatabase = "database"
	ScopeInstance = "instance"
)

type QueryBlocked struct {
	LockedItem                            string
	BlockedPid                            int32
	BlockedDatabase                       string
	BlockedUser                           string
	BlockedQuery                          string
	BlockedDuration                       string
	BlockedDurationMs                     *float64
	BlockedMode                           string
	BlockingPid                           int32
	BlockingUser                          string
	StateOfBlockingProcess                string
	CurrentOrRecentQueryInBlockingProcess string
	BlockingDuration                      string
	BlockingDurationMs                    *float64
	BlockingMode                          string
}

type QueryRunning struct {
	Pid           int32
	State         string
	Source        string
	Duration      string
	Waiting       bool
	WaitEventType string
	WaitEvent     string
	ClientAddr    string
	Query         string
	StartedAt     time.Time
	DurationMs    float64
	User          string
	BackendType   string
}

type QueryTop10ByTime struct {
	QueryID    int64
	Datname    string
	ExecTime   string
	ExecTimeMs float64
	IoCpuPct   string
	IoPct      float64
	CpuPct     float64
	QueryTrunc string
}

type QueryTop10ByWal struct {
	QueryID    int64
	Datname    string
	WalVolume  string
	WalBytes   int64
	QueryTrunc string
}

type QueryTop10ChartItem struct {
	Metric  string
	QueryID int64
	Datname string
	Pct     float64
}

// Source is always filled: with nothing installed it names the one worth installing.
// Restricted: no pg_read_all_stats, so other users' statements have no queryid and text.
type QueryStatsStatus struct {
	Available  bool
	Enabled    bool
	Readable   bool
	Restricted bool
	Source     string
}

// *Pct are shares within Datname, *PctInstance within the instance; both are computed
// before truncation to the top, so they stay exact in a stored snapshot.
type QueryReport struct {
	QueryID                      int64
	Query                        string
	Usernames                    []string
	Datname                      string
	StddevExecTimeMs             *float64
	StddevPlanTimeMs             *float64
	Rows                         *int64
	RowsPct                      *float64
	RowsPctInstance              *float64
	Calls                        *int64
	CallsPct                     *float64
	CallsPctInstance             *float64
	TotalTimeMs                  *float64
	TotalTimePct                 *float64
	TotalTimePctInstance         *float64
	ExecTimeMs                   *float64
	MinExecTimeMs                *float64
	MaxExecTimeMs                *float64
	MeanExecTimeMs               *float64
	PlanTimeMs                   *float64
	MinPlanTimeMs                *float64
	MaxPlanTimeMs                *float64
	MeanPlanTimeMs               *float64
	IoTimeMs                     *float64
	IoTimePct                    *float64
	IoTimePctInstance            *float64
	CpuTimeMs                    *float64
	CpuTimePct                   *float64
	CpuTimePctInstance           *float64
	CacheHitRatio                *float64
	SharedBlksDirtiedPct         *float64
	SharedBlksDirtiedPctInstance *float64
	SharedBlksWrittenPct         *float64
	SharedBlksWrittenPctInstance *float64
	WalBytes                     *int64
	WalBytesPct                  *float64
	WalBytesPctInstance          *float64
	WalRecords                   *int64
	WalFpi                       *int64
	TempBlks                     *int64
	TempBlksPct                  *float64
	TempBlksPctInstance          *float64
}
