package capture

import (
	"strconv"
	"testing"

	"github.com/DCchoudhury15/isowatch/capture/rewrite"
	"github.com/DCchoudhury15/isowatch/history"
)

// BenchmarkRecordReadUpdate measures what capture itself does for one
// transaction that reads a row and updates it, without the database: plan
// lookup aside, turning the hidden column values into a history.
func BenchmarkRecordReadUpdate(b *testing.B) {
	for _, mode := range []KeyMode{HashKeys, RawKeys} {
		name := "hashed"
		if mode == RawKeys {
			name = "raw"
		}
		b.Run(name, func(b *testing.B) {
			m := &Monitor{cfg: Config{KeyMode: mode}, maxReads: 10000}
			tbl := &rewrite.Table{Schema: "public", Name: "accounts", PK: []string{"id"}, Qualified: "public.accounts"}
			read := &rewrite.Plan{Kind: rewrite.Read, Groups: []rewrite.Group{{Table: tbl}}, Hidden: 2, Normalized: "SELECT balance FROM accounts WHERE id = $1"}
			write := &rewrite.Plan{Kind: rewrite.Write, Groups: []rewrite.Group{{Table: tbl}}, Hidden: 4, Normalized: "UPDATE accounts SET balance = $1 WHERE id = $2"}
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				t := &Tx{m: m, txn: history.Txn{ID: "t"}}
				key := []byte(strconv.Itoa(1 + i%1000))
				x := []byte(strconv.Itoa(5000 + i))
				nx := []byte(strconv.Itoa(6000 + i))
				q := t.queryIndex("SELECT balance FROM accounts WHERE id = $1", read.Normalized)
				t.record(read, 0, q, [][]byte{x, key}, nil)
				q = t.queryIndex("UPDATE accounts SET balance = $1 WHERE id = $2", write.Normalized)
				t.record(write, 1, q, [][]byte{x, key, nx, key}, nil)
				if len(t.txn.Reads) != 1 || len(t.txn.Writes) != 1 {
					b.Fatal("not recorded")
				}
			}
		})
	}
}

// BenchmarkRecordCount measures recording a count over 1,000 rows: the
// list of the rows it read, as the database sends it, becomes 1,000 reads.
func BenchmarkRecordCount(b *testing.B) {
	m := &Monitor{cfg: Config{KeyMode: HashKeys}, maxReads: -1}
	tbl := &rewrite.Table{Schema: "public", Name: "comment", PK: []string{"id"}, Qualified: "public.comment"}
	p := &rewrite.Plan{Kind: rewrite.AggRead, Hidden: 2, Snap: 2, Normalized: "SELECT count(*) FROM comment WHERE issue_id = $1",
		Preds: []rewrite.Pred{{Table: tbl, Col: 0, Text: "issue_id = $1", Params: []int{1}}}}
	list := pgList(1000)
	snap := []byte("900:950:910,920")
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		t := &Tx{m: m, txn: history.Txn{ID: "t"}}
		q := t.queryIndex("SELECT count(*) FROM comment WHERE issue_id = $1", p.Normalized)
		t.record(p, 0, q, [][]byte{list, snap}, []string{"abc"})
		if len(t.txn.Reads) != 1000 {
			b.Fatal("not recorded", len(t.txn.Reads))
		}
	}
}

// BenchmarkNoteRead measures what every tracked SELECT of one table now
// costs in a transaction: keeping it, with its values, for an INSERT that
// may follow (see check.go). Eight reads fill the list once.
func BenchmarkNoteRead(b *testing.B) {
	m := &Monitor{cfg: Config{KeyMode: HashKeys}, maxReads: 10000}
	tbl := &rewrite.Table{Schema: "public", Name: "accounts", PK: []string{"id"}, Qualified: "public.accounts"}
	read := &rewrite.Plan{Kind: rewrite.Read, Groups: []rewrite.Group{{Table: tbl}}, Hidden: 2, MayCheck: true}
	args := []any{42}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		t := &Tx{m: m, txn: history.Txn{ID: "t"}}
		for s := 0; s < 8; s++ {
			t.noteRead("SELECT id FROM accounts WHERE owner = $1", read, args, s, 0)
		}
	}
}
