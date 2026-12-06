package history

import (
	"encoding/json"
	"fmt"
	"strings"
)

// Span and attribute names used when a transaction travels as an
// OpenTelemetry span. The capture library writes them and the collector
// processor reads them.
const (
	SpanName      = "isowatch.txn"
	AnomalySpan   = "isowatch.anomaly"
	AttrSchema    = "isowatch.schema"
	AttrTxnID     = "isowatch.txn.id"
	AttrTxnName   = "isowatch.txn.name"
	AttrIsolation = "isowatch.txn.isolation"
	AttrXids      = "isowatch.txn.xids"
	AttrSource    = "isowatch.txn.source"
	AttrHistory   = "isowatch.txn.history"
	SchemaVersion = 1
)

// payload is the part of a Txn that travels as one JSON attribute.
type payload struct {
	Reads      []Read     `json:"r,omitempty"`
	Writes     []Write    `json:"w,omitempty"`
	Statements []string   `json:"q,omitempty"`
	Preds      []PredRead `json:"p,omitempty"`
}

// EncodeHistory returns the JSON for the reads, writes, statements and
// reads by condition. The bytes are the same as encoding/json gives for
// payload; see fastcodec.go.
func EncodeHistory(t *Txn) (string, error) {
	var b strings.Builder
	b.Grow(historySize(t))
	writeHistory(&b, t)
	return b.String(), nil
}

// DecodeHistory fills the reads, writes, statements and reads by condition
// of t from JSON.
// Strings in t may share memory with s.
func DecodeHistory(s string, t *Txn) error {
	if decodeFast(s, t) {
		return nil
	}
	var p payload
	if err := json.Unmarshal([]byte(s), &p); err != nil {
		return fmt.Errorf("isowatch: bad %s attribute: %w", AttrHistory, err)
	}
	t.Reads, t.Writes, t.Statements, t.Preds = p.Reads, p.Writes, p.Statements, p.Preds
	return nil
}
