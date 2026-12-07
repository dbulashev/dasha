package logs

import (
	"context"
	"errors"
	"time"

	"github.com/dbulashev/dasha/internal/logs/source"
)

// scanLimits bounds one read of a window; a zero limit is no limit.
type scanLimits struct {
	MaxRecords int
	MaxBytes   int64
	// MaxRecordBytes caps what one record CapRecord accepts is charged against
	// MaxBytes; any other record is charged in full.
	MaxRecordBytes int64
	CapRecord      func(source.Record) bool
}

// scanStats says what the read consumed and why it ended.
type scanStats struct {
	Records int
	// Bytes counts field values, and only under a byte budget.
	Bytes int64
	// Capped means a limit ended the read before the window was exhausted.
	Capped bool
	// Partial means the source gave up and cannot hand out a cursor to resume.
	Partial bool
}

func (s *service) searchLimits() scanLimits {
	return scanLimits{MaxRecords: s.cfg.MaxScan, MaxBytes: 0, MaxRecordBytes: 0, CapRecord: nil}
}

// scan streams a window record by record. A record visit rejects is neither
// counted nor charged, and ends the read: callers use that to look ahead
// without consuming.
func (s *service) scan(
	ctx context.Context,
	b binding,
	params source.StreamParams,
	limits scanLimits,
	visit func(source.Record) bool,
) (scanStats, error) {
	var st scanStats

	start := time.Now()

	err := b.provider.Stream(ctx, params, func(rec source.Record) bool {
		if !visit(rec) {
			return false
		}

		st.Records++

		if limits.MaxBytes > 0 {
			n := recordBytes(rec)
			if limits.MaxRecordBytes > 0 && n > limits.MaxRecordBytes &&
				limits.CapRecord != nil && limits.CapRecord(rec) {
				n = limits.MaxRecordBytes
			}

			st.Bytes += n
		}

		if limits.MaxRecords > 0 && st.Records >= limits.MaxRecords {
			st.Capped = true

			return false
		}

		if limits.MaxBytes > 0 && st.Bytes >= limits.MaxBytes {
			st.Capped = true

			return false
		}

		return true
	})
	if err != nil {
		st.Partial = errors.Is(err, source.ErrPartial)
		err = s.classify(ctx, err)
	}

	recordLogRead(b.sourceName, start, err)

	return st, err
}

func recordBytes(rec source.Record) int64 {
	var n int64
	for _, v := range rec.Fields {
		n += int64(len(v))
	}

	return n
}
