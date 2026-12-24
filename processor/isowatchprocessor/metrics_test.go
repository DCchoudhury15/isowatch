package isowatchprocessor

import (
	"context"
	"fmt"
	"testing"
	"time"

	"go.opentelemetry.io/collector/component/componenttest"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"go.opentelemetry.io/collector/processor"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/DCchoudhury15/isowatch/history"
)

// telemetrySettings returns processor settings whose metrics go to a
// manual reader, like the collector's own metrics endpoint would read them.
func telemetrySettings(t *testing.T) (*componenttest.Telemetry, processor.Settings) {
	t.Helper()
	tel := componenttest.NewTelemetry()
	t.Cleanup(func() { _ = tel.Shutdown(context.Background()) })
	set := nopSettings()
	set.TelemetrySettings = tel.NewTelemetrySettings()
	return tel, set
}

// sumOf returns the value of a counter for one set of labels (all points
// added together when labels is nil).
func sumOf(t *testing.T, tel *componenttest.Telemetry, name string, labels ...attribute.KeyValue) int64 {
	t.Helper()
	m, err := tel.GetMetric(name)
	if err != nil {
		t.Fatal(err)
	}
	sum, ok := m.Data.(metricdata.Sum[int64])
	if !ok {
		t.Fatalf("%s is %T, want an int64 sum", name, m.Data)
	}
	want := attribute.NewSet(labels...)
	var total int64
	for _, dp := range sum.DataPoints {
		if labels == nil || dp.Attributes.Equals(&want) {
			total += dp.Value
		}
	}
	return total
}

func gaugeOf(t *testing.T, tel *componenttest.Telemetry, name string) int64 {
	t.Helper()
	m, err := tel.GetMetric(name)
	if err != nil {
		t.Fatal(err)
	}
	g, ok := m.Data.(metricdata.Gauge[int64])
	if !ok || len(g.DataPoints) != 1 {
		t.Fatalf("%s is %T with unexpected points", name, m.Data)
	}
	return g.DataPoints[0].Value
}

func TestMetricsCountEveryOccurrence(t *testing.T) {
	tel, set := telemetrySettings(t)
	p, sink, _ := startProcessor(t, set, createDefaultConfig())

	for n := 0; n < 3; n++ {
		sendRace(t, p, n, depositRace)
	}
	unnamed := depositRace
	unnamed.nameA, unnamed.nameB = "", ""
	sendRace(t, p, 3, unnamed)

	// One span that cannot be read.
	bad := ptrace.NewTraces()
	span := bad.ResourceSpans().AppendEmpty().ScopeSpans().AppendEmpty().Spans().AppendEmpty()
	span.SetName(history.SpanName)
	span.Attributes().PutStr(history.AttrHistory, "{not json")
	if err := p.ConsumeTraces(context.Background(), bad); err != nil {
		t.Fatal(err)
	}

	// per_issue added only 2 spans, but the metrics count all 4 anomalies.
	if n := len(spansNamed(sink, history.AnomalySpan)); n != 2 {
		t.Fatalf("want 2 anomaly spans, got %d", n)
	}
	lost := []attribute.KeyValue{
		attribute.String("kind", "lost-update"), attribute.String("table", "public.acct"),
		attribute.String("txn_name", "deposit")}
	if got := sumOf(t, tel, metricAnomalies, lost...); got != 3 {
		t.Fatalf("isowatch_anomalies{deposit} = %d, want 3", got)
	}
	anon := []attribute.KeyValue{
		attribute.String("kind", "lost-update"), attribute.String("table", "public.acct"),
		attribute.String("txn_name", "unnamed")}
	if got := sumOf(t, tel, metricAnomalies, anon...); got != 1 {
		t.Fatalf("isowatch_anomalies{unnamed} = %d, want 1", got)
	}
	if got := sumOf(t, tel, metricTransactions); got != 8 {
		t.Fatalf("isowatch_transactions = %d, want 8", got)
	}
	if got := sumOf(t, tel, metricDecodeErrors); got != 1 {
		t.Fatalf("isowatch_decode_errors = %d, want 1", got)
	}
	if got := gaugeOf(t, tel, metricWindow); got != 8 {
		t.Fatalf("isowatch_window_transactions = %d, want 8", got)
	}
	if got := gaugeOf(t, tel, metricIssues); got != 2 {
		t.Fatalf("isowatch_issues = %d, want 2", got)
	}

	// After the window, the gauge goes back to 0.
	p.tick(time.Now().Add(time.Hour))
	if got := gaugeOf(t, tel, metricWindow); got != 0 {
		t.Fatalf("isowatch_window_transactions after eviction = %d, want 0", got)
	}
}

