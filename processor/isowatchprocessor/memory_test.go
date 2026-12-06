package isowatchprocessor

import (
	"context"
	"runtime"
	"testing"
)

// The checker keeps every transaction of the window, so what it keeps per
// transaction sets how much memory the collector needs. Each transaction
// is decoded from one history string; if anything the checker keeps still
// points into that string, all of it stays (about 1,390 bytes per
// transaction here, against about 930 when nothing does).
func TestKeepsLittlePerTransaction(t *testing.T) {
	if testing.Short() {
		t.Skip("adds 100,000 transactions")
	}
	p, _ := newTestProcessor(t, createDefaultConfig())
	last := map[string]uint32{}
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	const batches = 200
	for n := 0; n < batches; n++ {
		if err := p.ConsumeTraces(context.Background(), benchBatch(n*512, last)); err != nil {
			t.Fatal(err)
		}
	}
	runtime.GC()
	runtime.GC()
	runtime.ReadMemStats(&after)
	if live := p.checker.Stats().Live; live != batches*512 {
		t.Fatalf("%d transactions in the window, want %d", live, batches*512)
	}
	per := (int64(after.HeapAlloc) - int64(before.HeapAlloc)) / (batches * 512)
	t.Logf("about %d bytes per transaction in the window", per)
	if per > 1150 {
		t.Fatalf("keeps %d bytes per transaction, want at most 1150", per)
	}
	runtime.KeepAlive(p)
}
