package capture

import (
	"crypto/sha256"
	"database/sql/driver"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"reflect"
	"strconv"
	"time"

	"github.com/DCchoudhury15/isowatch/capture/rewrite"
	"github.com/DCchoudhury15/isowatch/history"
)

// predIDs names the conditions of a statement (see rewrite.Pred): a hash
// of the condition's SQL text and the values of the parameters it uses.
// The same text with the same values chooses the same rows in every
// session, so reads with the same id read the same condition.
//
// arg returns the value of parameter $n as bytes (nil for NULL), and false
// when it is not known. An id is "" when a value is not known: that read is
// then recorded as plain reads only.
func predIDs(p *rewrite.Plan, arg func(n int) ([]byte, bool)) []string {
	if p.Snap == 0 || len(p.Preds) == 0 {
		return nil
	}
	ids := make([]string, len(p.Preds))
	for i, pr := range p.Preds {
		ids[i] = predID(pr.Text, pr.Params, arg)
	}
	return ids
}

// predID names one condition: see predIDs. It is "" when text is "" or a
// value is not known.
func predID(text string, params []int, arg func(n int) ([]byte, bool)) string {
	if text == "" {
		return ""
	}
	h := sha256.New()
	h.Write([]byte(text))
	for _, n := range params {
		v, known := arg(n)
		if !known {
			return ""
		}
		// A marker and the length keep NULL, "" and the boundaries
		// between values apart.
		var head [9]byte
		if v != nil {
			head[0] = 1
			binary.BigEndian.PutUint64(head[1:], uint64(len(v)))
		}
		h.Write(head[:])
		h.Write(v)
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// noArgs is the arg function of a statement without parameters.
func noArgs(int) ([]byte, bool) { return nil, false }

// goArgs returns the arg function for parameters passed as Go values.
func goArgs(args []any) func(int) ([]byte, bool) {
	return func(n int) ([]byte, bool) {
		if n < 1 || n > len(args) {
			return nil, false
		}
		return argBytes(args[n-1], 0)
	}
}

// argBytes encodes one Go value so that equal values give equal bytes. A
// type letter keeps "1" and 1 apart. It reports false for a value it
// cannot encode for sure (for example a struct without a Value method).
func argBytes(v any, depth int) ([]byte, bool) {
	if depth > 4 {
		return nil, false
	}
	switch x := v.(type) {
	case nil:
		return nil, true
	case string:
		return append([]byte{'s'}, x...), true
	case []byte:
		if x == nil {
			return nil, true
		}
		return append([]byte{'b'}, x...), true
	case bool:
		if x {
			return []byte("B1"), true
		}
		return []byte("B0"), true
	case time.Time:
		return append([]byte{'T'}, x.UTC().Format(time.RFC3339Nano)...), true
	}
	rv := reflect.ValueOf(v)
	if rv.Kind() == reflect.Pointer {
		if rv.IsNil() {
			return nil, true
		}
	}
	if val, ok := v.(driver.Valuer); ok {
		out, err := val.Value()
		if err != nil {
			return nil, false
		}
		return argBytes(out, depth+1)
	}
	switch rv.Kind() {
	case reflect.Pointer:
		return argBytes(rv.Elem().Interface(), depth+1)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return strconv.AppendInt([]byte{'i'}, rv.Int(), 10), true
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return strconv.AppendUint([]byte{'i'}, rv.Uint(), 10), true
	case reflect.Float32, reflect.Float64:
		return strconv.AppendFloat([]byte{'f'}, rv.Float(), 'g', -1, 64), true
	case reflect.String:
		return append([]byte{'s'}, rv.String()...), true
	case reflect.Bool:
		return argBytes(rv.Bool(), depth+1)
	case reflect.Slice, reflect.Array:
		if rv.Kind() == reflect.Slice && rv.IsNil() {
			return nil, true
		}
		out := []byte{'a'}
		for i := 0; i < rv.Len(); i++ {
			e, ok := argBytes(rv.Index(i).Interface(), depth+1)
			if !ok {
				return nil, false
			}
			if e == nil {
				out = append(out, 0)
				continue
			}
			out = append(out, 1)
			out = binary.BigEndian.AppendUint64(out, uint64(len(e)))
			out = append(out, e...)
		}
		return out, true
	}
	if s, ok := v.(fmt.Stringer); ok {
		return append([]byte{'S'}, s.String()...), true
	}
	return nil, false
}

// recordPreds records the reads by condition of one statement: the rows
// each one listed, and its snapshot. It runs once per statement, even when
// an UPDATE returns many rows. A value it cannot parse is skipped: missing
// a read can only hide an anomaly, never invent one.
func (t *Tx) recordPreds(p *rewrite.Plan, stmt, q int, hidden [][]byte, ids []string) {
	var snap string
	if p.Snap > 0 && p.Snap <= len(hidden) && hidden[p.Snap-1] != nil {
		snap = string(hidden[p.Snap-1])
	}
	for i, pr := range p.Preds {
		if pr.Col >= len(hidden) || hidden[pr.Col] == nil {
			continue
		}
		if !t.rl.parse(hidden[pr.Col]) {
			continue
		}
		var pi int32 // 1 + index in Txn.Preds, or 0
		if snap != "" && i < len(ids) && ids[i] != "" {
			t.txn.Preds = append(t.txn.Preds, history.PredRead{Stmt: stmt, Q: q, Table: pr.Table.QualifiedName(), Pred: ids[i], Snap: snap})
			pi = int32(len(t.txn.Preds))
		}
		for ri := 0; ri < t.rl.rows(); ri++ {
			vals := t.rl.row(ri)
			if len(vals) != 1+len(pr.Table.PK) {
				continue
			}
			x, key, ok := t.decode(vals)
			if !ok {
				continue
			}
			if t.txn.Owns(x) {
				// Our own row: not a dependency, but it shows which rows
				// match the condition.
				if pi > 0 {
					own := &t.txn.Preds[pi-1].Own
					*own = append(*own, history.Version{Table: pr.Table.QualifiedName(), Key: key, Xmin: x})
				}
				continue
			}
			if t.full() {
				continue
			}
			t.txn.Reads = append(t.txn.Reads, history.Read{Table: pr.Table.QualifiedName(), Key: key, Xmin: x, Stmt: stmt, Q: q, P: pi})
		}
	}
}

// recordWriteLists records the rows written inside WITH (see
// rewrite.WriteList): a JSON list of [old xmin, old pk..., new xmin, new
// pk...] for each row.
func (t *Tx) recordWriteLists(p *rewrite.Plan, stmt, q int, hidden [][]byte) {
	for _, wl := range p.WriteLists {
		if wl.Col >= len(hidden) || hidden[wl.Col] == nil {
			continue
		}
		if !t.rl.parse(hidden[wl.Col]) {
			continue
		}
		n := 1 + len(wl.Table.PK)
		for ri := 0; ri < t.rl.rows(); ri++ {
			vals := t.rl.row(ri)
			if len(vals) != 2*n {
				continue
			}
			t.addWrite(wl.Table, vals[:n], vals[n:], stmt, q)
		}
	}
}
