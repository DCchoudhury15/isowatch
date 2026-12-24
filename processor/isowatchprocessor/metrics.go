package isowatchprocessor

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// Metric names. The collector's own Prometheus endpoint (port 8888) serves
// them exactly like this, without a "_total" suffix (checked with collector
// v0.167). Other exporters may add one.
//
// The two "last" metrics hold a Unix time, for alerts. A counter with labels
// appears with its first anomaly, already at 1 or more, so an alert that
// waits for a counter to grow stays quiet the first time a bug happens. The
// time of the last one has no such gap.
const (
	metricAnomalies    = "isowatch_anomalies"
	metricLastAnomaly  = "isowatch_last_anomaly_timestamp_seconds"
	metricLostWrites   = "isowatch_lost_writes"
	metricLastLost     = "isowatch_last_lost_write_timestamp_seconds"
	metricTransactions = "isowatch_transactions"
	metricDecodeErrors = "isowatch_decode_errors"
	metricWindow       = "isowatch_window_transactions"
	metricIssues       = "isowatch_issues"
	metricDropped      = "isowatch_notifications_dropped"
)

// maxSeries limits how many label combinations isowatch_anomalies and
// isowatch_lost_writes can have, together. Table and transaction names come
// from app code, so the real number is small. If a bug in an app puts ids
// into transaction names, the extra combinations are counted under "other"
// instead of growing without limit.
const maxSeries = 500

const otherLabel = "other"

type telemetry struct {
	anomalies    metric.Int64Counter
	lastAnomaly  metric.Int64Gauge
	lostWrites   metric.Int64Counter
	lastLost     metric.Int64Gauge
	transactions metric.Int64Counter
	decodeErrors metric.Int64Counter
	dropped      metric.Int64Counter
	reg          metric.Registration

	mu     sync.Mutex
	series map[string]bool
}

func newTelemetry(mp metric.MeterProvider, p *isowatch) (*telemetry, error) {
	m := mp.Meter("github.com/DCchoudhury15/isowatch/processor/isowatchprocessor")
	t := &telemetry{series: map[string]bool{}}
	var errs, err error
	t.anomalies, err = m.Int64Counter(metricAnomalies,
		metric.WithDescription("Isolation anomalies found, by kind, tables and transaction names."),
		metric.WithUnit("{anomaly}"))
	errs = errors.Join(errs, err)
	t.lastAnomaly, err = m.Int64Gauge(metricLastAnomaly,
		metric.WithDescription("When the last isolation anomaly was found, as a Unix time, by kind, tables and transaction names."),
		metric.WithUnit("s"))
	errs = errors.Join(errs, err)
	t.lostWrites, err = m.Int64Counter(metricLostWrites,
		metric.WithDescription("Writes whose effect was overwritten by a transaction that never saw them."),
		metric.WithUnit("{write}"))
	errs = errors.Join(errs, err)
	t.lastLost, err = m.Int64Gauge(metricLastLost,
		metric.WithDescription("When the last lost write was found, as a Unix time, by table."),
		metric.WithUnit("s"))
	errs = errors.Join(errs, err)
	t.transactions, err = m.Int64Counter(metricTransactions,
		metric.WithDescription("Transactions read from isowatch.txn spans and checked."),
		metric.WithUnit("{transaction}"))
	errs = errors.Join(errs, err)
	t.decodeErrors, err = m.Int64Counter(metricDecodeErrors,
		metric.WithDescription("isowatch.txn spans that could not be read."),
		metric.WithUnit("{span}"))
	errs = errors.Join(errs, err)
	t.dropped, err = m.Int64Counter(metricDropped,
		metric.WithDescription("Webhook messages or protection writes dropped because the queue was full."),
		metric.WithUnit("{notification}"))
	errs = errors.Join(errs, err)
	window, err := m.Int64ObservableGauge(metricWindow,
		metric.WithDescription("Transactions kept in the checking window (requests, with group_by: trace)."),
		metric.WithUnit("{transaction}"))
	errs = errors.Join(errs, err)
	known, err := m.Int64ObservableGauge(metricIssues,
		metric.WithDescription("Issues kept in memory."),
		metric.WithUnit("{issue}"))
	errs = errors.Join(errs, err)
	if errs != nil {
		return nil, errs
	}
	t.reg, err = m.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		o.ObserveInt64(window, int64(p.checker.Stats().Live))
		o.ObserveInt64(known, int64(p.issues.len()))
		return nil
	}, window, known)
	if err != nil {
		return nil, err
	}
	// Show these from the start, at 0. Then Prometheus sees them grow the
	// first time something happens, and nobody has to guess whether a
	// metric that is not there means 0.
	t.transactions.Add(context.Background(), 0)
	t.decodeErrors.Add(context.Background(), 0)
	return t, nil
}

// anomaly counts one anomaly found at the given time. The table label lists
// the tables in the cycle and txn_name the transaction names, each sorted and
// joined with ",", so one anomaly adds exactly 1 and sum() is the number of
// anomalies.
func (t *telemetry) anomaly(ctx context.Context, g sig, now time.Time) {
	table, names := labelsFor(g)
	key := string(g.kind) + "\x00" + table + "\x00" + names
	t.mu.Lock()
	if !t.series[key] {
		if len(t.series) >= maxSeries {
			table, names = otherLabel, otherLabel
		} else {
			t.series[key] = true
		}
	}
	t.mu.Unlock()
	labels := metric.WithAttributes(
		attribute.String("kind", string(g.kind)),
		attribute.String("table", table),
		attribute.String("txn_name", names))
	t.anomalies.Add(ctx, 1, labels)
	t.lastAnomaly.Record(ctx, now.Unix(), labels)
}

func labelsFor(g sig) (table, names string) {
	table = strings.Join(g.tables, ",")
	names = strings.Join(g.names, ",")
	if names == "" {
		names = "unnamed"
	}
	return table, names
}

// lost counts n lost writes on a table, found at the given time.
func (t *telemetry) lost(ctx context.Context, table string, n int64, now time.Time) {
	key := "lost\x00" + table
	t.mu.Lock()
	if !t.series[key] {
		if len(t.series) >= maxSeries {
			table = otherLabel
		} else {
			t.series[key] = true
		}
	}
	t.mu.Unlock()
	labels := metric.WithAttributes(attribute.String("table", table))
	t.lostWrites.Add(ctx, n, labels)
	t.lastLost.Record(ctx, now.Unix(), labels)
}

// droppedNotifications counts n messages that were dropped. The two targets
// call it with 0 when they start (see newTelemetry).
func (t *telemetry) droppedNotifications(ctx context.Context, target string, n int64) {
	t.dropped.Add(ctx, n, metric.WithAttributes(attribute.String("target", target)))
}

func (t *telemetry) shutdown() {
	if t.reg != nil {
		_ = t.reg.Unregister()
	}
}
