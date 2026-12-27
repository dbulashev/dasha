package background

import (
	"fmt"
	"math/rand/v2"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	host1 = "db-1"
	host2 = "db-2"
)

var (
	base = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	gb1 = Settings{ //nolint:exhaustruct
		LogCheckpoints:     true,
		MaxWALSizeMB:       1024,
		CheckpointTimeoutS: 300,
	}
)

func logAt(host string, at time.Time, text string) Record {
	return Record{Timestamp: at, Host: host, Severity: "LOG", Text: text, Context: ""}
}

// The first checkpoint is at from, the others follow every step.
func checkpoints(host string, from time.Time, step time.Duration, n int, flags string) []Record {
	out := make([]Record, 0, n)
	for i := range n {
		out = append(out, logAt(host, from.Add(time.Duration(i)*step), "checkpoint starting: "+flags))
	}

	return out
}

type vacuumSpec struct {
	table        string
	scans        int
	remain       int64
	notRemovable int64
	cutoff       int
	start        time.Time
	elapsed      time.Duration
}

func (v vacuumSpec) record(host string) Record {
	return logAt(host, v.start.Add(v.elapsed), fmt.Sprintf(`automatic vacuum of table "%s": index scans: %d
pages: 0 removed, 100 remain, 100 scanned (100.00%% of total)
tuples: 0 removed, %d remain, %d are dead but not yet removable
removable cutoff: %d, which was 5 XIDs old when operation ended
system usage: CPU: user: 0.10 s, system: 0.01 s, elapsed: %.2f s`,
		v.table, v.scans, v.remain, v.notRemovable, v.cutoff, v.elapsed.Seconds()))
}

func canceled(host string, at time.Time, context string) Record {
	return Record{Timestamp: at, Host: host, Severity: "ERROR", Text: "canceling autovacuum task", Context: context}
}

func build(recs []Record, hosts []string, settings map[string]Settings) Report {
	c := NewCollector()
	for _, r := range recs {
		c.Add(r)
	}

	return c.Build(hosts, settings)
}

func buildOne(recs []Record) Report {
	return build(recs, []string{host1}, map[string]Settings{host1: gb1})
}

func codes(rep Report) []string {
	out := make([]string, 0, len(rep.Findings))
	for _, f := range rep.Findings {
		out = append(out, f.Code)
	}

	return out
}

func wantCodes(t *testing.T, rep Report, want ...string) {
	t.Helper()

	if got := codes(rep); !slices.Equal(got, want) {
		t.Fatalf("findings = %v, want %v", got, want)
	}
}

func wantParams(t *testing.T, f Finding, want map[string]any) {
	t.Helper()

	if !reflect.DeepEqual(f.Params, want) {
		t.Errorf("%s params = %v, want %v", f.Code, f.Params, want)
	}
}

func TestParseCause(t *testing.T) {
	t.Parallel()

	tests := map[string]cause{
		"checkpoint starting: wal":                              causeWAL,
		"checkpoint starting: wal time":                         causeWAL,
		"checkpoint starting: time":                             causeTime,
		"checkpoint starting: shutdown immediate":               causeOther,
		"checkpoint starting: end-of-recovery immediate wait":   causeOther,
		"checkpoint starting: immediate force wait":             causeRequested,
		"checkpoint starting: fast force wait flush-unlogged":   causeRequested,
		"checkpoint starting: immediate force wait flush-all":   causeRequested,
		"checkpoint starting:":                                  causeRequested,
		"checkpoint starting: shutdown fast wal time flush-all": causeOther,
	}

	for text, want := range tests {
		if got := parseCause(text); got != want {
			t.Errorf("parseCause(%q) = %d, want %d", text, got, want)
		}
	}
}

