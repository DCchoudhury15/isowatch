package rewrite

import (
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
)

func TestScanConsts(t *testing.T) {
	cases := []struct {
		sql, shape string // shape "" = nothing to replace
	}{
		{"SELECT balance FROM accounts WHERE id = 42", "SELECT balance FROM accounts WHERE id = $1"},
		{"UPDATE accounts SET balance = 17 WHERE id = 42", "UPDATE accounts SET balance = $1 WHERE id = $2"},
		{"UPDATE accounts SET balance = $1 WHERE id = 7", "UPDATE accounts SET balance = $1 WHERE id = $2"},
		{"SELECT $10, 5", "SELECT $10, $11"},
		{"SELECT 'it''s', E'a\\'b', 'x'", "SELECT $1, $2, $3"},
		{"SELECT 1.5, .5, 1e10, 2.5E-3, 0x1F, 1_000", "SELECT $1, $2, $3, $4, $5, $6"},
		{"SELECT x FROM t WHERE x = -5", "SELECT x FROM t WHERE x = -$1"},
		{"SELECT x FROM t WHERE a IN (1, 2, 3)", "SELECT x FROM t WHERE a IN ($1, $2, $3)"},
		{"SELECT x FROM t WHERE a = 1 LIMIT 10 OFFSET 20", "SELECT x FROM t WHERE a = $1 LIMIT 10 OFFSET 20"},
		{"SELECT x FROM t FETCH FIRST 5 ROWS ONLY", ""},
		{"SELECT x FROM t ORDER BY 1", ""},
		{"SELECT x FROM t WHERE d > DATE '2024-01-01' AND i < INTERVAL '1 day'", ""},
		{"SELECT x FROM t WHERE d > now() - '1 day'::interval", "SELECT x FROM t WHERE d > now() - $1::interval"},
		{"SELECT x::numeric(10, 2), y::varchar(20), CAST(z AS character varying(5)) FROM t", ""},
		{"SELECT round(x, 2) FROM t", "SELECT round(x, $1) FROM t"},
		{"SELECT x FROM t WHERE j->>'k' = 'v'", "SELECT x FROM t WHERE j->>$1 = $2"},
		{"SELECT x FROM t WHERE n LIKE 'a%' ESCAPE '!'", "SELECT x FROM t WHERE n LIKE $1 ESCAPE $2"},
		{"SELECT CASE WHEN a THEN 1 ELSE 2 END FROM t", "SELECT CASE WHEN a THEN $1 ELSE $2 END FROM t"},
		{"SELECT ts AT TIME ZONE 'UTC' FROM t", "SELECT ts AT TIME ZONE $1 FROM t"},
		{"SELECT'x'", "SELECT $1"},
		// Never replaced: bit strings, dollar quotes, N'', U&''.
		{"SELECT B'101', X'1F', N'x', U&'d\\0061t', $$a 'b' 1$$, $q$2$q$", ""},
		// Comments, quoted names and $ inside names are not constants.
		{"SELECT /* 1 */ \"a 2\", a$1 -- 3\nFROM t", ""},
		{"SELECT /* nested /* 1 */ 2 */ 3", "SELECT /* nested /* 1 */ 2 */ $1"},
		{"SELECT t.a FROM t", ""},
		{"INSERT INTO t (a, b) VALUES (1, 'x'), (2, 'y')", "INSERT INTO t (a, b) VALUES ($1, $2), ($3, $4)"},
		// Cannot be read: nothing is shared.
		{"SELECT 'open", ""},
		{"SELECT 123abc", ""},
		{"SELECT /* open", ""},
		{"SELECT $q$ open", ""},
	}
	for _, c := range cases {
		sc, ok := scanConsts(c.sql)
		got := ""
		if ok {
			got = sc.shape
		}
		if got != c.shape {
			t.Errorf("%s:\n got %q\nwant %q", c.sql, got, c.shape)
		}
	}
}