// timeOf returns the value of a "last ..." metric for one set of labels.
func timeOf(t *testing.T, tel *componenttest.Telemetry, name string, labels ...attribute.KeyValue) int64 {
	t.Helper()
	m, err := tel.GetMetric(name)
	if err != nil {
		t.Fatal(err)
	}
	g, ok := m.Data.(metricdata.Gauge[int64])
	if !ok {
		t.Fatalf("%s is %T, want an int64 gauge", name, m.Data)
	}
	want := attribute.NewSet(labels...)
	for _, dp := range g.DataPoints {
		if dp.Attributes.Equals(&want) {
			return dp.Value
		}
	}
	t.Fatalf("%s has no value for %v", name, labels)
	return 0
}

// The alerts ask when the last problem of a kind happened. Each set of
// labels has its own time, and it moves with every anomaly, also those that
// add no span.
func TestLastProblemTimes(t *testing.T) {
	tel, set := telemetrySettings(t)
	p, _, _ := startProcessor(t, set, createDefaultConfig())
	at := time.Unix(1_800_000_000, 0)
	p.now = func() time.Time { return at }
	withdraw := depositRace
	withdraw.nameA, withdraw.nameB = "withdraw", "withdraw"
	labels := func(name string) []attribute.KeyValue {
		return []attribute.KeyValue{attribute.String("kind", "lost-update"), attribute.String("table", "public.acct"), attribute.String("txn_name", name)}
	}

	sendRace(t, p, 0, depositRace)
	if got := timeOf(t, tel, metricLastAnomaly, labels("deposit")...); got != 1_800_000_000 {
		t.Fatalf("time of the first anomaly = %d", got)
	}
	at = at.Add(5 * time.Minute)
	sendRace(t, p, 1, withdraw)
	at = at.Add(5 * time.Minute)
	sendRace(t, p, 2, withdraw)
	if got := timeOf(t, tel, metricLastAnomaly, labels("deposit")...); got != 1_800_000_000 {
		t.Fatalf("time for deposit = %d, want it unchanged", got)
	}
	if got := timeOf(t, tel, metricLastAnomaly, labels("withdraw")...); got != 1_800_000_600 {
		t.Fatalf("time for withdraw = %d, want the second one", got)
	}

	// Lost writes are measured on the timer, so they have its time.
	p.tick(time.Unix(1_800_000_630, 0))
	table := attribute.String("table", "public.acct")
	if got := timeOf(t, tel, metricLastLost, table); got != 1_800_000_630 {
		t.Fatalf("time of the lost writes = %d", got)
	}
	p.tick(time.Unix(1_800_000_660, 0)) // nothing new
	if got := timeOf(t, tel, metricLastLost, table); got != 1_800_000_630 {
		t.Fatalf("time of the lost writes after a quiet tick = %d", got)
	}
}

