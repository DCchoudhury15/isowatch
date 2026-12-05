package isowatchprocessor

import (
	"context"
	"fmt"
	"testing"

	"go.opentelemetry.io/collector/pdata/ptrace"

	"github.com/DCchoudhury15/isowatch/history"
)

// benchBatch is one OTLP request of 512 isowatch.txn spans: each reads one
// row and updates it, spread over 10,000 rows, with the SQL text, like the
// capture library sends them.
func benchBatch(start int, last map[string]uint32) ptrace.Traces {
	td := ptrace.NewTraces()
	for i := start; i < start+512; i++ {
		key := fmt.Sprintf("%016x", i%10000)
		x := uint32(1_000_000 + i)
		prev, ok := last[key]
		if !ok {
			prev = 1
		}
		last[key] = x
		txn := &history.Txn{
			ID: fmt.Sprintf("%016x", i), Name: "deposit", Source: "7712774237395902507", Xids: []uint32{x},
			Statements: []string{"SELECT balance FROM accounts WHERE id = $1", "UPDATE accounts SET balance = $1 WHERE id = $2"},
			Reads:      []history.Read{{Table: "public.accounts", Key: key, Xmin: prev, Stmt: 0, Q: 0}},
			Writes:     []history.Write{{Table: "public.accounts", OldKey: key, OldXmin: prev, NewKey: key, NewXmin: x, Stmt: 1, Q: 1}},
		}
		addTxnSpan(td, byte(i), byte(i>>8), txn)
	}
	return td
}

// BenchmarkConsumeTraces measures the collector's work per transaction:
// decoding the span, checking it, and dropping the isowatch.txn spans.
func BenchmarkConsumeTraces(b *testing.B) {
	p, _ := newTestProcessor(b, createDefaultConfig())
	last := map[string]uint32{}
	batches := make([]ptrace.Traces, 0, 64)
	for n := 0; n < 64; n++ {
		batches = append(batches, benchBatch(n*512, last))
	}
	b.ReportAllocs()
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		b.StopTimer()
		if n%64 == 0 && n > 0 {
			for j := range batches {
				batches[j] = benchBatch((n+j)*512, last)
			}
		}
		td := ptrace.NewTraces()
		batches[n%64].CopyTo(td)
		b.StartTimer()
		if err := p.ConsumeTraces(context.Background(), td); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*512), "ns/txn")
}
