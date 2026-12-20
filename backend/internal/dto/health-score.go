package dto

type HealthScoreXidWraparoundDatabase struct {
	Database string
	XidAge   int64
}

type HealthScoreTableReloption struct {
	Schema     string
	Table      string
	RelOptions string
}

type HealthScoreLowHotUpdateTable struct {
	Schema     string
	Table      string
	Updates    int64
	HotUpdates int64
	HotRatio   float64
}

type HealthScoreHighDeadRatioTable struct {
	Schema     string
	Table      string
	LiveTuples int64
	DeadTuples int64
	DeadRatio  float64
	ColdIdx    *int // 1-based position in the ColdArgs; nil unless cold
}

type HealthScoreHorizonBlockingSession struct {
	PID                 int32
	Database            string
	Username            string
	BackendType         string
	State               string
	WaitEventType       string
	WaitEvent           string
	XactDurationSeconds float64
	BackendXmin         string
	Query               string
}

// No Connections and Replication: they are instance-wide.
type HealthScoreDatabaseMetrics struct {
	Database  string
	SizeBytes int64

	// Performance
	CacheHitRatio     float64
	CacheSampleBlocks int64

	// Storage
	MaxDeadRatio    float64
	AvgDeadRatio    float64
	TablesHighBloat int

	// Maintenance
	MaxXidAge                int64
	VacuumBacklogTables      int
	MaxOverdueVacuumAgeHours float64
	TablesNeverVacuumed      int

	// HOT updates
	HotUpdateRatio     float64
	NewpageUpdateRatio float64
}

// The SQL refers to tables by their position here.
type ColdArgs struct {
	Schemas []string
	Tables  []string
	Writes  []int64
}

// A cold table autovacuum will not reach; Idx is its 1-based position in ColdArgs.
type HealthScoreColdTable struct {
	Idx             int
	DeadRatio       float64
	NeverVacuumed   bool
	RelfrozenxidAge int64
	SizeBytes       int64
}

type HealthScoreMetrics struct {
	// Standbys cannot run autovacuum/ANALYZE, so the maintenance category is dropped.
	InRecovery bool

	// The per-database metrics below describe this database, not the instance.
	Database string

	// Connections
	TotalConnections  int
	ActiveConnections int
	IdleInTransaction int
	// *TransactionDatabase is where the offending session runs; pg_stat_activity
	// is instance-wide, so it is usually not Database.
	IdleInTransactionDatabase  string
	LongestTransactionSeconds  float64
	LongestTransactionDatabase string
	MaxConnections             int

	// Performance
	CacheHitRatio        float64
	CacheSampleBlocks    int64
	TrackIoTimingEnabled bool

	// Storage
	MaxDeadRatio    float64
	AvgDeadRatio    float64
	TablesHighBloat int

	// Replication
	ReplicaCount         int
	MaxReplayLagSeconds  float64
	MaxLagBytes          int64
	DisconnectedReplicas int

	// Maintenance
	MaxXidAge                int64
	VacuumBacklogTables      int
	MaxOverdueVacuumAgeHours float64
	TablesNeverVacuumed      int
	AutovacuumEnabled        bool
	TrackCountsEnabled       bool
	TablesWithAutovacuumOff  int
	MaxRelfrozenxidAge       int64
	ColdMaxRelfrozenxidAge   int64
	// age(relfrozenxid) / effective autovacuum_freeze_max_age of the worst cold relation.
	ColdFreezeRatio float64

	// Horizon
	HorizonLagXids int64
	// Where the session holding the oldest backend_xmin runs.
	HorizonDatabase string

	// WAL & Checkpoint
	TimedCheckpoints     int64
	RequestedCheckpoints int64

	// Locks
	ActiveLockWaiters      int
	LongestLockWaitSeconds float64
	UngrantedLocks         int
	DeadlocksTotal         int64
	HeavyweightLocksTotal  int
	MaxLocksPerTransaction int

	// HOT updates / planner stats / WAL level
	HotUpdateRatio          float64
	NewpageUpdateRatio      float64
	StalePlannerStatsTables int
	WalLevel                string
	LogicalSlotsActive      int
}
