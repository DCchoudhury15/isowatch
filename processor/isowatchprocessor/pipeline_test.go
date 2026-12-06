package isowatchprocessor

import (
	"context"
	"fmt"
	"runtime"
	"strings"
	"testing"

	"go.opentelemetry.io/collector/pdata/ptrace"

	"github.com/DCchoudhury15/isowatch/history"
)

// raceBatch is one batch of 1,000 spans over 20 rows, so many writers
// based their update on a stale read: lost updates all through it. Every
// 97th span is broken.
func raceBatch() ptrace.Traces {
	td := ptrace.NewTraces()
	last := map[string]uint32{}
	for i := 0; i < 1000; i++ {
		key := fmt.Sprint(i % 20)
		x := uint32(1000 + i)
		prev, ok := last[key]
		if !ok {
			prev = 1
		}
		read := prev
		if i%3 == 0 && prev > 1 {
			read = prev - 20 // a stale read: the version before the last one
		}
		last[key] = x
		txn := &history.Txn{
			ID: fmt.Sprintf("t%04d", i), Name: "deposit", Xids: []uint32{x},
			Reads:  []history.Read{{Table: "public.accounts", Key: key, Xmin: read}},
			Writes: []history.Write{{Table: "public.accounts", OldKey: key, OldXmin: prev, NewKey: key, NewXmin: x, Stmt: 1}},
		}
		addTxnSpan(td, byte(i), byte(i>>8), txn)
		if i%97 == 0 {
			td.ResourceSpans().At(i).ScopeSpans().At(0).Spans().At(0).Attributes().PutStr(history.AttrHistory, "{broken")
		}
	}
	return td
}

// The goroutines that decode ahead must not change what the checker sees:
// the same anomalies, in the same order, with one core or many.
func TestDecodeAheadKeepsOrder(t *testing.T) {
	run := func(procs int) (string, int) {
		old := runtime.GOMAXPROCS(procs)
		defer runtime.GOMAXPROCS(old)
		cfg := createDefaultConfig()
		cfg.DropTxnSpans = true
		p, sink := newTestProcessor(t, cfg)
		if err := p.ConsumeTraces(context.Background(), raceBatch()); err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, s := range spansNamed(sink, history.AnomalySpan) {
			got = append(got, strAttr(t, s, "isowatch.anomaly.summary"))
		}
		return strings.Join(got, "\n"), len(spansNamed(sink, history.SpanName))
	}
	one, leftOne := run(1)
	many, leftMany := run(8)
	if one == "" {
		t.Fatal("the batch should have anomalies")
	}
	if one != many {
		t.Fatalf("1 core:\n%s\n\n8 cores:\n%s", one, many)
	}
	if leftOne != 0 || leftMany != 0 {
		t.Fatalf("isowatch.txn spans left: %d and %d", leftOne, leftMany)
	}
}
