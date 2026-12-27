package http

import (
	"context"
	"errors"
	"fmt"

	"github.com/dbulashev/dasha/gen/serverhttp"
	"github.com/dbulashev/dasha/internal/logs"
	"github.com/dbulashev/dasha/internal/logs/background"
	"github.com/dbulashev/dasha/internal/pkg/mapstruct"
)

func (s *Handlers) GetLogsBackground(
	ctx context.Context,
	req serverhttp.GetLogsBackgroundRequestObject,
) (serverhttp.GetLogsBackgroundResponseObject, error) {
	p := req.Params

	res, err := s.logs.Background(ctx, logs.BackgroundQuery{
		Cluster: string(p.ClusterName),
		From:    p.From,
		To:      p.To,
		Host:    deref(p.Host),
	})
	if err != nil {
		switch {
		case errors.Is(err, logs.ErrNotFound), errors.Is(err, logs.ErrDisabled):
			return serverhttp.GetLogsBackground404Response{}, nil
		case errors.Is(err, logs.ErrInvalid):
			return serverhttp.GetLogsBackground400Response{}, nil
		case errors.Is(err, logs.ErrUnsupported):
			return serverhttp.GetLogsBackground501Response{}, nil
		case errors.Is(err, logs.ErrTimeout):
			return serverhttp.GetLogsBackground504Response{}, nil
		case errors.Is(err, logs.ErrUpstream):
			return serverhttp.GetLogsBackground502JSONResponse{Message: upstreamMessage}, nil
		default:
			return nil, fmt.Errorf("GetLogsBackground | %w", err)
		}
	}

	return serverhttp.GetLogsBackground200JSONResponse(mapLogBackground(res)), nil
}

func mapLogBackground(res logs.BackgroundResult) serverhttp.LogBackgroundReport {
	out := serverhttp.LogBackgroundReport{ //nolint:exhaustruct
		Scanned:        res.Scanned,
		Partial:        res.Partial,
		PartialReasons: mapPartialReasons(res.PartialReasons),
		UnmatchedHost:  res.Report.UnmatchedHost,
		Findings:       mapstruct.SliceMap(res.Report.Findings, mapLogBackgroundFinding),
		Hosts:          mapstruct.SliceMap(res.Report.Hosts, mapLogBackgroundHost),
	}

	out.CoveredFrom, out.CoveredTo = spanBounds(res.Covered)

	return out
}

func mapLogBackgroundFinding(f background.Finding) serverhttp.LogBackgroundFinding {
	params := f.Params
	if params == nil {
		params = map[string]any{}
	}

	return serverhttp.LogBackgroundFinding{
		Code:      serverhttp.LogBackgroundFindingCode(f.Code),
		Host:      f.Host,
		FirstSeen: f.FirstSeen,
		LastSeen:  f.LastSeen,
		Params:    params,
		Tables: mapstruct.SliceMap(f.Tables, func(t background.TableValue) serverhttp.LogBackgroundTable {
			return serverhttp.LogBackgroundTable{Table: t.Table, Value: t.Value}
		}),
		TablesTotal:    f.TablesTotal,
		SearchMessage:  f.SearchMessage,
		SearchSeverity: f.SearchSeverity,
	}
}

func mapLogBackgroundHost(h background.HostSummary) serverhttp.LogBackgroundHost {
	out := serverhttp.LogBackgroundHost{ //nolint:exhaustruct
		Host:                 h.Host,
		CheckpointsWal:       h.CheckpointsWAL,
		CheckpointsTime:      h.CheckpointsTime,
		CheckpointsRequested: h.CheckpointsRequested,
		CheckpointsOther:     h.CheckpointsOther,
		Vacuums:              h.Vacuums,
		Canceled:             h.Canceled,
		NotParsed:            h.NotParsed,
	}

	if s := h.Settings; s != nil {
		out.Settings = &serverhttp.LogBackgroundSettings{
			LogCheckpoints:             s.LogCheckpoints,
			LogAutovacuumMinDurationMs: s.LogAutovacuumMinDurationMs,
			LcMessages:                 s.LcMessages,
			InRecovery:                 s.InRecovery,
		}
	}

	return out
}