// Counters whose labels are known are there from the start, at 0, so that
// Prometheus sees the first increase.
func TestCountersStartAtZero(t *testing.T) {
	tel, set := telemetrySettings(t)
	cfg := createDefaultConfig()
	cfg.Webhook.URL = "http://localhost:1/hook"
	cfg.Protection.DSN = "postgres://nobody@localhost:1/none"
	startProcessor(t, set, cfg)
	points := func(name string) []metricdata.DataPoint[int64] {
		m, err := tel.GetMetric(name)
		if err != nil {
			t.Fatal(err)
		}
		return m.Data.(metricdata.Sum[int64]).DataPoints
	}
	for name, want := range map[string]int{metricTransactions: 1, metricDecodeErrors: 1, metricDropped: 2} {
		got := points(name)
		if len(got) != want {
			t.Fatalf("%s has %d values at the start, want %d", name, len(got), want)
		}
		for _, dp := range got {
			if dp.Value != 0 {
				t.Fatalf("%s starts at %d", name, dp.Value)
			}
		}
	}
	for _, target := range []string{"webhook", "protection"} {
		if got := sumOf(t, tel, metricDropped, attribute.String("target", target)); got != 0 {
			t.Fatalf("%s{%s} = %d", metricDropped, target, got)
		}
	}
}

func TestLostWritesAreCountedOnce(t *testing.T) {
	tel, set := telemetrySettings(t)
	cfg := createDefaultConfig()
	cfg.Report = "every"
	p, sink, _ := startProcessor(t, set, cfg)

	// Each race loses exactly one write (A's deposit).
	for n := 0; n < 3; n++ {
		sendRace(t, p, n, depositRace)
	}
	p.tick(time.Now())
	table := attribute.String("table", "public.acct")
	if got := sumOf(t, tel, metricLostWrites, table); got != 3 {
		t.Fatalf("isowatch_lost_writes = %d, want 3", got)
	}
	// Measuring again without new races adds nothing.
	p.tick(time.Now())
	if got := sumOf(t, tel, metricLostWrites, table); got != 3 {
		t.Fatalf("isowatch_lost_writes = %d after a quiet tick, want 3", got)
	}
	// Two more races, then the old transactions leave the window: only
	// the new losses are added.
	for n := 3; n < 5; n++ {
		sendRace(t, p, n, depositRace)
	}
	p.tick(time.Now().Add(time.Hour))
	if got := sumOf(t, tel, metricLostWrites, table); got != 5 {
		t.Fatalf("isowatch_lost_writes = %d, want 5", got)
	}
	sendRace(t, p, 5, depositRace)
	p.tick(time.Now().Add(2 * time.Hour))
	if got := sumOf(t, tel, metricLostWrites, table); got != 6 {
		t.Fatalf("isowatch_lost_writes = %d after eviction, want 6", got)
	}

	// The issue knows its lost writes, and the next span carries them.
	sendRace(t, p, 6, depositRace)
	spans := spansNamed(sink, history.AnomalySpan)
	if lw := intAttr(t, spans[len(spans)-1], "isowatch.issue.lost_writes"); lw != 6 {
		t.Fatalf("issue lost_writes = %d, want 6", lw)
	}
}

// Lost writes on two tables in the same interval are counted under each
// table. They used to be counted together under the label "several".
func TestLostWritesAreLabelledByTable(t *testing.T) {
	tel, set := telemetrySettings(t)
	cfg := createDefaultConfig()
	cfg.Report = "every" // a span for every anomaly, so the later ones carry the counts
	p, sink, _ := startProcessor(t, set, cfg)
	sendRace(t, p, 0, depositRace)
	ledger := depositRace
	ledger.table = "public.ledger"
	sendRace(t, p, 1, ledger)
	p.tick(time.Now())
	m, err := tel.GetMetric(metricLostWrites)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int64{}
	for _, dp := range m.Data.(metricdata.Sum[int64]).DataPoints {
		v, _ := dp.Attributes.Value("table")
		got[v.AsString()] += dp.Value
	}
	if len(got) != 2 || got["public.acct"] != 1 || got["public.ledger"] != 1 {
		t.Fatalf("isowatch_lost_writes by table = %v, want public.acct: 1, public.ledger: 1", got)
	}
	// Each issue is the only one on its table, so each gets its lost write.
	sendRace(t, p, 2, depositRace)
	sendRace(t, p, 3, ledger)
	spans := spansNamed(sink, history.AnomalySpan)
	if len(spans) != 4 {
		t.Fatalf("%d anomaly spans, want 4", len(spans))
	}
	for _, s := range spans[2:] {
		if lw := intAttr(t, s, "isowatch.issue.lost_writes"); lw != 1 {
			t.Fatalf("issue lost_writes = %d, want 1", lw)
		}
	}
}

