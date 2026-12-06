package history

import (
	"encoding/json"
	"strconv"
	"strings"
	"unicode/utf8"
)

// The history attribute is the largest part of every isowatch.txn span, and
// the collector decodes one per transaction, so it has a fast path of its
// own. It handles exactly the JSON that encoding/json writes for payload.
// Anything else (other key names, null, numbers that are not plain
// integers, extra data) falls back to encoding/json, so the result is
// always what encoding/json gives.

// historySize is about how many bytes the JSON of t takes, so the buffer
// is allocated once.
func historySize(t *Txn) int {
	n := 20
	for _, r := range t.Reads {
		n += 48 + len(r.Table) + len(r.Key)
	}
	for _, w := range t.Writes {
		n += 72 + len(w.Table) + len(w.OldKey) + len(w.NewKey)
	}
	for _, q := range t.Statements {
		n += 3 + len(q)
	}
	for _, p := range t.Preds {
		n += 64 + len(p.Table) + len(p.Pred) + len(p.Snap)
		for _, o := range p.Own {
			n += 32 + len(o.Table) + len(o.Key)
		}
	}
	return n
}

// writeHistory writes the JSON for the reads, writes and statements of t.
// The bytes are the same as json.Marshal(payload{...}) gives.
func writeHistory(b *strings.Builder, t *Txn) {
	var num [20]byte
	uint := func(x uint64) { b.Write(strconv.AppendUint(num[:0], x, 10)) }
	b.WriteByte('{')
	sep := ""
	if len(t.Reads) > 0 {
		b.WriteString(`"r":[`)
		for i, r := range t.Reads {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(`{"t":`)
			writeString(b, r.Table)
			b.WriteString(`,"k":`)
			writeString(b, r.Key)
			b.WriteString(`,"x":`)
			uint(uint64(r.Xmin))
			if r.P != 0 {
				b.WriteString(`,"p":`)
				b.Write(strconv.AppendInt(num[:0], int64(r.P), 10))
			}
			b.WriteString(`,"s":`)
			b.Write(strconv.AppendInt(num[:0], int64(r.Stmt), 10))
			b.WriteString(`,"q":`)
			b.Write(strconv.AppendInt(num[:0], int64(r.Q), 10))
			b.WriteByte('}')
		}
		b.WriteByte(']')
		sep = ","
	}
	if len(t.Writes) > 0 {
		b.WriteString(sep)
		b.WriteString(`"w":[`)
		for i, w := range t.Writes {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(`{"t":`)
			writeString(b, w.Table)
			if w.OldKey != "" {
				b.WriteString(`,"ok":`)
				writeString(b, w.OldKey)
			}
			if w.OldXmin != 0 {
				b.WriteString(`,"ox":`)
				uint(uint64(w.OldXmin))
			}
			if w.NewKey != "" {
				b.WriteString(`,"nk":`)
				writeString(b, w.NewKey)
			}
			if w.NewXmin != 0 {
				b.WriteString(`,"nx":`)
				uint(uint64(w.NewXmin))
			}
			b.WriteString(`,"s":`)
			b.Write(strconv.AppendInt(num[:0], int64(w.Stmt), 10))
			b.WriteString(`,"q":`)
			b.Write(strconv.AppendInt(num[:0], int64(w.Q), 10))
			b.WriteByte('}')
		}
		b.WriteByte(']')
		sep = ","
	}
	if len(t.Statements) > 0 {
		b.WriteString(sep)
		b.WriteString(`"q":[`)
		for i, q := range t.Statements {
			if i > 0 {
				b.WriteByte(',')
			}
			writeString(b, q)
		}
		b.WriteByte(']')
		sep = ","
	}
	if len(t.Preds) > 0 {
		b.WriteString(sep)
		b.WriteString(`"p":[`)
		for i, p := range t.Preds {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(`{"s":`)
			b.Write(strconv.AppendInt(num[:0], int64(p.Stmt), 10))
			b.WriteString(`,"q":`)
			b.Write(strconv.AppendInt(num[:0], int64(p.Q), 10))
			b.WriteString(`,"t":`)
			writeString(b, p.Table)
			b.WriteString(`,"h":`)
			writeString(b, p.Pred)
			b.WriteString(`,"n":`)
			writeString(b, p.Snap)
			if len(p.Own) > 0 {
				b.WriteString(`,"o":[`)
				for j, o := range p.Own {
					if j > 0 {
						b.WriteByte(',')
					}
					b.WriteString(`{"t":`)
					writeString(b, o.Table)
					b.WriteString(`,"k":`)
					writeString(b, o.Key)
					b.WriteString(`,"x":`)
					uint(uint64(o.Xmin))
					b.WriteByte('}')
				}
				b.WriteByte(']')
			}
			b.WriteByte('}')
		}
		b.WriteByte(']')
	}
	b.WriteByte('}')
}

