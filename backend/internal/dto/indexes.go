package dto

import "time"

type IndexBloat struct {
	Schema     string
	Table      string
	Index      string
	BloatBytes int64
	IndexBytes int64
	Definition string
	Primary    bool
}

type IndexBtreeOnArray struct {
	Schema string
	Table  string
	Index  string
}

type IndexCaching struct {
	Schema  string
	Table   string
	Index   string
	HitRate float64
}

type IndexHitRate struct {
	Rate float64
}

type IndexInvalidOrNotReady struct {
	Table      string
	IndexName  string
	IsValid    bool
	IsReady    bool
	Constraint string
}

type IndexMissing struct {
	Schema                  string
	Table                   string
	PercentOfTimesIndexUsed *float64
	EstimatedRows           int64
}

type IndexSimilar1 struct {
	Schema                  string
	Table                   string
	I1UniqueIndexName       string
	I2IndexName             string
	I1UniqueIndexDefinition string
	I2IndexDefinition       string
	I1UsedInConstraint      string
	I2UsedInConstraint      string
}

type IndexSimilar2 struct {
	Schema  string
	Table   string
	FkName  string
	FkName2 string
}

type IndexSimilar3 struct {
	Schema                    string
	Table                     string
	I1IndexName               string
	I2IndexName               string
	SimplifiedIndexDefinition string
	I1IndexDefinition         string
	I2IndexDefinition         string
	I1UsedInConstraint        string
	I2UsedInConstraint        string
}

type IndexTopKBySize struct {
	Tablespace string
	Table      string
	Index      string
	Size       string
	SizeBytes  int64
}

type IndexUnused struct {
	Schema     string
	Table      string
	Index      string
	SizeBytes  int64
	IndexScans int64
}

// idx_scan is not replicated, so every host of a cluster has its own sample.
// With StatsReset nil, WindowDays falls back to postmaster uptime and understates the window.
// Root* is the only droppable unit: a child index of a partition cannot be dropped, so
// callers sum children up to the root; zero scans on a cold partition is just pruning.
type IndexScanSample struct {
	Schema        string
	Table         string
	Index         string
	RootSchema    string
	RootIndex     string
	RootTable     string
	IsPartitioned bool
	SizeBytes     int64
	IndexScans    int64
	StatsReset    *time.Time
	WindowDays    float64
	InRecovery    bool
}

type IndexHostSample struct {
	Instance string
	Sample   IndexScanSample
}

// An unreachable host must block a drop verdict: the index may serve all reads there.
type IndexClusterScans struct {
	Samples     []IndexHostSample
	Unreachable []string
}

type IndexUsage struct {
	Schema                  string
	Table                   string
	PercentOfTimesIndexUsed *float64
	EstimatedRows           int64
}
