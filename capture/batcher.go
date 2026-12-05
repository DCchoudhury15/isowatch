package capture

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"

	"github.com/DCchoudhury15/isowatch/history"
)

// ExporterStats count what an ExporterSink did with its spans. Every
// isowatch.txn span ends up in exactly one of Sent, Dropped or Failed, or is
// still Queued.
type ExporterStats struct {
	Queued  int   // waiting to be sent now
	Sent    int64 // accepted by the exporter
	Dropped int64 // not queued because the queue was full
	Failed  int64 // the exporter returned an error for their batch
}

// exportTimeout bounds one export call, like the OpenTelemetry batch span
// processor does. Exporters usually have a shorter timeout of their own.
const exportTimeout = 30 * time.Second

// batcher sends spans to an exporter in batches, in the background, like
// the OpenTelemetry batch span processor. Two differences: it counts what
// it loses (a full queue, a failed export) so lost coverage shows in Stats
// and the log, and it starts a new batch before one grows past maxBytes, so
// one very large transaction cannot make the collector refuse the spans
// sent with it.
type batcher struct {
	exp      sdktrace.SpanExporter
	queue    chan sdktrace.ReadOnlySpan
	timeout  time.Duration
	maxBatch int
	maxBytes int
	log      *slog.Logger

	sent, dropped, failed atomic.Int64
	dropping, failing     atomic.Bool // for logging only the start and the end of a problem

	flush    chan chan struct{}
	stop     chan struct{}
	done     chan struct{}
	stopOnce sync.Once
}

func newBatcher(exp sdktrace.SpanExporter, queue, maxBatch, maxBytes int, timeout time.Duration, log *slog.Logger) *batcher {
	b := &batcher{
		exp:      exp,
		queue:    make(chan sdktrace.ReadOnlySpan, queue),
		timeout:  timeout,
		maxBatch: maxBatch,
		maxBytes: maxBytes,
		log:      log,
		flush:    make(chan chan struct{}),
		stop:     make(chan struct{}),
		done:     make(chan struct{}),
	}
	go b.run()
	return b
}

func (b *batcher) stats() ExporterStats {
	return ExporterStats{
		Queued:  len(b.queue),
		Sent:    b.sent.Load(),
		Dropped: b.dropped.Load(),
		Failed:  b.failed.Load(),
	}
}

// OnStart implements sdktrace.SpanProcessor.
func (b *batcher) OnStart(context.Context, sdktrace.ReadWriteSpan) {}

// OnEnd queues a finished span. It never waits: when the queue is full the
// span is dropped and counted.
func (b *batcher) OnEnd(s sdktrace.ReadOnlySpan) {
	select {
	case <-b.stop:
		b.dropped.Add(1)
		return
	default:
	}
	select {
	case b.queue <- s:
		if b.dropping.Load() && b.dropping.CompareAndSwap(true, false) && b.log != nil {
			b.log.Info("isowatch: the span queue has room again", "dropped_so_far", b.dropped.Load())
		}
	default:
		b.dropped.Add(1)
		if b.dropping.CompareAndSwap(false, true) && b.log != nil {
			b.log.Warn("isowatch: the span queue is full (collector slow or down), dropping transactions; anomalies in them will be missed")
		}
	}
}

// size is roughly how many bytes a span adds to an export request: its
// history attribute plus a little for the rest.
func size(s sdktrace.ReadOnlySpan) int {
	n := 256
	for _, kv := range s.Attributes() {
		if string(kv.Key) == history.AttrHistory {
			n += len(kv.Value.AsString())
		}
	}
	return n
}

func (b *batcher) run() {
	defer close(b.done)
	var batch []sdktrace.ReadOnlySpan
	bytes := 0
	timer := time.NewTimer(b.timeout)
	defer timer.Stop()
	send := func() {
		if len(batch) > 0 {
			b.export(batch)
			batch, bytes = nil, 0
		}
	}
	add := func(s sdktrace.ReadOnlySpan) {
		n := size(s)
		if len(batch) > 0 && bytes+n > b.maxBytes {
			send()
		}
		batch = append(batch, s)
		bytes += n
		if len(batch) >= b.maxBatch {
			send()
		}
	}
	drain := func() {
		for {
			select {
			case s := <-b.queue:
				add(s)
			default:
				send()
				return
			}
		}
	}
	for {
		select {
		case s := <-b.queue:
			add(s)
		case <-timer.C:
			send()
			timer.Reset(b.timeout)
		case reply := <-b.flush:
			drain()
			close(reply)
		case <-b.stop:
			drain()
			return
		}
	}
}

func (b *batcher) export(batch []sdktrace.ReadOnlySpan) {
	ctx, cancel := context.WithTimeout(context.Background(), exportTimeout)
	defer cancel()
	if err := b.exp.ExportSpans(ctx, batch); err != nil {
		b.failed.Add(int64(len(batch)))
		if b.failing.CompareAndSwap(false, true) && b.log != nil {
			b.log.Warn("isowatch: sending transactions failed; anomalies in them will be missed", "error", err, "spans", len(batch))
		}
		return
	}
	b.sent.Add(int64(len(batch)))
	if b.failing.Load() && b.failing.CompareAndSwap(true, false) && b.log != nil {
		b.log.Info("isowatch: sending transactions works again", "failed_so_far", b.failed.Load())
	}
}

// ForceFlush sends every queued span and waits until that is done.
func (b *batcher) ForceFlush(ctx context.Context) error {
	reply := make(chan struct{})
	select {
	case b.flush <- reply:
	case <-b.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case <-reply:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Shutdown sends what is queued, stops, and shuts the exporter down.
func (b *batcher) Shutdown(ctx context.Context) error {
	b.stopOnce.Do(func() { close(b.stop) })
	select {
	case <-b.done:
	case <-ctx.Done():
		return ctx.Err()
	}
	return b.exp.Shutdown(ctx)
}