// plain reports whether encoding/json writes s between quotes as it is:
// printable ASCII without '"', '\', '<', '>' and '&'.
func plain(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c >= utf8.RuneSelf || c == '"' || c == '\\' || c == '<' || c == '>' || c == '&' {
			return false
		}
	}
	return true
}

func writeString(b *strings.Builder, s string) {
	if plain(s) {
		b.WriteByte('"')
		b.WriteString(s)
		b.WriteByte('"')
		return
	}
	q, _ := json.Marshal(s) // a string always marshals
	b.Write(q)
}

// decodeFast fills the reads, writes, statements and reads by condition
// of t from s. It
// reports false when s is not in the exact form it handles; the caller
// then decodes s with encoding/json. Strings without escapes are slices of
// s, so they cost no copy. A key that appears twice is left to
// encoding/json too, because it reuses the elements of the first array.
func decodeFast(s string, t *Txn) bool {
	d := decoder{s: s}
	var reads []Read
	var writes []Write
	var stmts []string
	var preds []PredRead
	var seen [4]bool
	if !d.eat('{') {
		return false
	}
	if !d.eat('}') {
		for {
			key, ok := d.str()
			if !ok || !d.eat(':') {
				return false
			}
			switch key {
			case "r":
				if seen[0] {
					return false
				}
				seen[0] = true
				reads, ok = d.reads()
			case "w":
				if seen[1] {
					return false
				}
				seen[1] = true
				writes, ok = d.writes()
			case "q":
				if seen[2] {
					return false
				}
				seen[2] = true
				stmts, ok = d.strs()
			case "p":
				if seen[3] {
					return false
				}
				seen[3] = true
				preds, ok = d.preds()
			default:
				return false
			}
			if !ok {
				return false
			}
			if d.eat(',') {
				continue
			}
			if !d.eat('}') {
				return false
			}
			break
		}
	}
	d.space()
	if d.i != len(d.s) {
		return false
	}
	t.Reads, t.Writes, t.Statements, t.Preds = reads, writes, stmts, preds
	return true
}

// next reads what follows a value inside an array or object: ',' (more
// follow, true) or the closing byte (done, false). ok is false on
// anything else.
func (d *decoder) next(closing byte) (more, ok bool) {
	if d.eat(',') {
		return true, true
	}
	return false, d.eat(closing)
}

// exact returns a copy of s with no spare room, so the slice kept with
// the transaction is allocated once and at its exact size. Like
// encoding/json, an empty array gives an empty slice, not nil.
func exact[T any](s []T) []T {
	out := make([]T, len(s))
	copy(out, s)
	return out
}

// reads reads the "r" array.
func (d *decoder) reads() ([]Read, bool) {
	var buf [4]Read
	out := buf[:0]
	if !d.eat('[') {
		return nil, false
	}
	if d.eat(']') {
		return exact(out), true
	}
	for {
		var r Read
		if !d.eat('{') {
			return nil, false
		}
		if !d.eat('}') {
			for {
				k, ok := d.str()
				if !ok || !d.eat(':') {
					return nil, false
				}
				switch k {
				case "t":
					r.Table, ok = d.str()
				case "k":
					r.Key, ok = d.str()
				case "x":
					r.Xmin, ok = d.u32()
				case "s":
					r.Stmt, ok = d.int()
				case "q":
					r.Q, ok = d.int()
				case "p":
					r.P, ok = d.i32()
				default:
					ok = false
				}
				if !ok {
					return nil, false
				}
				more, ok := d.next('}')
				if !ok {
					return nil, false
				}
				if !more {
					break
				}
			}
		}
		out = append(out, r)
		more, ok := d.next(']')
		if !ok {
			return nil, false
		}
		if !more {
			return exact(out), true
		}
	}
}

