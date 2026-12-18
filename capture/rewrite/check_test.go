package rewrite

import (
	"strings"
	"testing"

	pg_query "github.com/pganalyze/pg_query_go/v6"
)

var bookingCat = fakeCatalog{
	"public.booking": {Schema: "public", Name: "booking", PK: []string{"id"}, Unqualified: true,
		Columns: []string{"id", "room", "day", "who", "email", "active", "note"}},
	"public.seat": {Schema: "public", Name: "seat", PK: []string{"flight", "no"}, Unqualified: true,
		Columns: []string{"flight", "no", "who"}},
	"public.secret": {Schema: "public", Name: "secret", PK: []string{"id"}, Unqualified: true, RowSecurity: true,
		Columns: []string{"id", "owner"}},
}

func TestCheckOf(t *testing.T) {
	yes := map[string]string{
		"SELECT id FROM booking WHERE room = $1 AND day = $2":            "SELECT 1 FROM public.booking WHERE room = $1 AND day = $2",
		"SELECT * FROM booking b WHERE b.room = $2 AND b.day = $1":       "SELECT 1 FROM public.booking WHERE room = $1 AND day = $2",
		"SELECT 1 FROM public.booking WHERE room = 5 LIMIT 1":            "SELECT 1 FROM public.booking WHERE room = 5",
		"SELECT id FROM booking WHERE lower(email) = lower($1)":          "SELECT 1 FROM public.booking WHERE lower(email) = lower($1)",
		"SELECT id FROM booking WHERE room = $1 FOR UPDATE":              "SELECT 1 FROM public.booking WHERE room = $1",
		"SELECT count(*) FROM booking WHERE room = $1":                   "SELECT 1 FROM public.booking WHERE room = $1",
		"SELECT id FROM booking WHERE room = $1 AND id > $2 ORDER BY id": "SELECT 1 FROM public.booking WHERE room = $1 AND id > $2",
		"SELECT no FROM seat WHERE flight = $1":                          "SELECT 1 FROM public.seat WHERE flight = $1",
	}
	for sql, want := range yes {
		pr, ok := CheckOf(sql, bookingCat)
		if !ok {
			t.Errorf("%s: not a check", sql)
			continue
		}
		if pr.Text != want || pr.Table.Name != strings.Fields(want)[3][len("public."):] {
			t.Errorf("%s: %q on %s, want %q", sql, pr.Text, pr.Table.Name, want)
		}
	}
	if pr, _ := CheckOf("SELECT * FROM booking b WHERE b.room = $2 AND b.day = $1", bookingCat); len(pr.Params) != 2 || pr.Params[0] != 2 || pr.Params[1] != 1 {
		t.Errorf("params %v, want [2 1]", pr.Params)
	}
	no := []string{
		"SELECT id FROM booking",                                          // no condition
		"SELECT id FROM booking WHERE id = $1",                            // the key: the insert fails instead
		"SELECT no FROM seat WHERE flight = $1 AND no = $2",               // the whole key
		"SELECT id FROM booking WHERE room = $1 LIMIT 0",                  // reads nothing
		"SELECT id FROM booking WHERE room = $1 LIMIT $2",                 // may be 0
		"SELECT id FROM booking WHERE room = $1 OFFSET 1",                 // empty does not mean none
		"SELECT id FROM booking WHERE room = $1 FOR UPDATE SKIP LOCKED",   // skips rows
		"SELECT id FROM booking WHERE day > now()::date",                  // differs between sessions
		"SELECT id FROM booking WHERE room IN (SELECT 1)",                 // subquery
		"SELECT b.id FROM booking b JOIN seat s ON s.who = b.who",         // a join
		"SELECT id FROM booking WHERE room = $1 UNION SELECT 1",           // set operation
		"SELECT DISTINCT room FROM booking WHERE day = $1",                // DISTINCT
		"SELECT id FROM secret WHERE owner = $1",                          // row level security
		"SELECT id FROM other WHERE x = 1",                                // not watched
		"INSERT INTO booking (room) VALUES (1)",                           // not a SELECT
		"SELECT id FROM booking WHERE room = 1; SELECT 1",                 // two statements
		"WITH x AS (SELECT 1) SELECT id FROM booking WHERE room = $1",     // WITH
		"SELECT room, count(*) FROM booking WHERE day = $1 GROUP BY room", // grouped
	}
	for _, sql := range no {
		if pr, ok := CheckOf(sql, bookingCat); ok {
			t.Errorf("%s: a check %q", sql, pr.Text)
		}
	}
	// The plan of a SELECT says whether it can be a check, so the capture
	// library keeps only those.
	for sql := range yes {
		if p := Make(sql, bookingCat); p.Kind == Read && !p.MayCheck {
			t.Errorf("%s: plan says it cannot be a check", sql)
		}
	}
	for _, sql := range no {
		if p := Make(sql, bookingCat); p.MayCheck {
			t.Errorf("%s: plan says it can be a check", sql)
		}
	}
}

