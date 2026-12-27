package pattern

import (
	"strings"
	"testing"
)

func TestKeyMasksVariableParts(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		a, b string
		same bool
	}{
		{
			name: "durations differ only by number",
			a:    "login time: 656 microseconds",
			b:    "login time: 698 microseconds",
			same: true,
		},
		{
			name: "collapsed whitespace",
			a:    "duplicate   key   value",
			b:    "duplicate key value",
			same: true,
		},
		{
			name: "client addr and port masked",
			a:    "connection from 10.0.0.1:5432",
			b:    "connection from 192.168.1.2:6001",
			same: true,
		},
		{
			name: "quoted identifier masked",
			a:    `relation "orders" does not exist`,
			b:    `relation "customers" does not exist`,
			same: true,
		},
		{
			name: "restartpoint complete with differing LSNs",
			a:    "restartpoint complete: wrote 18738 buffers (3.6%); 0 WAL file(s) added, 457 removed, 74 recycled; write=431.759 s, sync=0.006 s, total=432.048 s; lsn=2E/28E36B88, redo lsn=2D/159A2E80",
			b:    "restartpoint complete: wrote 350 buffers (0.1%); 0 WAL file(s) added, 16 removed, 0 recycled; write=109.165 s, sync=0.004 s, total=109.182 s; lsn=3A/9F00D428, redo lsn=3A/7C41B198",
			same: true,
		},
		{
			name: "structurally different stay distinct",
			a:    "login time: 656 microseconds",
			b:    "could not receive data from client",
			same: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			gotSame := Key(tt.a) == Key(tt.b)
			if gotSame != tt.same {
				t.Errorf("Key(%q)=%q vs Key(%q)=%q: same=%v, want %v",
					tt.a, Key(tt.a), tt.b, Key(tt.b), gotSame, tt.same)
			}
		})
	}
}

func TestSQLKeyKeepsQuotedIdentifiers(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		a, b string
		same bool
	}{
		{"another table", `SELECT * FROM "users" WHERE "id" = $1`, `SELECT * FROM "orders" WHERE "id" = $1`, false},
		{"another literal", `SELECT * FROM "users" WHERE name = 'a'`, `SELECT * FROM "users" WHERE name = 'b'`, true},
		{"double quotes inside a literal", `SELECT 'say "a"'`, `SELECT 'say "b"'`, true},
		{"another number", `SELECT * FROM "users" LIMIT 10`, `SELECT *  FROM "users" LIMIT 20`, true},
		{"another number in an identifier", `SELECT * FROM "orders_2025"`, `SELECT * FROM "orders_2026"`, false},
		{"other spaces in an identifier", `SELECT "a b"`, `SELECT "a  b"`, false},
		{"spaces around an identifier", "SELECT\n  \"a b\"  FROM t ", `SELECT "a b" FROM t`, true},
		{"double quotes in a dollar-quoted literal", `SELECT $$"a"$$`, `SELECT $$"b"$$`, true},
		{"another table after dollar quotes", `SELECT $$a$$ FROM "b"`, `SELECT $$a$$ FROM "c"`, false},
		{"unclosed dollar quote", `SELECT $$ FROM "b"`, `SELECT $$ FROM "c"`, false},
		{"parameters are not dollar quotes", `SELECT $1, "a", $2`, `SELECT $1, "b", $2`, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if a, b := SQLKey(tt.a), SQLKey(tt.b); (a == b) != tt.same {
				t.Errorf("SQLKey = %q and %q, want same = %v", a, b, tt.same)
			}
		})
	}
}

func TestDisplayUsesThePlaceholder(t *testing.T) {
	t.Parallel()

	got := Display("temporary file: path \"base/pgsql_tmp/pgsql_tmp42.0\", size 8192")
	if want := "temporary file: path " + Placeholder + ", size " + Placeholder; got != want {
		t.Errorf("Display = %q, want %q", got, want)
	}

	if strings.Contains(Key("size 8192"), Placeholder) {
		t.Error("Key carries the display placeholder")
	}
}