// statements the planner handles in different ways, with constants.
var shapeCorpus = []string{
	"SELECT balance FROM accounts WHERE id = 42",
	"SELECT balance, 'x' AS tag FROM accounts WHERE id = 42 AND balance > -5",
	"SELECT a.balance FROM accounts a JOIN seats s ON s.show_id = a.id WHERE a.id = 7",
	"SELECT balance FROM accounts WHERE id IN (1, 2, 3) ORDER BY balance LIMIT 5",
	"SELECT balance FROM accounts WHERE id = 3 FOR UPDATE",
	"SELECT balance FROM accounts WHERE owner LIKE 'a%' AND created > now() - '1 day'::interval",
	"SELECT balance FROM accounts WHERE id = 1 UNION SELECT balance FROM accounts WHERE id = 2",
	"SELECT * FROM billing.ledger WHERE id = 99",
	"SELECT balance FROM accounts WHERE id = $1 AND kind = 'a'",
	"SELECT CASE WHEN balance > 100 THEN 'rich' ELSE 'poor' END FROM accounts WHERE id = 5",
	"SELECT balance FROM accounts WHERE id = (SELECT 1 + 2)",
	"SELECT owner, count(*) FROM accounts WHERE balance > 10 GROUP BY owner",
	"SELECT owner FROM accounts WHERE balance > 10 GROUP BY owner LIMIT 3",
	"SELECT count(*) FROM accounts WHERE balance > 10",
	"UPDATE accounts SET balance = 17 WHERE id = 42",
	"UPDATE accounts SET balance = balance + 5, owner = 'x' WHERE id = 1 RETURNING balance",
	"UPDATE accounts SET balance = (SELECT count(*) FROM seats WHERE show_id = 4) WHERE id = 4",
	"DELETE FROM accounts WHERE id = 8",
	"DELETE FROM accounts WHERE balance < 0.5 RETURNING id",
	"INSERT INTO accounts (id, balance) VALUES (1, 10)",
	"INSERT INTO accounts (id, balance) VALUES (1, 10), (2, 20)",
	"INSERT INTO accounts (id, balance) VALUES (1, 10) ON CONFLICT (id) DO UPDATE SET balance = accounts.balance + 1",
	"INSERT INTO accounts (id, balance) VALUES (1, 10) ON CONFLICT DO NOTHING",
	"INSERT INTO seats (show_id, seat_no) SELECT 1, 2 WHERE NOT EXISTS (SELECT 1 FROM seats WHERE show_id = 1 AND seat_no = 2)",
	"WITH s AS (UPDATE accounts SET balance = 0 WHERE id = 3 RETURNING id) SELECT id FROM s",
	"MERGE INTO accounts a USING (SELECT 1 AS id, 5 AS n) v ON a.id = v.id WHEN MATCHED THEN UPDATE SET balance = v.n WHEN NOT MATCHED THEN INSERT (id, balance) VALUES (v.id, v.n)",
	"UPDATE other SET n = 3 WHERE id = 4",
	"SELECT 1",
	"SELECT x::numeric(10, 2) FROM accounts WHERE id = 6",
	"SELECT balance FROM accounts WHERE created > DATE '2024-01-01' AND id = 2",
	"SET statement_timeout = 5000",
	"SET search_path TO 'x'",
	"SAVEPOINT a",
	"CREATE TABLE z (a int DEFAULT 5)",
	"SELECT 1; SELECT 2",
	"SELECT balance FROM accounts WHERE id = 1 AND id = '1'",
}

// statements with reads by condition (over condCat, whose tables list
// their columns), and plain ones on the same tables.
var condCorpus = []string{
	"SELECT count(*) FROM comment WHERE issue_id = 5 AND type = 1",
	"SELECT count(*) FROM issue_label JOIN issue ON issue.id = issue_label.issue_id WHERE label_id = 3 AND issue.is_closed = true",
	"UPDATE issue SET num_comments = (SELECT count(*) FROM comment WHERE issue_id = 5) WHERE id = 5",
	"INSERT INTO comment (issue_id, type) SELECT 5, 2 WHERE NOT EXISTS (SELECT 1 FROM comment WHERE issue_id = 5 AND type = 2)",
	"INSERT INTO comment (issue_id, type) SELECT 5, 2 WHERE NOT EXISTS (SELECT 1 FROM comment WHERE issue_id = 5 LIMIT 1)",
	"INSERT INTO comment (issue_id, type) SELECT 5, 2 WHERE NOT EXISTS (SELECT 1 FROM comment WHERE issue_id = 5 LIMIT 0)",
	"SELECT type, count(*) FROM comment WHERE issue_id = 7 GROUP BY type",
	"SELECT num_comments FROM issue WHERE id = 9",
	"UPDATE issue SET is_closed = true, num_comments = num_comments + 1 WHERE id = 9",
	"DELETE FROM comment WHERE issue_id = 4 AND created < '2024-01-01'",
	"SELECT count(*) FROM notes WHERE owner = 'x'",
	"SELECT count(*) FROM nocols WHERE id > 3",
}

// vary changes every constant scanConsts finds, keeping its kind.
func vary(t *testing.T, sql string, n int) string {
	t.Helper()
	sc, ok := scanConsts(sql)
	if !ok {
		return sql
	}
	var b strings.Builder
	last := 0
	for i, l := range sc.lits {
		b.WriteString(sql[last:l[0]])
		lit := sql[l[0]:l[1]]
		// Odd n writes the constants another way: E'' strings, numbers
		// with a fraction. The shape stays the same.
		switch {
		case (lit[0] == '\'' || lit[0] == 'E' || lit[0] == 'e') && n%2 == 1:
			b.WriteString(fmt.Sprintf("E'v%d\\\\_%d'", n, i))
		case lit[0] == '\'' || lit[0] == 'E' || lit[0] == 'e':
			b.WriteString(fmt.Sprintf("'v%d_%d'", n, i))
		case strings.ContainsAny(lit, ".eE") || n%2 == 1:
			b.WriteString(fmt.Sprintf("%d.25", n+i))
		default:
			b.WriteString(strconv.Itoa(1000*n + i))
		}
		last = l[1]
	}
	b.WriteString(sql[last:])
	return b.String()
}

