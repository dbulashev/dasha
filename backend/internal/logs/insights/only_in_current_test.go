package insights

import (
	"fmt"
	"testing"
)

func withText(r GroupRow, text string) GroupRow {
	r.QueryText = text

	return r
}

func withSum(r GroupRow, sum float64) GroupRow {
	r.Durations.Sum = sum

	return r
}

func TestOnlyInCurrentListsAStatementTheBaselineLacks(t *testing.T) {
	t.Parallel()

	const text = "SELECT * FROM payments WHERE id = $1"

	base := []GroupRow{row(42, "a", 10, 20)}
	cur := []GroupRow{
		row(42, "a", 10, 20),
		withSum(withCount(withText(row(77, "b", 5000, 5600), text), 30), 150000),
		withSum(withCount(withText(row(77, "c", 4000, 4100), text), 10), 40000),
	}

	got := OnlyInCurrent(hour(cur), hour(base))
	if got.Skipped != "" || got.Total != 1 || got.OtherQueryID != 0 || len(got.Statements) != 1 {
		t.Fatalf("only in current = %+v, want the one statement", got)
	}

	want := CurrentStatement{
		QueryID: 77, HasQueryID: true, QueryText: text,
		Count: 40, SumMs: 190000, P50Ms: 5000, P95Ms: 5600,
	}
	if got.Statements[0] != want {
		t.Errorf("statement = %+v, want %+v", got.Statements[0], want)
	}

	if rs := Compare(hour(cur), hour(base), true); len(rs) != 0 {
		t.Errorf("regressions = %+v, want none", rs)
	}
}

func TestOnlyInCurrentNamesWhyThereIsNoList(t *testing.T) {
	t.Parallel()

	rows := []GroupRow{row(42, "a", 10, 20)}

	tests := []struct {
		name    string
		rows    []GroupRow
		partial bool
		want    string
	}{
		{"cut short", rows, true, SkippedBaselinePartial},
		{"no plans", nil, false, SkippedBaselineNoPlans},
		{"cut short before any plan", nil, true, SkippedBaselinePartial},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			base := hour(tt.rows)
			base.Partial = tt.partial

			got := OnlyInCurrent(hour([]GroupRow{withText(row(77, "b", 10, 20), "SELECT 'x'")}), base)
			if got.Skipped != tt.want || len(got.Statements) != 0 || got.Total != 0 {
				t.Errorf("only in current = %+v, want no list and %q", got, tt.want)
			}
		})
	}
}

func TestOnlyInCurrentCountsAKnownTextUnderAnotherQueryID(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		curID, baseID int64
		wantOther     int
	}{
		{"another query id", 77, 42, 1},
		{"baseline without query ids", 77, 0, 1},
		{"current without query ids", 0, 42, 1},
		{"neither with query ids", 0, 0, 0},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := OnlyInCurrent(
				hour([]GroupRow{row(tt.curID, "a", 10, 20)}),
				hour([]GroupRow{row(tt.baseID, "a", 10, 20)}))

			if got.Total != 0 || len(got.Statements) != 0 || got.OtherQueryID != tt.wantOther {
				t.Errorf("only in current = %+v, want an empty list and %d left out", got, tt.wantOther)
			}
		})
	}
}

func TestOnlyInCurrentCutsTheListByTotalTimeOfEveryShape(t *testing.T) {
	t.Parallel()

	base := []GroupRow{row(42, "a", 10, 20)}

	var cur []GroupRow

	for i := range 12 {
		text := fmt.Sprintf("SELECT %c FROM payments", 'a'+i)
		cur = append(cur, withSum(withText(row(int64(100+i), "a", 10, 20), text), float64(1000+i)))
	}

	// The least by its dominant shape, the first by the sum of both.
	cur = append(cur, withSum(withText(row(100, "b", 10, 20), "SELECT a FROM payments"), 999))

	got := OnlyInCurrent(hour(cur), hour(base))
	if got.Total != 12 || len(got.Statements) != 10 {
		t.Fatalf("listed %d of %d, want 10 of 12", len(got.Statements), got.Total)
	}

	if first, last := got.Statements[0].QueryID, got.Statements[9].QueryID; first != 100 || last != 103 {
		t.Errorf("list runs from %d to %d, want from 100 to 103", first, last)
	}
}

