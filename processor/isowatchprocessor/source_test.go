package isowatchprocessor

import (
	"context"
	"testing"

	"go.opentelemetry.io/collector/pdata/ptrace"

	"github.com/DCchoudhury15/isowatch/history"
)

// The lost update pair from the checker tests: both read 760, A wrote 761,
// B replaced 761 without seeing it.
func sourcedPair(srcA, srcB string) ptrace.Traces {
	a := &history.Txn{ID: "A", Source: srcA, Xids: []uint32{761},
		Reads:  []history.Read{{Table: "public.acct", Key: "1", Xmin: 760, Stmt: 0}},
		Writes: []history.Write{{Table: "public.acct", OldKey: "1", OldXmin: 760, NewKey: "1", NewXmin: 761, Stmt: 1}}}
	b := &history.Txn{ID: "B", Source: srcB, Xids: []uint32{762},
		Reads:  []history.Read{{Table: "public.acct", Key: "1", Xmin: 760, Stmt: 0}},
		Writes: []history.Write{{Table: "public.acct", OldKey: "1", OldXmin: 761, NewKey: "1", NewXmin: 762, Stmt: 1}}}
	td := ptrace.NewTraces()
	addTxnSpan(td, 1, 1, a)
	addTxnSpan(td, 2, 2, b)
	return td
}

// The collector reads the source of each transaction, so two clusters with
// the same table, key and xmin are not mixed up.
func TestCollectorKeepsSourcesApart(t *testing.T) {
	p, sink := newTestProcessor(t, createDefaultConfig())
	if err := p.ConsumeTraces(context.Background(), sourcedPair("prod", "staging")); err != nil {
		t.Fatal(err)
	}
	if got := anomalySpans(sink); len(got) != 0 {
		t.Fatalf("transactions on two clusters must not form an anomaly, got %d", len(got))
	}

	p, sink = newTestProcessor(t, createDefaultConfig())
	if err := p.ConsumeTraces(context.Background(), sourcedPair("prod", "prod")); err != nil {
		t.Fatal(err)
	}
	if got := anomalySpans(sink); len(got) != 1 {
		t.Fatalf("want 1 anomaly on one cluster, got %d", len(got))
	}
}
