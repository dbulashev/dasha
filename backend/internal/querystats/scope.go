package querystats

import "github.com/dbulashev/dasha/internal/dto"

// queryid includes object OIDs, so it is unique only within a database: pairing
// by queryid alone would merge unrelated statements.
type Key struct {
	QueryID int64
	Datname string
}

func KeyOf(r dto.QueryReport) Key {
	return Key{QueryID: r.QueryID, Datname: r.Datname}
}

// Without a named database only the instance-wide reading is possible.
func ResolveScope(scope *string, database string) string {
	if database == "" || (scope != nil && *scope == dto.ScopeInstance) {
		return dto.ScopeInstance
	}

	return dto.ScopeDatabase
}

// Generations do not mix: with the database part of the key empty on one side
// only, nothing matches and every statement shows as both removed and added.
func compareScope(attributedA, attributedB bool, scope *string, database string) (string, bool) {
	if attributedA != attributedB {
		return "", false
	}

	if !attributedA {
		return dto.ScopeInstance, true
	}

	return ResolveScope(scope, database), true
}

// Also moves the matching share set into the *Pct fields. The repository reads
// every database, so a stored snapshot stays usable after switching database;
// this is the only place the narrowing happens.
func ScopeReport(rows []dto.QueryReport, scope, database string) []dto.QueryReport {
	out := make([]dto.QueryReport, 0, len(rows))

	for _, r := range rows {
		if scope == dto.ScopeInstance {
			r.RowsPct = r.RowsPctInstance
			r.CallsPct = r.CallsPctInstance
			r.TotalTimePct = r.TotalTimePctInstance
			r.IoTimePct = r.IoTimePctInstance
			r.CpuTimePct = r.CpuTimePctInstance
			r.SharedBlksDirtiedPct = r.SharedBlksDirtiedPctInstance
			r.SharedBlksWrittenPct = r.SharedBlksWrittenPctInstance
			r.WalBytesPct = r.WalBytesPctInstance
			r.TempBlksPct = r.TempBlksPctInstance
		} else if r.Datname != database {
			continue
		}

		out = append(out, r)
	}

	return out
}

// Snapshot stats are pre-aggregated, so a query shared with a non-excluded user
// is kept as-is, as on the live side.
func excludeReportsByUser(reports []dto.QueryReport, exclude []string) []dto.QueryReport {
	if len(exclude) == 0 {
		return reports
	}

	excluded := make(map[string]struct{}, len(exclude))
	for _, u := range exclude {
		excluded[u] = struct{}{}
	}

	out := make([]dto.QueryReport, 0, len(reports))

	for _, r := range reports {
		if onlyExcludedUsers(r.Usernames, excluded) {
			continue
		}

		out = append(out, r)
	}

	return out
}

// Unknown attribution (no usernames) is kept.
func onlyExcludedUsers(usernames []string, excluded map[string]struct{}) bool {
	if len(usernames) == 0 {
		return false
	}

	for _, u := range usernames {
		if _, ok := excluded[u]; !ok {
			return false
		}
	}

	return true
}
