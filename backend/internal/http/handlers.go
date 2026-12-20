package http

import (
	"github.com/dbulashev/dasha/internal/activity"
	"github.com/dbulashev/dasha/internal/autosnapshot"
	"github.com/dbulashev/dasha/internal/config"
	"github.com/dbulashev/dasha/internal/healthscore"
	"github.com/dbulashev/dasha/internal/hotobjects"
	"github.com/dbulashev/dasha/internal/logs"
	"github.com/dbulashev/dasha/internal/metrics"
	"github.com/dbulashev/dasha/internal/pat"
	"github.com/dbulashev/dasha/internal/piicatalog"
	"github.com/dbulashev/dasha/internal/querystats"
	"github.com/dbulashev/dasha/internal/repository"
	"github.com/dbulashev/dasha/internal/statio"
	"github.com/dbulashev/dasha/internal/statlock"
)

type Handlers struct {
	cfg       *config.Config
	repo      repository.Repository
	metrics   *metrics.Service
	logs      logs.Service
	scorer    *healthscore.Scorer
	fleet     *healthscore.Fleet
	activity  *activity.Sampler
	pii       *piicatalog.Reader
	snapshots *autosnapshot.ManualCapturer
	hot       *hotobjects.Reader
	pats      *pat.Service

	tokenAdmin         *pat.Admin
	autosnapshotCfg    *autosnapshot.ConfigService
	autosnapshotStatus *autosnapshot.StatusReader
	queryStats         *querystats.Service
	snapshotCatalog    *querystats.SnapshotCatalog
	ioHistory          *statio.HistoryReader
	lockHistory        *statlock.HistoryReader
}

// Built in internal/deps. The storage-backed ones are nil without storage, and
// their endpoints answer 501.
type Services struct {
	Scorer     *healthscore.Scorer
	Fleet      *healthscore.Fleet
	Activity   *activity.Sampler
	PATs       *pat.Service
	TokenAdmin *pat.Admin

	PII                *piicatalog.Reader
	Snapshots          *autosnapshot.ManualCapturer
	Hot                *hotobjects.Reader
	AutosnapshotCfg    *autosnapshot.ConfigService
	AutosnapshotStatus *autosnapshot.StatusReader
	QueryStats         *querystats.Service
	SnapshotCatalog    *querystats.SnapshotCatalog
	IOHistory          *statio.HistoryReader
	LockHistory        *statlock.HistoryReader
}

func NewDashaHandlers(
	cfg *config.Config, repo repository.Repository, ms *metrics.Service, logsSvc logs.Service, svc Services,
) *Handlers {
	return &Handlers{
		cfg: cfg, repo: repo, metrics: ms, logs: logsSvc,
		scorer:             svc.Scorer,
		fleet:              svc.Fleet,
		activity:           svc.Activity,
		pii:                svc.PII,
		snapshots:          svc.Snapshots,
		hot:                svc.Hot,
		pats:               svc.PATs,
		tokenAdmin:         svc.TokenAdmin,
		autosnapshotCfg:    svc.AutosnapshotCfg,
		autosnapshotStatus: svc.AutosnapshotStatus,
		queryStats:         svc.QueryStats,
		snapshotCatalog:    svc.SnapshotCatalog,
		ioHistory:          svc.IOHistory,
		lockHistory:        svc.LockHistory,
	}
}

const maxLimit = 1000

func paginationDefaults(limitPtr, offsetPtr *int, defaultLimit int) (int, int) {
	limit := defaultLimit
	if limitPtr != nil {
		limit = *limitPtr
	}

	if limit <= 0 {
		limit = defaultLimit
	}

	if limit > maxLimit {
		limit = maxLimit
	}

	offset := 0
	if offsetPtr != nil {
		offset = *offsetPtr
	}

	if offset < 0 {
		offset = 0
	}

	return limit, offset
}

// A nil slice serializes as null.
func emptyIfNil[T any](items []T) []T {
	if items == nil {
		return []T{}
	}

	return items
}

func pageOf[T any](items []T, limit, offset int) []T {
	// Empty, not nil, so it serializes as an array.
	if offset >= len(items) {
		return []T{}
	}

	items = items[offset:]
	if len(items) > limit {
		items = items[:limit]
	}

	return items
}
