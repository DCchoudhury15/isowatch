package proxy

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
)

// hijack connects with pgconn (which does the authentication) and then
// takes over the connection to send protocol messages by hand.
func hijack(t *testing.T, host string, port uint16) *pgconn.HijackedConn {
	t.Helper()
	cfg, err := pgconn.ParseConfig(testDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	if host != "" {
		cfg.Host, cfg.Port = host, port
	}
	cfg.Fallbacks, cfg.TLSConfig = nil, nil
	pc, err := pgconn.ConnectConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	hc, err := pc.Hijack()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { hc.Conn.Close() })
	return hc
}

// exchange sends messages and returns every reply up to ReadyForQuery,
// encoded, so two runs can be compared byte for byte.
func exchange(t *testing.T, hc *pgconn.HijackedConn, msgs ...pgproto3.FrontendMessage) []string {
	t.Helper()
	for _, m := range msgs {
		hc.Frontend.Send(m)
	}
	if err := hc.Frontend.Flush(); err != nil {
		t.Fatal(err)
	}
	var out []string
	_ = hc.Conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	for {
		m, err := hc.Frontend.Receive()
		if err != nil {
			t.Fatalf("after %d replies %v: %v", len(out), out, err)
		}
		b, err := m.Encode(nil)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, fmt.Sprintf("%T %q", m, b))
		if _, ok := m.(*pgproto3.ReadyForQuery); ok {
			return out
		}
	}
}

// TestSameMessagesAsDirect sends the same protocol messages directly and
// through the proxy. Every reply must be the same, byte for byte: no extra
// or missing message, no hidden column, nothing reordered.
func TestSameMessagesAsDirect(t *testing.T) {
	tb := tableName("px_raw")
	schema := tableName("px_rawschema")
	h := newHarness(t, map[string]string{tb: "id int PRIMARY KEY, n int, v int"})
	h.exec(fmt.Sprintf("INSERT INTO %s SELECT g, g * 10, g FROM generate_series(1, 6) g", tb))
	h.exec(fmt.Sprintf("CREATE SCHEMA %s; CREATE TABLE %s.%s (k int PRIMARY KEY, v int); INSERT INTO %s.%s VALUES (1, 99)", schema, schema, tb, schema, tb))
	t.Cleanup(func() { _, _ = h.direct.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+schema+" CASCADE") })

	steps := [][]pgproto3.FrontendMessage{
		{
			&pgproto3.Parse{Name: "s1", Query: fmt.Sprintf("SELECT id, n FROM %s WHERE id <= $1 ORDER BY id", tb)},
			&pgproto3.Describe{ObjectType: 'S', Name: "s1"},
			&pgproto3.Parse{Name: "s2", Query: fmt.Sprintf("SELECT v FROM %s WHERE v > 0 /*route='x'*/", tb)},
			&pgproto3.Sync{},
		},
		{&pgproto3.Query{String: "BEGIN"}},
		{
			&pgproto3.Bind{DestinationPortal: "p1", PreparedStatement: "s1", Parameters: [][]byte{[]byte("3")}, ResultFormatCodes: []int16{1}},
			&pgproto3.Describe{ObjectType: 'P', Name: "p1"},
			&pgproto3.Execute{Portal: "p1", MaxRows: 2},
			&pgproto3.Execute{Portal: "p1", MaxRows: 2},
			&pgproto3.Sync{},
		},
		{
			&pgproto3.Bind{PreparedStatement: "s1", Parameters: [][]byte{[]byte("5")}, ResultFormatCodes: []int16{0, 1}},
			&pgproto3.Execute{},
			&pgproto3.Sync{},
		},
		{
			&pgproto3.Parse{Query: fmt.Sprintf("UPDATE %s SET n = n + 1 WHERE id = $1", tb)},
			&pgproto3.Describe{ObjectType: 'S'},
			&pgproto3.Bind{Parameters: [][]byte{[]byte("1")}},
			&pgproto3.Describe{ObjectType: 'P'},
			&pgproto3.Execute{},
			&pgproto3.Sync{},
		},
		{
			&pgproto3.Parse{Query: fmt.Sprintf("UPDATE %s SET n = n + 1 WHERE id = $1 RETURNING n, id", tb)},
			&pgproto3.Bind{Parameters: [][]byte{[]byte("2")}, ResultFormatCodes: []int16{1, 0}},
			&pgproto3.Describe{ObjectType: 'P'},
			&pgproto3.Execute{},
			&pgproto3.Sync{},
		},
		{&pgproto3.Query{String: fmt.Sprintf("SELECT n FROM %s WHERE id = 2; SELECT 1", tb)}},
		{&pgproto3.Query{String: fmt.Sprintf("UPDATE %s SET n = n WHERE id = 3", tb)}},
		{&pgproto3.Query{String: fmt.Sprintf("SELECT * FROM %s WHERE id = 1", tb)}},
		{&pgproto3.Query{String: ""}},
		{&pgproto3.Query{String: "ROLLBACK"}},
		{
			&pgproto3.Parse{Name: "bad", Query: "SELEC 1"},
			&pgproto3.Bind{PreparedStatement: "s1", Parameters: [][]byte{[]byte("1")}},
			&pgproto3.Execute{},
			&pgproto3.Sync{},
		},
		{&pgproto3.Query{String: fmt.Sprintf("SET search_path = %s, public", schema)}},
		{
			&pgproto3.Bind{PreparedStatement: "s2", ResultFormatCodes: []int16{1}},
			&pgproto3.Execute{},
			&pgproto3.Sync{},
		},
		{&pgproto3.Query{String: "RESET search_path"}},
		{
			&pgproto3.Bind{PreparedStatement: "s1", Parameters: [][]byte{[]byte("2")}},
			&pgproto3.Execute{},
			&pgproto3.Sync{},
		},
		{
			&pgproto3.Close{ObjectType: 'S', Name: "s1"},
			&pgproto3.Sync{},
		},
	}
	// All steps directly first: its transaction holds row locks until its
	// ROLLBACK, so the two runs cannot overlap.
	direct := hijack(t, "", 0)
	var want [][]string
	for _, step := range steps {
		want = append(want, exchange(t, direct, step...))
	}
	through := hijack(t, "127.0.0.1", h.port)
	for i, step := range steps {
		got := exchange(t, through, step...)
		if fmt.Sprint(got) != fmt.Sprint(want[i]) {
			t.Fatalf("step %d: replies differ\nthrough the proxy:\n%v\ndirectly:\n%v", i, got, want[i])
		}
	}
	// Rolled back, failed, or untracked because of search_path: only the
	// last read of s1 is reported.
	txns, _ := h.reported()
	if len(txns) != 1 || len(txns[0].Reads) != 2 {
		t.Fatalf("want one transaction with 2 reads, got %+v", txns)
	}
}