// The samples are assembled from vacuumlazy.c of each major version, not
// captured from a server.
func TestParseVacuumVersions(t *testing.T) {
	t.Parallel()

	for _, version := range []int{14, 15, 16, 17, 18, 19} {
		t.Run(fmt.Sprintf("pg%d", version), func(t *testing.T) {
			t.Parallel()

			raw, err := os.ReadFile(fmt.Sprintf("testdata/vacuum_pg%d.txt", version))
			if err != nil {
				t.Fatal(err)
			}

			label := "removable cutoff"
			if version == 14 {
				label = "oldest xmin"
			}

			want := vacuum{
				at:           base,
				table:        "shop.public.orders",
				indexScans:   2,
				remain:       5_000_000,
				notRemovable: 1_200_000,
				cutoff:       cutoff{label: label, xid: 742},
				elapsed:      7200*time.Second + 500*time.Millisecond,
			}

			got, ok := parseVacuum(base, string(raw))
			if !ok || got != want {
				t.Fatalf("parseVacuum = %+v, %v, want %+v", got, ok, want)
			}

			rep := buildOne([]Record{logAt(host1, base, string(raw))})
			wantCodes(t, rep, CodeRepeatedIndexScans)

			if v := rep.Findings[0].Tables[0].Value; v != 2 {
				t.Errorf("repeated_index_scans value = %v", v)
			}
		})
	}
}

func TestParseVacuumTolerance(t *testing.T) {
	t.Parallel()

	const body = "\nsomething new: 5 remain, elapsed: 1.00 s" +
		"\nsystem usage: CPU: user: 0.10 s, system: 0.01 s, elapsed: 3.25 s" +
		"\nremovable cutoff: 9, which was 5 XIDs old when operation ended" +
		"\ntuples: 1 removed, 20 remain, 3 are dead but not yet removable"

	name := `shop.odd "x".a: tuples.b`

	v, ok := parseVacuum(base, `automatic vacuum of table "`+name+`": index scans: 0`+body)
	if !ok {
		t.Fatal("unknown lines and another order must not break parsing")
	}

	if v.table != name || v.remain != 20 || v.notRemovable != 3 || v.cutoff.xid != 9 || v.elapsed != 3250*time.Millisecond {
		t.Errorf("parsed %+v", v)
	}
}

func TestParseVacuumNameLikeAHeader(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile("testdata/vacuum_pg19.txt")
	if err != nil {
		t.Fatal(err)
	}

	const name = `shop.public.orders": index scans: 7`

	text := strings.Replace(string(raw), `shop.public.orders": index scans: 2`, name+`": index scans: 0`, 1)

	v, ok := parseVacuum(base, text)
	if !ok || v.table != name || v.indexScans != 0 {
		t.Errorf("parsed %+v, %v; want table %q with 0 index scans", v, ok, name)
	}
}

func TestCanceledTable(t *testing.T) {
	t.Parallel()

	for name, tc := range map[string]struct {
		context string
		table   string
		ok      bool
	}{
		"plain":              {`automatic vacuum of table "shop.public.orders"`, "shop.public.orders", true},
		"second line":        {"while scanning block 5\nautomatic vacuum of table \"shop.public.orders\"\n", "shop.public.orders", true},
		"indented, CRLF":     {"while scanning block 5\r\n\tautomatic vacuum of table \"shop.public.orders\"\r\n", "shop.public.orders", true},
		"line break in name": {"automatic vacuum of table \"shop.public.orders\narchive\"", "shop.public.orders\narchive", true},
		"quote in name":      {`automatic vacuum of table "shop.odd "x".a"`, `shop.odd "x".a`, true},
		"cut short":          {`automatic vacuum of table "shop.pub`, "", true},
		"empty":              {"", "", true},
		"autoanalyze":        {"while x\nautomatic analyze of table \"shop.public.orders\"", "", false},
		"BRIN":               {`processing work entry for relation "shop.public.idx"`, "", false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			if table, ok := canceledTable(tc.context); table != tc.table || ok != tc.ok {
				t.Errorf("got %q, %v; want %q, %v", table, ok, tc.table, tc.ok)
			}
		})
	}
}

