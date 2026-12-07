package capture

import (
	"encoding/json"
)

// rowList is a parsed list of rows, as json_agg(json_build_array(...::text))
// writes it: [["5000", "1"], ["5001", null], ...]. The values point into
// the input, or into its own buffer for values with escapes, so a rowList
// is only valid until the next parse.
type rowList struct {
	vals [][]byte // all values, row after row; nil for NULL
	ends []int    // where each row ends in vals
	buf  []byte   // unescaped values
}

// parse reads b. It handles the format PostgreSQL writes, and falls back
// to encoding/json for anything it does not expect. It reports false when
// b is not a list of lists of strings and nulls.
func (l *rowList) parse(b []byte) bool {
	l.vals, l.ends, l.buf = l.vals[:0], l.ends[:0], l.buf[:0]
	if l.fast(b) {
		return true
	}
	l.vals, l.ends, l.buf = l.vals[:0], l.ends[:0], l.buf[:0]
	var rows [][]*string
	if err := json.Unmarshal(b, &rows); err != nil {
		return false
	}
	for _, r := range rows {
		for _, v := range r {
			if v == nil {
				l.vals = append(l.vals, nil)
				continue
			}
			l.vals = append(l.vals, append([]byte{}, *v...))
		}
		l.ends = append(l.ends, len(l.vals))
	}
	return true
}

// rows returns the number of rows.
func (l *rowList) rows() int { return len(l.ends) }

// row returns the values of row i; a NULL value is nil.
func (l *rowList) row(i int) [][]byte {
	start := 0
	if i > 0 {
		start = l.ends[i-1]
	}
	return l.vals[start:l.ends[i]]
}

// fast parses the usual case: no escapes other than \" \\ \/ \b \f \n \r
// \t, and no numbers or objects.
func (l *rowList) fast(b []byte) bool {
	i := skipSpace(b, 0)
	if i >= len(b) || b[i] != '[' {
		return false
	}
	i = skipSpace(b, i+1)
	if i < len(b) && b[i] == ']' {
		return skipSpace(b, i+1) == len(b)
	}
	// Values with escapes go to buf; buf may move while it grows, so their
	// positions are kept and the slices are made at the end.
	type esc struct{ at, start, end int }
	var escaped []esc
	for {
		if i >= len(b) || b[i] != '[' {
			return false
		}
		i = skipSpace(b, i+1)
		if i < len(b) && b[i] == ']' {
			i++
		} else {
			for {
				switch {
				case i < len(b) && b[i] == '"':
					start := i + 1
					j := start
					plain := true
					for j < len(b) && b[j] != '"' {
						if b[j] == '\\' {
							plain = false
							break
						}
						j++
					}
					if plain {
						if j >= len(b) {
							return false
						}
						l.vals = append(l.vals, b[start:j])
						i = j + 1
						break
					}
					// Copy with escapes undone.
					bs := len(l.buf)
					l.buf = append(l.buf, b[start:j]...)
					for j < len(b) && b[j] != '"' {
						if b[j] != '\\' {
							l.buf = append(l.buf, b[j])
							j++
							continue
						}
						if j+1 >= len(b) {
							return false
						}
						switch b[j+1] {
						case '"', '\\', '/':
							l.buf = append(l.buf, b[j+1])
						case 'b':
							l.buf = append(l.buf, '\b')
						case 'f':
							l.buf = append(l.buf, '\f')
						case 'n':
							l.buf = append(l.buf, '\n')
						case 'r':
							l.buf = append(l.buf, '\r')
						case 't':
							l.buf = append(l.buf, '\t')
						default:
							return false // \u: leave it to encoding/json
						}
						j += 2
					}
					if j >= len(b) {
						return false
					}
					escaped = append(escaped, esc{len(l.vals), bs, len(l.buf)})
					l.vals = append(l.vals, nil)
					i = j + 1
				case i+4 <= len(b) && string(b[i:i+4]) == "null":
					l.vals = append(l.vals, nil)
					i += 4
				default:
					return false
				}
				i = skipSpace(b, i)
				if i < len(b) && b[i] == ',' {
					i = skipSpace(b, i+1)
					continue
				}
				if i < len(b) && b[i] == ']' {
					i++
					break
				}
				return false
			}
		}
		l.ends = append(l.ends, len(l.vals))
		i = skipSpace(b, i)
		if i < len(b) && b[i] == ',' {
			i = skipSpace(b, i+1)
			continue
		}
		if i < len(b) && b[i] == ']' {
			if skipSpace(b, i+1) != len(b) {
				return false
			}
			break
		}
		return false
	}
	for _, e := range escaped {
		l.vals[e.at] = l.buf[e.start:e.end:e.end] // never empty: it had an escape
	}
	return true
}

func skipSpace(b []byte, i int) int {
	for i < len(b) && (b[i] == ' ' || b[i] == '\n' || b[i] == '\t' || b[i] == '\r') {
		i++
	}
	return i
}