// TestSharedPlansMatch plans each statement through the cache with
// different constants: the second and later ones use the shared plan. Each
// must be the plan made for it directly.
func TestSharedPlansMatch(t *testing.T) {
	for _, set := range []struct {
		cat    Catalog
		corpus []string
		min    int // shapes that must be shared
	}{{cat, shapeCorpus, 28}, {condCat, condCorpus, 4}} {
		plan := func(sql string) *Plan { return MakeWith(sql, set.cat, Options{MaxAggRows: 101}) }
		c := NewCache(64)
		preds := 0
		for _, sql := range set.corpus {
			for n := 0; n < 4; n++ {
				v := vary(t, sql, n)
				got := c.Plan(v, plan)
				want := plan(v)
				if !samePlanOrPreds(got, want) {
					t.Errorf("%s:\n got %+v\nwant %+v", v, got, want)
				}
				if n == 0 && len(want.Preds) > 0 {
					preds++
				}
			}
		}
		shared := 0
		for _, e := range c.shapes {
			if e.shared != nil && e.shared.ok {
				shared++
			}
		}
		if shared < set.min {
			t.Errorf("%d shapes shared, want at least %d", shared, set.min)
		}
		t.Logf("%d of %d statements share their shape's plan, %d have reads by condition", shared, len(set.corpus), preds)
	}
}

// LIMIT stays in the shape: NOT EXISTS with LIMIT 0 is not followed, with
// LIMIT 1 it is.
func TestLimitStaysInShape(t *testing.T) {
	plan := func(sql string) *Plan { return MakeWith(sql, condCat, Options{}) }
	c := NewCache(64)
	for i := 0; i < 3; i++ {
		sql := fmt.Sprintf("INSERT INTO comment (issue_id) SELECT %d WHERE NOT EXISTS (SELECT 1 FROM comment WHERE issue_id = %[1]d LIMIT 0)", i)
		if p := c.Plan(sql, plan); len(p.Preds) != 0 {
			t.Fatalf("%s: preds %+v", sql, p.Preds)
		}
	}
	sql := "INSERT INTO comment (issue_id) SELECT 9 WHERE NOT EXISTS (SELECT 1 FROM comment WHERE issue_id = 9 LIMIT 1)"
	if p := c.Plan(sql, plan); len(p.Preds) != 1 {
		t.Fatalf("%s: preds %+v, want the NOT EXISTS followed", sql, p.Preds)
	}
}

// samePlanOrPreds is samePlan, but plans with reads by condition (never
// shared) must simply be equal.
func samePlanOrPreds(a, b *Plan) bool {
	if len(a.Preds) > 0 || len(b.Preds) > 0 {
		return fmt.Sprintf("%+v", *a) == fmt.Sprintf("%+v", *b)
	}
	return samePlan(a, b)
}

func TestShapeSharedFromSecondTime(t *testing.T) {
	var calls []string
	plan := func(sql string) *Plan {
		calls = append(calls, sql)
		return MakeWith(sql, cat, Options{})
	}
	c := NewCache(64)
	c.Plan("UPDATE accounts SET balance = 1 WHERE id = 2", plan)
	c.Plan("UPDATE accounts SET balance = 3 WHERE id = 4", plan)
	p := c.Plan("UPDATE accounts SET balance = 5 WHERE id = 6", plan)
	want := []string{
		"UPDATE accounts SET balance = 1 WHERE id = 2",   // first time: planned as it is
		"UPDATE accounts SET balance = $1 WHERE id = $2", // second time: the shape
	}
	if fmt.Sprint(calls) != fmt.Sprint(want) {
		t.Errorf("planned %q, want %q", calls, want)
	}
	if !strings.Contains(p.SQL, "balance = 5 WHERE id = 6 RETURNING") {
		t.Errorf("filled in plan %q", p.SQL)
	}
	if p.Normalized != Normalize("UPDATE accounts SET balance = 5 WHERE id = 6") {
		t.Errorf("Normalized = %q", p.Normalized)
	}
}