func TestNotParsed(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile("testdata/vacuum_pg19.txt")
	if err != nil {
		t.Fatal(err)
	}

	for _, field := range []string{"index scans: ", "tuples: ", "removable cutoff: ", "elapsed: "} {
		rep := buildOne([]Record{logAt(host1, base, strings.ReplaceAll(string(raw), field, "?"))})
		wantCodes(t, rep)

		if h := rep.Hosts[0]; h.NotParsed != 1 || h.Vacuums != 0 {
			t.Errorf("without %q: not parsed = %d, vacuums = %d", field, h.NotParsed, h.Vacuums)
		}
	}
}

func TestMaxWALSizeLow(t *testing.T) {
	t.Parallel()

	rep := buildOne(checkpoints(host1, base, time.Minute, 20, "wal"))
	wantCodes(t, rep, CodeMaxWALSizeLow)

	f := rep.Findings[0]
	wantParams(t, f, map[string]any{
		"wal": 20, "time": 0, "interval_s": 60.0,
		"max_wal_size_mb": int64(1024), "checkpoint_timeout_s": int64(300),
	})

	if f.Host != host1 || !f.FirstSeen.Equal(base) || !f.LastSeen.Equal(base.Add(19*time.Minute)) {
		t.Errorf("host %s, seen %v - %v", f.Host, f.FirstSeen, f.LastSeen)
	}

	if f.SearchMessage != "checkpoint starting:" || f.SearchSeverity != "LOG" {
		t.Errorf("search %q at %q", f.SearchMessage, f.SearchSeverity)
	}
}

func TestMaxWALSizeLowThresholds(t *testing.T) {
	t.Parallel()

	later := base.Add(time.Hour)

	tests := []struct {
		name       string
		wal, timed int
		want       []string
	}{
		{"burst within a quiet day", 20, 270, nil},
		{"nine", 9, 0, nil},
		{"ten, exactly 20%", 10, 40, []string{CodeMaxWALSizeLow}},
		{"ten, below 20%", 10, 41, nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			wantCodes(t, buildOne(slices.Concat(
				checkpoints(host1, base, time.Minute, tt.wal, "wal"),
				checkpoints(host1, later, 5*time.Minute, tt.timed, "time"),
			)), tt.want...)
		})
	}
}

func TestMaxWALSizeLowWithoutOptionalParams(t *testing.T) {
	t.Parallel()

	rep := build(checkpoints(host1, base, 0, 20, "wal"), []string{host1}, nil)
	wantCodes(t, rep, CodeMaxWALSizeLow)
	wantParams(t, rep.Findings[0], map[string]any{"wal": 20, "time": 0})
}

func TestLowPercentile(t *testing.T) {
	t.Parallel()

	for n, want := range map[int]time.Duration{1: 1, 10: 1, 11: 2, 20: 2, 21: 3} {
		in := make([]time.Duration, 0, n)
		for i := n; i > 0; i-- {
			in = append(in, time.Duration(i))
		}

		if got, ok := lowPercentile(in); !ok || got != want {
			t.Errorf("lowPercentile of 1..%d = %d, want %d", n, got, want)
		}
	}
}

func TestMaxWALSizeChanged(t *testing.T) {
	t.Parallel()

	before := checkpoints(host1, base, time.Minute, 20, "wal")
	changedAt := base.Add(30 * time.Minute)
	after := changedAt.Add(time.Minute)

	for _, text := range []string{
		`parameter "max_wal_size" changed to "4GB"`,
		`parameter "max_wal_size" removed from configuration file, reset to default`,
	} {
		change := []Record{logAt(host1, changedAt, text)}

		wantCodes(t, buildOne(slices.Concat(before, change,
			checkpoints(host1, after, 5*time.Minute, 20, "time"))))

		rep := buildOne(slices.Concat(before, change, checkpoints(host1, after, 100*time.Second, 12, "wal")))
		wantCodes(t, rep, CodeMaxWALSizeLow)

		if p := rep.Findings[0].Params; p["wal"] != 12 || p["interval_s"] != 100.0 {
			t.Errorf("params = %v, want only the checkpoints after the change", p)
		}

		if n := rep.Hosts[0].CheckpointsWAL; n != 32 {
			t.Errorf("host row counts %d wal checkpoints, want all 32", n)
		}
	}
}