// A check, then an insert, at the level of protocol messages: every reply
// through the proxy is the same as directly, byte for byte, although the
// INSERT goes out through the hidden statement with extra values. Also
// when an error earlier in the same batch makes PostgreSQL skip the
// hidden statement's Close and Parse, and in the simple protocol.
func TestCheckThenInsertSameMessagesAsDirect(t *testing.T) {
	tb := tableName("px_rawbook")
	h := newHarness(t, map[string]string{tb: "id int PRIMARY KEY, room int NOT NULL, day int NOT NULL"})
	check := &pgproto3.Parse{Query: fmt.Sprintf("SELECT id FROM %s WHERE room = $1 AND day = $2", tb)}
	runCheck := []pgproto3.FrontendMessage{
		check,
		&pgproto3.Bind{Parameters: [][]byte{[]byte("5"), {0, 0, 0, 7}}, ParameterFormatCodes: []int16{0, 1}},
		&pgproto3.Execute{},
	}
	insert := func(id byte) []pgproto3.FrontendMessage {
		return []pgproto3.FrontendMessage{
			&pgproto3.Bind{PreparedStatement: "ins", Parameters: [][]byte{{0, 0, 0, id}, []byte("5"), []byte("7")},
				ParameterFormatCodes: []int16{1, 0, 0}, ResultFormatCodes: []int16{1}},
			&pgproto3.Describe{ObjectType: 'P'},
			&pgproto3.Execute{},
		}
	}
	with := func(parts ...[]pgproto3.FrontendMessage) []pgproto3.FrontendMessage {
		var out []pgproto3.FrontendMessage
		for _, p := range parts {
			out = append(out, p...)
		}
		return append(out, &pgproto3.Sync{})
	}
	steps := [][]pgproto3.FrontendMessage{
		{
			&pgproto3.Parse{Name: "ins", Query: fmt.Sprintf("INSERT INTO %s (id, room, day) VALUES ($1, $2, $3) RETURNING id", tb)},
			&pgproto3.Describe{ObjectType: 'S', Name: "ins"},
			&pgproto3.Sync{},
		},
		{&pgproto3.Query{String: "BEGIN"}},
		with(runCheck, insert(1)),
		with(insert(2)),
		{&pgproto3.Query{String: "ROLLBACK"}},
		// An error first: the rest of the batch, hidden statement
		// included, is skipped.
		{&pgproto3.Query{String: "BEGIN"}},
		with(runCheck),
		with([]pgproto3.FrontendMessage{&pgproto3.Parse{Name: "bad", Query: "SELEC 1"}}, insert(3)),
		{&pgproto3.Query{String: "ROLLBACK"}},
		{&pgproto3.Query{String: "BEGIN"}},
		with(runCheck, insert(4)),
		{&pgproto3.Query{String: "ROLLBACK"}},
		// The simple protocol.
		{&pgproto3.Query{String: "BEGIN"}},
		{&pgproto3.Query{String: fmt.Sprintf("SELECT id FROM %s WHERE room = 5 AND day = 7", tb)}},
		{&pgproto3.Query{String: fmt.Sprintf("INSERT INTO %s (id, room, day) VALUES (5, 5, 7) RETURNING id", tb)}},
		{&pgproto3.Query{String: fmt.Sprintf("INSERT INTO %s (id, room, day) VALUES (6, 5, 7)", tb)}},
		{&pgproto3.Query{String: "ROLLBACK"}},
	}
	direct := hijack(t, "", 0)
	var want [][]string
	for _, step := range steps {
		want = append(want, exchange(t, direct, step...))
	}
	through := hijack(t, "127.0.0.1", h.port)
	for i, step := range steps {
		got := exchange(t, through, step...)
		if fmt.Sprint(got) != fmt.Sprint(want[i]) {
			t.Fatalf("step %d: replies differ\nthrough the proxy:\n%v\ndirectly:\n%v", i, got, want[i])
		}
	}
	if n := h.px.Stats().Desyncs; n != 0 {
		t.Fatalf("%d desyncs", n)
	}
	// The INSERTs really went through the hidden statement.
	got := exchange(t, through, &pgproto3.Query{String: "SELECT name FROM pg_prepared_statements ORDER BY name"})
	if !strings.Contains(fmt.Sprint(got), checkStmt) {
		t.Fatalf("no %s prepared: %v", checkStmt, got)
	}
}