// A shape is shared only when its plan, filled in, is the plan of the
// first statement. Here the planner treats a placeholder differently from
// a constant, so nothing is shared and every statement gets its own plan.
func TestShapeNotSharedWhenCheckFails(t *testing.T) {
	for _, c := range []struct {
		name  string
		shape func(*Plan) *Plan // what the planner does with a placeholder
	}{
		{"other kind", func(p *Plan) *Plan { return &Plan{Kind: Untracked, SQL: p.SQL, Reason: "placeholder"} }},
		{"other SQL", func(p *Plan) *Plan {
			q := *p
			q.SQL = strings.Replace(p.SQL, "SET balance", "SET owner", 1)
			return &q
		}},
		{"other table", func(p *Plan) *Plan {
			q := *p
			q.Groups = []Group{{Table: cat["public.seats"]}}
			return &q
		}},
	} {
		planned := 0
		plan := func(sql string) *Plan {
			planned++
			p := MakeWith(sql, cat, Options{})
			if strings.Contains(sql, "$") {
				return c.shape(p)
			}
			return p
		}
		cache := NewCache(64)
		for i := 0; i < 5; i++ {
			sql := fmt.Sprintf("UPDATE accounts SET balance = %d WHERE id = 1", i)
			got, want := cache.Plan(sql, plan), MakeWith(sql, cat, Options{})
			if got.Kind != want.Kind || got.SQL != want.SQL || got.Groups[0] != want.Groups[0] {
				t.Fatalf("%s: %s: got %v %q %v, want the plan made for it", c.name, sql, got.Kind, got.SQL, got.Groups)
			}
		}
		if planned != 6 { // five statements and one shape
			t.Errorf("%s: planned %d times, want 6", c.name, planned)
		}
	}
}

// Plans with reads by condition are never shared: their condition ids
// include the constants.
func TestShapeWithConditionNotShared(t *testing.T) {
	c := NewCache(64)
	plan := func(sql string) *Plan { return MakeWith(sql, cat, Options{}) }
	for i := 0; i < 3; i++ {
		sql := fmt.Sprintf("SELECT count(*) FROM accounts WHERE balance > %d", i)
		got := c.Plan(sql, plan)
		if len(got.Preds) != 1 || !strings.Contains(got.Preds[0].Text, fmt.Sprintf("> %d", i)) {
			t.Fatalf("%s: preds %+v", sql, got.Preds)
		}
	}
}

func TestShapeCacheConcurrent(t *testing.T) {
	c := NewCache(8)
	plan := func(sql string) *Plan { return MakeWith(sql, cat, Options{}) }
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				sql := fmt.Sprintf("UPDATE accounts SET balance = %d WHERE id = %d", i, g)
				if i%3 == 0 {
					sql = fmt.Sprintf("SELECT balance FROM accounts WHERE id = %d AND owner = 'g%d'", i, i%20)
				}
				if p, want := c.Plan(sql, plan), plan(sql); !samePlan(p, want) {
					t.Errorf("%s: got %q want %q", sql, p.SQL, want.SQL)
					return
				}
			}
		}()
	}
	wg.Wait()
}

// Every statement has new constants, so its text was never seen before.
func BenchmarkPlanWithConstants(b *testing.B) {
	plan := func(sql string) *Plan { return MakeWith(sql, cat, Options{}) }
	b.Run("by-text", func(b *testing.B) {
		c := NewCache(2048)
		for i := 0; i < b.N; i++ {
			sql := fmt.Sprintf("UPDATE accounts SET balance = %d WHERE id = %d", i, i*7)
			c.Get(sql, func() *Plan { return plan(sql) })
		}
	})
	b.Run("by-shape", func(b *testing.B) {
		c := NewCache(2048)
		for i := 0; i < b.N; i++ {
			c.Plan(fmt.Sprintf("UPDATE accounts SET balance = %d WHERE id = %d", i, i*7), plan)
		}
	})
}

var fuzzCat = func() fakeCatalog {
	c := fakeCatalog{}
	for k, v := range cat {
		c[k] = v
	}
	for k, v := range condCat {
		c[k] = v
	}
	return c
}()

// FuzzSharedPlan checks any SQL: after two statements of a shape, the
// third uses the shared plan, which must be the plan made for it.
func FuzzSharedPlan(f *testing.F) {
	for _, sql := range shapeCorpus {
		f.Add(sql)
	}
	for _, sql := range condCorpus {
		f.Add(sql)
	}
	f.Fuzz(func(t *testing.T, sql string) {
		if len(sql) > 2000 {
			return
		}
		plan := func(sql string) *Plan { return MakeWith(sql, fuzzCat, Options{}) }
		c := NewCache(8)
		c.Plan(vary(t, sql, 0), plan)
		c.Plan(vary(t, sql, 1), plan)
		v := vary(t, sql, 2)
		if got, want := c.Plan(v, plan), plan(v); !samePlanOrPreds(got, want) {
			t.Fatalf("%q:\n got %+v\nwant %+v", v, got, want)
		}
	})
}