func TestFailedSetIsNotAChange(t *testing.T) {
	t.Parallel()

	failed := logAt(host1, base.Add(time.Hour), `parameter "max_wal_size" cannot be changed now`)
	failed.Severity = "ERROR"

	wantCodes(t, buildOne(append(checkpoints(host1, base, time.Minute, 20, "wal"), failed)), CodeMaxWALSizeLow)
}

func TestCheckpointsByCommand(t *testing.T) {
	t.Parallel()

	scheduled := checkpoints(host1, base, 5*time.Minute, 20, "time")

	rep := buildOne(append(checkpoints(host1, base, time.Minute, 12, "immediate force wait"), scheduled...))
	wantCodes(t, rep, CodeCheckpointsByCommand)
	wantParams(t, rep.Findings[0], map[string]any{"requested": 12, "total": 32})

	wantCodes(t, buildOne(append(checkpoints(host1, base, time.Minute, 9, "immediate force wait"), scheduled...)))
	wantCodes(t, buildOne(append(checkpoints(host1, base, time.Minute, 10, "immediate force wait"),
		checkpoints(host1, base, 5*time.Minute, 41, "time")...)))
}

func TestAutovacuumCanceled(t *testing.T) {
	t.Parallel()

	const orders = "while scanning block 5 of relation \"public.orders\"\nautomatic vacuum of table \"shop.public.orders\""

	at := func(i int) time.Time { return base.Add(time.Duration(i) * time.Minute) }
	repeat := func(n int, context string) []Record {
		out := make([]Record, 0, n)
		for i := range n {
			out = append(out, canceled(host1, at(i), context))
		}

		return out
	}

	t.Run("table from the context", func(t *testing.T) {
		t.Parallel()

		rep := buildOne(append(repeat(3, orders), repeat(2, `automatic vacuum of table "shop.public.rare"`)...))
		wantCodes(t, rep, CodeAutovacuumCanceled)

		f := rep.Findings[0]
		wantParams(t, f, map[string]any{"canceled": 3, "without_table": 0})

		if want := []TableValue{{"shop.public.orders", 3}}; !slices.Equal(f.Tables, want) || f.TablesTotal != 1 {
			t.Errorf("tables = %v (%d), want %v", f.Tables, f.TablesTotal, want)
		}

		if f.SearchMessage != "canceling autovacuum task" || f.SearchSeverity != "ERROR" {
			t.Errorf("search %q at %q", f.SearchMessage, f.SearchSeverity)
		}

		if n := rep.Hosts[0].Canceled; n != 5 {
			t.Errorf("host row counts %d canceled, want 5", n)
		}
	})

	t.Run("no context", func(t *testing.T) {
		t.Parallel()

		rep := buildOne(repeat(3, ""))
		wantCodes(t, rep, CodeAutovacuumCanceled)
		wantParams(t, rep.Findings[0], map[string]any{"canceled": 3, "without_table": 3})

		if f := rep.Findings[0]; len(f.Tables) != 0 || f.TablesTotal != 0 {
			t.Errorf("tables = %v, want none", f.Tables)
		}
	})

	t.Run("below the threshold", func(t *testing.T) {
		t.Parallel()
		wantCodes(t, buildOne(append(repeat(2, orders), repeat(2, "")...)))
	})

	for name, context := range map[string]string{
		"autoanalyze":        `automatic analyze of table "shop.public.orders"`,
		"BRIN summarization": `processing work entry for relation "shop.public.orders_created_at_idx"`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			rep := buildOne(repeat(5, context))
			wantCodes(t, rep)

			if n := rep.Hosts[0].Canceled; n != 0 {
				t.Errorf("canceled = %d, want 0", n)
			}
		})
	}
}