// writes reads the "w" array.
func (d *decoder) writes() ([]Write, bool) {
	var buf [4]Write
	out := buf[:0]
	if !d.eat('[') {
		return nil, false
	}
	if d.eat(']') {
		return exact(out), true
	}
	for {
		var w Write
		if !d.eat('{') {
			return nil, false
		}
		if !d.eat('}') {
			for {
				k, ok := d.str()
				if !ok || !d.eat(':') {
					return nil, false
				}
				switch k {
				case "t":
					w.Table, ok = d.str()
				case "ok":
					w.OldKey, ok = d.str()
				case "ox":
					w.OldXmin, ok = d.u32()
				case "nk":
					w.NewKey, ok = d.str()
				case "nx":
					w.NewXmin, ok = d.u32()
				case "s":
					w.Stmt, ok = d.int()
				case "q":
					w.Q, ok = d.int()
				default:
					ok = false
				}
				if !ok {
					return nil, false
				}
				more, ok := d.next('}')
				if !ok {
					return nil, false
				}
				if !more {
					break
				}
			}
		}
		out = append(out, w)
		more, ok := d.next(']')
		if !ok {
			return nil, false
		}
		if !more {
			return exact(out), true
		}
	}
}

// preds reads the "p" array.
func (d *decoder) preds() ([]PredRead, bool) {
	var out []PredRead
	if !d.eat('[') {
		return nil, false
	}
	if d.eat(']') {
		return []PredRead{}, true
	}
	for {
		var p PredRead
		if !d.eat('{') {
			return nil, false
		}
		if !d.eat('}') {
			for {
				k, ok := d.str()
				if !ok || !d.eat(':') {
					return nil, false
				}
				switch k {
				case "s":
					p.Stmt, ok = d.int()
				case "q":
					p.Q, ok = d.int()
				case "t":
					p.Table, ok = d.str()
				case "h":
					p.Pred, ok = d.str()
				case "n":
					p.Snap, ok = d.str()
				case "o":
					p.Own, ok = d.versions()
				default:
					ok = false
				}
				if !ok {
					return nil, false
				}
				more, ok := d.next('}')
				if !ok {
					return nil, false
				}
				if !more {
					break
				}
			}
		}
		out = append(out, p)
		more, ok := d.next(']')
		if !ok {
			return nil, false
		}
		if !more {
			return exact(out), true
		}
	}
}

// versions reads an array of versions.
func (d *decoder) versions() ([]Version, bool) {
	var buf [4]Version
	out := buf[:0]
	if !d.eat('[') {
		return nil, false
	}
	if d.eat(']') {
		return exact(out), true
	}
	for {
		var v Version
		if !d.eat('{') {
			return nil, false
		}
		if !d.eat('}') {
			for {
				k, ok := d.str()
				if !ok || !d.eat(':') {
					return nil, false
				}
				switch k {
				case "t":
					v.Table, ok = d.str()
				case "k":
					v.Key, ok = d.str()
				case "x":
					v.Xmin, ok = d.u32()
				default:
					ok = false
				}
				if !ok {
					return nil, false
				}
				more, ok := d.next('}')
				if !ok {
					return nil, false
				}
				if !more {
					break
				}
			}
		}
		out = append(out, v)
		more, ok := d.next(']')
		if !ok {
			return nil, false
		}
		if !more {
			return exact(out), true
		}
	}
}

// strs reads the "q" array of strings.
func (d *decoder) strs() ([]string, bool) {
	var buf [8]string
	out := buf[:0]
	if !d.eat('[') {
		return nil, false
	}
	if d.eat(']') {
		return exact(out), true
	}
	for {
		x, ok := d.str()
		if !ok {
			return nil, false
		}
		out = append(out, x)
		more, ok := d.next(']')
		if !ok {
			return nil, false
		}
		if !more {
			return exact(out), true
		}
	}
}

