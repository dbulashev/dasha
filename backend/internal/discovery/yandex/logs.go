package yandex

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/yandex-cloud/go-genproto/yandex/cloud/mdb/postgresql/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type ServiceType int

const (
	ServicePostgreSQL ServiceType = iota
	// Connection pooler (Odyssey) log.
	ServicePooler
)

func (t ServiceType) proto() postgresql.StreamClusterLogsRequest_ServiceType {
	if t == ServicePooler {
		return postgresql.StreamClusterLogsRequest_POOLER
	}

	return postgresql.StreamClusterLogsRequest_POSTGRESQL
}

// Fields keys depend on the service type; Token resumes streaming right after this record.
type LogRecord struct {
	Timestamp time.Time
	Fields    map[string]string
	Token     string
}

type StreamLogsParams struct {
	ClusterID   string
	ServiceType ServiceType
	From, To    time.Time
	Filter      string   // native expression (host + severity only)
	Columns     []string // column_filter; empty = all columns
	RecordToken string   // cursor to resume from a previous read
}

// A bounded historical read; stops when fn returns false, the stream ends or ctx
// is cancelled.
func (sdk *SDK) StreamLogs(
	ctx context.Context,
	p StreamLogsParams,
	fn func(LogRecord) bool,
) error {
	client, err := sdk.Client(ctx)
	if err != nil {
		return fmt.Errorf("StreamLogs | %w", err)
	}

	req := &postgresql.StreamClusterLogsRequest{ //nolint:exhaustruct
		ClusterId:    p.ClusterID,
		ColumnFilter: p.Columns,
		ServiceType:  p.ServiceType.proto(),
		FromTime:     timestamppb.New(p.From),
		ToTime:       timestamppb.New(p.To),
		RecordToken:  p.RecordToken,
		Filter:       p.Filter,
	}

	stream, err := client.MDB().PostgreSQL().Cluster().StreamLogs(ctx, req)
	if err != nil {
		return fmt.Errorf("StreamLogs | open stream: %w", err)
	}

	for {
		msg, recvErr := stream.Recv()
		if errors.Is(recvErr, io.EOF) {
			return nil
		}

		if recvErr != nil {
			return fmt.Errorf("StreamLogs | recv: %w", recvErr)
		}

		rec := msg.GetRecord()
		if rec == nil {
			continue
		}

		if !fn(LogRecord{
			Timestamp: rec.GetTimestamp().AsTime(),
			Fields:    rec.GetMessage(),
			Token:     msg.GetNextRecordToken(),
		}) {
			return nil
		}
	}
}