func TestOnlyInCurrentKeepsANewFunctionWithAFamiliarNestedStatement(t *testing.T) {
	t.Parallel()

	base := []GroupRow{row(42, "a", 10, 20)}
	cur := []GroupRow{
		withSum(withText(row(77, "call", 900, 950), "SELECT recalc_orders($1)"), 9000),
		withSum(row(77, "a", 10, 20), 100),
	}

	got := OnlyInCurrent(hour(cur), hour(base))
	if got.Total != 1 || got.OtherQueryID != 0 || got.Statements[0].QueryText != "SELECT recalc_orders($1)" {
		t.Errorf("only in current = %+v, want the function", got)
	}
}

func TestOnlyInCurrentWeighsATextOverAllItsShapes(t *testing.T) {
	t.Parallel()

	const caller = "SELECT recalc_orders($1)"

	base := []GroupRow{row(42, "a", 80, 80)}
	cur := []GroupRow{
		withSum(withCount(row(77, "a", 80, 80), 12), 960),
		withSum(withCount(withText(row(77, "call1", 100, 100), caller), 6), 600),
		withSum(withCount(withText(row(77, "call2", 100, 100), caller), 6), 600),
	}

	got := OnlyInCurrent(hour(cur), hour(base))
	if got.Total != 1 || got.OtherQueryID != 0 {
		t.Fatalf("only in current = %+v, want the caller", got)
	}

	if s := got.Statements[0]; s.QueryText != caller || s.Count != 12 || s.SumMs != 1200 {
		t.Errorf("statement = %+v, want the caller with 12 plans and 1200 ms", s)
	}
}

func TestOnlyInCurrentLeavesNestedStatementsOutOfTheTotals(t *testing.T) {
	t.Parallel()

	base := []GroupRow{row(42, "a", 10, 20)}
	cur := []GroupRow{
		withSum(withCount(withText(row(77, "call", 10000, 10000), "SELECT recalc()"), 1), 10000),
		withSum(withCount(withText(row(77, "nested", 9000, 9000), "UPDATE totals SET n = $1"), 1), 9000),
		withSum(withCount(withText(row(78, "plain", 15000, 15000), "SELECT * FROM payments"), 1), 15000),
	}

	got := OnlyInCurrent(hour(cur), hour(base))
	if len(got.Statements) != 2 {
		t.Fatalf("only in current = %+v, want two statements", got)
	}

	if first := got.Statements[0].QueryID; first != 78 {
		t.Errorf("first = %d, want 78: the nested time must not lift the function", first)
	}

	if s := got.Statements[1]; s.Count != 1 || s.SumMs != 10000 {
		t.Errorf("function = %d plans, %v ms, want 1 and 10000", s.Count, s.SumMs)
	}
}

func TestOnlyInCurrentListsAnotherQuotedTable(t *testing.T) {
	t.Parallel()

	base := []GroupRow{withText(row(42, "a", 10, 20), `SELECT * FROM "users" WHERE "id" = $1`)}

	for _, id := range []int64{77, 0} {
		cur := []GroupRow{withText(row(id, "b", 5000, 5600), `SELECT * FROM "orders" WHERE "id" = $1`)}

		if got := OnlyInCurrent(hour(cur), hour(base)); got.Total != 1 || got.OtherQueryID != 0 {
			t.Errorf("query id %d: only in current = %+v, want the statement listed", id, got)
		}
	}
}

func TestOnlyInCurrentKeepsStatementsWithoutText(t *testing.T) {
	t.Parallel()

	base := []GroupRow{withText(row(42, "a", 10, 20), "")}
	cur := []GroupRow{withText(row(77, "a", 10, 20), "")}

	got := OnlyInCurrent(hour(cur), hour(base))
	if got.Total != 1 || got.OtherQueryID != 0 {
		t.Errorf("only in current = %+v, want the statement listed: no text matches no text", got)
	}
}