// Two issues on one table in the same interval: their lost writes cannot be
// split between them, so neither issue gets them. The metric counts them.
func TestLostWritesOfASharedTableGoToNoIssue(t *testing.T) {
	tel, set := telemetrySettings(t)
	cfg := createDefaultConfig()
	cfg.Report = "every"
	p, sink, _ := startProcessor(t, set, cfg)
	withdraw := depositRace
	withdraw.nameA, withdraw.nameB = "withdraw", "withdraw"
	sendRace(t, p, 0, depositRace)
	sendRace(t, p, 1, withdraw)
	p.tick(time.Now())
	if got := sumOf(t, tel, metricLostWrites, attribute.String("table", "public.acct")); got != 2 {
		t.Fatalf("isowatch_lost_writes = %d, want 2", got)
	}
	sendRace(t, p, 2, depositRace)
	sendRace(t, p, 3, withdraw)
	spans := spansNamed(sink, history.AnomalySpan)
	if len(spans) != 4 {
		t.Fatalf("%d anomaly spans, want 4", len(spans))
	}
	for _, s := range spans[2:] {
		// The attribute is left out when an issue has no lost writes.
		if v, ok := s.Attributes().Get("isowatch.issue.lost_writes"); ok && v.Int() != 0 {
			t.Fatalf("issue lost_writes = %d, want none: two issues shared the table", v.Int())
		}
	}
}

func TestLostWritesOnIgnoredTablesAreNotCounted(t *testing.T) {
	tel, set := telemetrySettings(t)
	cfg := createDefaultConfig()
	cfg.IgnoreTables = []string{"sessions"}
	p, _, _ := startProcessor(t, set, cfg)

	ignored := depositRace
	ignored.table = "public.sessions"
	sendRace(t, p, 0, ignored)
	p.tick(time.Now())
	sendRace(t, p, 1, depositRace)
	p.tick(time.Now())
	if got := sumOf(t, tel, metricLostWrites); got != 1 {
		t.Fatalf("isowatch_lost_writes = %d, want 1 (the sessions loss is ignored)", got)
	}
}

func TestAnomalyLabelsAreBounded(t *testing.T) {
	tel, set := telemetrySettings(t)
	p, _, _ := startProcessor(t, set, createDefaultConfig())

	// An app that puts an id into the transaction name.
	for n := 0; n < maxSeries+20; n++ {
		r := depositRace
		r.nameA = fmt.Sprintf("deposit-%d", n)
		r.nameB = r.nameA
		sendRace(t, p, n, r)
	}
	m, err := tel.GetMetric(metricAnomalies)
	if err != nil {
		t.Fatal(err)
	}
	points := m.Data.(metricdata.Sum[int64]).DataPoints
	if len(points) != maxSeries+1 {
		t.Fatalf("want %d series (%d + other), got %d", maxSeries+1, maxSeries, len(points))
	}
	other := []attribute.KeyValue{
		attribute.String("kind", "lost-update"), attribute.String("table", otherLabel),
		attribute.String("txn_name", otherLabel)}
	if got := sumOf(t, tel, metricAnomalies, other...); got != 20 {
		t.Fatalf("other = %d, want 20", got)
	}
	if got := sumOf(t, tel, metricAnomalies); got != maxSeries+20 {
		t.Fatalf("sum of all series = %d, want %d", got, maxSeries+20)
	}
}