func TestDeadNotRemovable(t *testing.T) {
	t.Parallel()

	recs := make([]Record, 0, 5)
	for i := range 5 {
		recs = append(recs, vacuumSpec{
			table: fmt.Sprintf("shop.public.t%d", i), scans: 1, remain: 100_000, notRemovable: int64(20_000 + i),
			cutoff: 742, start: base.Add(time.Duration(i) * 12 * time.Minute), elapsed: 30 * time.Second,
		}.record(host1))
	}

	rep := buildOne(recs)
	wantCodes(t, rep, CodeDeadNotRemovable)

	f := rep.Findings[0]
	wantParams(t, f, map[string]any{
		"cutoff": uint32(742), "held_from": base, "held_to": base.Add(48 * time.Minute),
	})

	if f.TablesTotal != 5 || len(f.Tables) != 5 || f.Tables[0] != (TableValue{"shop.public.t4", 20_004}) {
		t.Errorf("tables = %v (%d)", f.Tables, f.TablesTotal)
	}

	if f.SearchMessage != "removable cutoff: 742" {
		t.Errorf("search = %q", f.SearchMessage)
	}
}

func TestDeadNotRemovableThresholds(t *testing.T) {
	t.Parallel()

	first := vacuumSpec{
		table: "shop.public.a", scans: 1, remain: 50_000, notRemovable: 10_000,
		cutoff: 742, start: base, elapsed: time.Second,
	}

	tests := []struct {
		name   string
		change func(*vacuumSpec)
		want   []string
	}{
		{"exactly at every threshold", func(*vacuumSpec) {}, []string{CodeDeadNotRemovable}},
		{"starts closer than 10 minutes", func(v *vacuumSpec) { v.start = v.start.Add(-time.Second) }, nil},
		// Ends 15 minutes after the first one, starts 5 minutes after it.
		{"close starts, distant ends", func(v *vacuumSpec) {
			v.start = base.Add(5 * time.Minute)
			v.elapsed = 10 * time.Minute
		}, nil},
		{"too few dead", func(v *vacuumSpec) { v.notRemovable, v.remain = 9_999, 9_999 }, nil},
		{"too small a share", func(v *vacuumSpec) { v.remain = 50_001 }, nil},
		{"another cutoff", func(v *vacuumSpec) { v.cutoff = 743 }, nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			second := first
			second.table = "shop.public.b"
			second.start = base.Add(10 * time.Minute)
			tt.change(&second)

			wantCodes(t, buildOne([]Record{first.record(host1), second.record(host1)}), tt.want...)
		})
	}
}

func TestRepeatedIndexScansThreshold(t *testing.T) {
	t.Parallel()

	v := vacuumSpec{
		table: "shop.public.a", scans: 1, remain: 10, notRemovable: 0,
		cutoff: 742, start: base, elapsed: time.Minute,
	}

	rep := buildOne([]Record{v.record(host1)})
	wantCodes(t, rep)

	if n := rep.Hosts[0].Vacuums; n != 1 {
		t.Errorf("vacuums = %d, want 1", n)
	}

	v.scans = 2
	wantCodes(t, buildOne([]Record{v.record(host1)}), CodeRepeatedIndexScans)
}

func TestTablesLimit(t *testing.T) {
	t.Parallel()

	recs := make([]Record, 0, 12)
	for i := range 12 {
		recs = append(recs, vacuumSpec{
			table: fmt.Sprintf("t%02d", i), scans: 2 + i/11, remain: 10, notRemovable: 0,
			cutoff: 742, start: base, elapsed: time.Second,
		}.record(host1))
	}

	f := buildOne(recs).Findings[0]
	if len(f.Tables) != maxTables || f.TablesTotal != 12 {
		t.Fatalf("%d tables of %d", len(f.Tables), f.TablesTotal)
	}

	if f.Tables[0].Table != "t11" || f.Tables[1].Table != "t00" || f.Tables[9].Table != "t08" {
		t.Errorf("order = %v, want by value, then by name", f.Tables)
	}
}