func TestSafeCond(t *testing.T) {
	yes := []string{
		"room = $1", "room = $1 AND day = $2", "room = 5 OR day <> 3", "NOT (room = $1)",
		"$1 = room", "room = day", "active", "active IS TRUE", "note IS NULL", "lower(note) IS NOT NULL",
		"lower(email) = lower($1)", "upper(btrim(who)) = $1", "room IN ($1, $2, 3)", "room NOT IN (1, 2)",
		"room = ANY($1)", "room = ANY($1::int[])", "room = ANY(ARRAY[1, $2])", "room <> ALL($1)",
		"day BETWEEN $1 AND $2", "day NOT BETWEEN 1 AND 2",
		"room = $1::int", "room IS DISTINCT FROM $1", "length(who) > 3", "room = NULL",
	}
	no := []string{
		"room + 1 = $1",          // arithmetic can overflow
		"room::text = $1",        // a cast of a column can fail
		"$1 = $2",                // no column to type the parameters
		"$1 IS NULL",             // no type
		"room / $1 > 2",          // division by zero
		"substr(who, $1) = 'a'",  // two arguments
		"who ~ $1",               // a regular expression can be invalid
		"coalesce(room, $1) = 3", // not in the grammar
		"room = $1 + 1",          // arithmetic on the value
		"CASE WHEN room = 1 THEN true END",
		"room IN (room + 1)",
		"room = ANY(ARRAY[room])",
		"md5(who) = $1",
		"room = $1::float8", // a numeric column would become a float
		"room = ANY($1::real[])",
		"room = 1.5::double precision",
	}
	parse := func(cond string) *pg_query.Node {
		tree, err := pg_query.Parse("SELECT 1 FROM booking WHERE " + cond)
		if err != nil {
			t.Fatalf("%s: %v", cond, err)
		}
		return tree.Stmts[0].Stmt.GetSelectStmt().WhereClause
	}
	for _, c := range yes {
		if !safeCond(parse(c)) {
			t.Errorf("%s: refused", c)
		}
	}
	for _, c := range no {
		if safeCond(parse(c)) {
			t.Errorf("%s: accepted", c)
		}
	}
}

func TestWithChecks(t *testing.T) {
	p := Make("INSERT INTO booking (room, day, who) VALUES ($1, $2, $3) RETURNING id", bookingCat)
	if p.Kind != Write || !p.Insert || p.Hidden != 4 {
		t.Fatalf("plan %+v", p)
	}
	conds := []string{
		"SELECT 1 FROM public.booking WHERE room = $1 AND day = $2",
		"SELECT 1 FROM public.booking WHERE room + 1 = $1", // not safe: left out
		"SELECT 1 FROM public.seat WHERE flight = $1",      // another table: left out
		"SELECT 1 FROM public.booking WHERE who = $1",
	}
	cp, ok := WithChecks(p, conds, 3)
	if !ok {
		t.Fatal("no checks")
	}
	if len(cp.Checks) != 2 || cp.Checks[0] != (Check{Col: 4, Of: 0}) || cp.Checks[1] != (Check{Col: 5, Of: 3}) {
		t.Fatalf("checks %+v", cp.Checks)
	}
	if cp.Hidden != 7 || cp.Snap != 7 {
		t.Fatalf("hidden %d, snap %d; want 7, 7", cp.Hidden, cp.Snap)
	}
	for _, want := range []string{"new.room = $4 AND new.day = $5", "new.who = $6", "pg_current_snapshot()"} {
		if !strings.Contains(cp.SQL, want) {
			t.Errorf("SQL %s\nlacks %s", cp.SQL, want)
		}
	}
	if p.Hidden != 4 || len(p.Checks) != 0 || p.Snap != 0 {
		t.Fatalf("the cached plan changed: %+v", p)
	}

	// An INSERT guarded by NOT EXISTS has a snapshot already.
	ne := Make("INSERT INTO booking (id, room, day) SELECT $1, $2, $3 WHERE NOT EXISTS (SELECT 1 FROM booking WHERE room = $2 AND day = $3)", bookingCat)
	cn, ok := WithChecks(ne, conds[:1], 3)
	if !ok || cn.Snap != ne.Snap || cn.Hidden != ne.Hidden+1 || cn.Checks[0].Col != ne.Hidden {
		t.Fatalf("with NOT EXISTS: %+v from %+v", cn, ne)
	}

	for _, sql := range []string{
		"UPDATE booking SET room = $1 WHERE id = $2",
		"SELECT id FROM booking WHERE room = $1",
	} {
		if _, ok := WithChecks(Make(sql, bookingCat), conds, 2); ok {
			t.Errorf("%s: got checks", sql)
		}
	}
	if _, ok := WithChecks(p, conds[1:3], 3); ok {
		t.Error("checks from nothing usable")
	}
}