// decoder reads JSON from s. Every method reports false on anything it
// does not handle.
type decoder struct {
	s string
	i int
}

func (d *decoder) space() {
	for d.i < len(d.s) {
		switch d.s[d.i] {
		case ' ', '\t', '\n', '\r':
			d.i++
		default:
			return
		}
	}
}

func (d *decoder) eat(c byte) bool {
	// EncodeHistory writes no spaces, so check for c first.
	if d.i < len(d.s) && d.s[d.i] == c {
		d.i++
		return true
	}
	d.space()
	if d.i < len(d.s) && d.s[d.i] == c {
		d.i++
		return true
	}
	return false
}

// Masks for looking at 8 bytes at once.
const (
	ones  = 0x0101010101010101
	highs = 0x8080808080808080
)

// plainRun reports whether s has only bytes from 0x20 to 0x7f: no control
// byte and nothing outside ASCII. It looks at 8 bytes at a time: a byte
// below 0x20 turns on its high bit in x - 0x20 per byte (while its own
// high bit is off), and a byte from 0x80 has its high bit on already.
func plainRun(s string) bool {
	i := 0
	for ; i+8 <= len(s); i += 8 {
		x := uint64(s[i]) | uint64(s[i+1])<<8 | uint64(s[i+2])<<16 | uint64(s[i+3])<<24 |
			uint64(s[i+4])<<32 | uint64(s[i+5])<<40 | uint64(s[i+6])<<48 | uint64(s[i+7])<<56
		if (x|((x-0x20*ones)&^x))&highs != 0 {
			return false
		}
	}
	for ; i < len(s); i++ {
		if c := s[i]; c < 0x20 || c >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

// str reads a string. One without escapes, in valid UTF-8, is a slice of
// s; any other is decoded by encoding/json, which also replaces invalid
// UTF-8 the way the slow path would.
func (d *decoder) str() (string, bool) {
	if !d.eat('"') {
		return "", false
	}
	start := d.i
	// Usually the next quote ends the string and there is no backslash
	// before it. strings.IndexByte finds both quickly.
	if q := strings.IndexByte(d.s[start:], '"'); q >= 0 {
		raw := d.s[start : start+q]
		if strings.IndexByte(raw, '\\') < 0 && plainRun(raw) {
			d.i = start + q + 1
			return raw, true
		}
	}
	escaped, wide := false, false
	for d.i < len(d.s) {
		c := d.s[d.i]
		switch {
		case c == '"':
			raw := d.s[start:d.i]
			d.i++
			if escaped || (wide && !utf8.ValidString(raw)) {
				var out string
				if json.Unmarshal([]byte(d.s[start-1:d.i]), &out) != nil {
					return "", false
				}
				return out, true
			}
			return raw, true
		case c == '\\':
			escaped = true
			d.i += 2
		case c < 0x20:
			return "", false
		case c >= utf8.RuneSelf:
			wide = true
			d.i++
		default:
			d.i++
		}
	}
	return "", false
}

// digits reads a plain non-negative integer: no sign, no leading zero, no
// fraction or exponent.
func (d *decoder) digits() (uint64, bool) {
	d.space()
	start := d.i
	var n uint64
	for d.i < len(d.s) && d.s[d.i] >= '0' && d.s[d.i] <= '9' {
		if d.i-start >= 19 {
			return 0, false
		}
		n = n*10 + uint64(d.s[d.i]-'0')
		d.i++
	}
	if d.i == start || (d.s[start] == '0' && d.i-start > 1) {
		return 0, false
	}
	if d.i < len(d.s) {
		switch d.s[d.i] {
		case '.', 'e', 'E':
			return 0, false
		}
	}
	return n, true
}

func (d *decoder) u32() (uint32, bool) {
	n, ok := d.digits()
	if !ok || n > 1<<32-1 {
		return 0, false
	}
	return uint32(n), true
}

func (d *decoder) i32() (int32, bool) {
	n, ok := d.digits()
	if !ok || n > 1<<31-1 {
		return 0, false
	}
	return int32(n), true
}

func (d *decoder) int() (int, bool) {
	n, ok := d.digits()
	if !ok || n > 1<<31-1 {
		return 0, false
	}
	return int(n), true
}