// Every rule fires; some checkpoints share a timestamp.
func mixedRecords(host string) []Record {
	const ctx = `automatic vacuum of table "shop.public.orders"`

	recs := slices.Concat(
		checkpoints(host, base, time.Minute, 20, "wal"),
		checkpoints(host, base, 2*time.Minute, 20, "time"),
		checkpoints(host, base, 3*time.Minute, 20, "immediate force wait"),
	)

	for i := range 4 {
		start := base.Add(time.Duration(i) * 15 * time.Minute)
		recs = append(recs,
			canceled(host, start, ctx),
			vacuumSpec{
				table: fmt.Sprintf("shop.public.t%d", i%3), scans: 1 + i, remain: 100_000, notRemovable: 50_000,
				cutoff: 700 + i/2, start: start, elapsed: time.Duration(i) * 40 * time.Minute,
			}.record(host))
	}

	return recs
}

func TestOrderDoesNotMatter(t *testing.T) {
	t.Parallel()

	hosts := []string{host1, host2}
	settings := map[string]Settings{host1: gb1, host2: gb1}

	recs := append(mixedRecords(host1), checkpoints(host2, base, 30*time.Second, 40, "wal")...)
	want := build(recs, hosts, settings)

	wantCodes(t, want, CodeMaxWALSizeLow, CodeMaxWALSizeLow, CodeAutovacuumCanceled,
		CodeDeadNotRemovable, CodeDeadNotRemovable, CodeRepeatedIndexScans, CodeCheckpointsByCommand)

	reversed := slices.Clone(recs)
	slices.Reverse(reversed)

	if got := build(reversed, hosts, settings); !reflect.DeepEqual(got, want) {
		t.Errorf("reversed order:\n got %+v\nwant %+v", got, want)
	}

	rnd := rand.New(rand.NewPCG(1, 2)) //nolint:gosec

	for range 20 {
		shuffled := slices.Clone(recs)
		rnd.Shuffle(len(shuffled), func(i, j int) { shuffled[i], shuffled[j] = shuffled[j], shuffled[i] })

		if got := build(shuffled, hosts, settings); !reflect.DeepEqual(got, want) {
			t.Fatalf("shuffled order:\n got %+v\nwant %+v", got, want)
		}
	}

	for i, host := range hosts {
		alone := build(recs, []string{host}, settings)

		var together []Finding

		for _, f := range want.Findings {
			if f.Host == host {
				together = append(together, f)
			}
		}

		if !reflect.DeepEqual(alone.Findings, together) || !reflect.DeepEqual(alone.Hosts[0], want.Hosts[i]) {
			t.Errorf("%s: the other host changes the report", host)
		}
	}
}

func TestUnmatchedHost(t *testing.T) {
	t.Parallel()

	rep := buildOne(append(checkpoints("", base, time.Minute, 20, "wal"),
		logAt("", base, "restartpoint starting: wal"),
		logAt("", base, "checkpoint complete: wrote 18738 buffers (3.6%)"),
		canceled("", base, `automatic analyze of table "shop.public.orders"`)))

	wantCodes(t, rep)

	if rep.UnmatchedHost != 20 {
		t.Errorf("unmatched = %d, want 20: other records are not counted", rep.UnmatchedHost)
	}
}

func TestHostWithoutRecords(t *testing.T) {
	t.Parallel()

	rep := build(nil, []string{host1, host2}, map[string]Settings{host1: gb1})

	if len(rep.Hosts) != 2 || rep.Hosts[0].Settings == nil || rep.Hosts[1].Settings != nil {
		t.Errorf("hosts = %+v", rep.Hosts)
	}
}