// Plans of INSERTs are shared between statements that differ in their
// values, and keep Insert.
func TestInsertPlanSharedKeepsInsert(t *testing.T) {
	c := NewCache(16)
	for _, sql := range []string{
		"INSERT INTO booking (room, day) VALUES (1, 2)",
		"INSERT INTO booking (room, day) VALUES (3, 4)",
		"INSERT INTO booking (room, day) VALUES (5, 6)",
	} {
		p := c.Plan(sql, func(s string) *Plan { return Make(s, bookingCat) })
		if !p.Insert || p.Kind != Write {
			t.Fatalf("%s: %+v", sql, p)
		}
	}
}

// A cast to a simple type keeps a condition the same in every session, so
// a count with one is still a read by condition. (Before, the walk went
// into the cast's type name and gave up.)
func TestCastKeepsCondition(t *testing.T) {
	p := Make("SELECT count(*) FROM booking WHERE room = $1::int AND who = 'x'::text", bookingCat)
	if p.Kind != AggRead || len(p.Preds) != 1 || p.Preds[0].Text == "" || p.Snap == 0 {
		t.Fatalf("plan %+v", p)
	}
	if _, ok := CheckOf("SELECT id FROM booking WHERE room = $1::int", bookingCat); !ok {
		t.Fatal("not a check")
	}
	if p := Make("SELECT count(*) FROM booking WHERE day = $1::date", bookingCat); len(p.Preds) != 1 || p.Preds[0].Text != "" {
		t.Fatalf("a date depends on settings, plan %+v", p)
	}
}

func TestExistsPlans(t *testing.T) {
	yes := map[string][]string{
		"SELECT EXISTS (SELECT 1 FROM booking WHERE room = $1 AND day = $2)":            {"SELECT 1 FROM public.booking WHERE room = $1 AND day = $2"},
		"SELECT NOT EXISTS (SELECT id FROM booking b WHERE b.who = $1 LIMIT 1) AS free": {"SELECT 1 FROM public.booking WHERE who = $1"},
		"SELECT EXISTS (SELECT 1 FROM booking WHERE room = 1), EXISTS (SELECT 1 FROM seat WHERE flight = $1)": {
			"SELECT 1 FROM public.booking WHERE room = 1", "SELECT 1 FROM public.seat WHERE flight = $1"},
		"SELECT EXISTS (SELECT 1 FROM booking WHERE day > now()::date)": {""}, // listed, no condition
		"SELECT EXISTS (SELECT 1 FROM booking)":                         {"SELECT 1 FROM public.booking"},
	}
	for sql, texts := range yes {
		p := Make(sql, bookingCat)
		if p.Kind != AggRead || len(p.Preds) != len(texts) {
			t.Errorf("%s: %+v", sql, p)
			continue
		}
		for i, want := range texts {
			if p.Preds[i].Text != want {
				t.Errorf("%s: condition %d %q, want %q", sql, i, p.Preds[i].Text, want)
			}
		}
		if want := len(texts) + 1; texts[0] != "" && (p.Snap != want || p.Hidden != want) {
			t.Errorf("%s: snap %d hidden %d", sql, p.Snap, p.Hidden)
		}
		if !strings.Contains(p.SQL, "LIMIT 1) _isowatch_rows") {
			t.Errorf("%s: list not capped at one row: %s", sql, p.SQL)
		}
	}
	no := []string{
		"SELECT EXISTS (SELECT 1 FROM booking WHERE room = $1) FROM seat",                      // a FROM
		"SELECT EXISTS (SELECT 1 FROM booking WHERE room = $1) WHERE $2",                       // a WHERE
		"SELECT EXISTS (SELECT 1 FROM booking WHERE room = $1), 1",                             // another output
		"SELECT EXISTS (SELECT 1 FROM booking WHERE room = $1 OFFSET 1)",                       // OFFSET
		"SELECT EXISTS (SELECT 1 FROM booking WHERE room = $1 FOR UPDATE)",                     // locks
		"SELECT EXISTS (SELECT 1 FROM booking b JOIN seat s ON s.who = b.who)",                 // a join
		"SELECT EXISTS (SELECT 1 FROM other WHERE x = 1)",                                      // not watched
		"SELECT EXISTS (SELECT room FROM booking GROUP BY room)",                               // grouped
		"SELECT (SELECT count(*) FROM booking) > 0",                                            // not EXISTS
		"SELECT EXISTS (SELECT 1 FROM booking WHERE room = $1) ORDER BY 1",                     // ORDER BY
		"SELECT EXISTS (SELECT 1 FROM booking WHERE room = $1) OR EXISTS (SELECT 1 FROM seat)", // OR
	}
	for _, sql := range no {
		if p := Make(sql, bookingCat); p.Kind == AggRead {
			t.Errorf("%s: tracked as %+v", sql, p)
		}
	}
}
