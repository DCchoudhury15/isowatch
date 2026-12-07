package capture

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"strings"
	"testing"
)

// The fast parser gives what encoding/json gives, for what PostgreSQL
// writes and for odd input.
func TestRowListMatchesJSON(t *testing.T) {
	inputs := []string{
		`[]`, ` [ ] `, `[[]]`,
		`[["5000", "1"], ` + "\n " + `["5001", "2"]]`,
		`[["5000", null], [null, null]]`,
		`[["1", ""]]`,
		`[["1", "a\"b\\c\/d\n\t\r\b\f"]]`,
		`[["1", "\u00e9\u0041"]]`,
		`[["1", "é🙂"]]`,
		`[["1", "a\\"]]`,
		`[[1, "2"]]`, `[["1"`, `["1"]`, `[["1"]] x`, `[["1",]]`, `[["1"] ["2"]]`, `nul`, `[[nul]]`, `[["\x"]]`, ``,
	}
	r := rand.New(rand.NewSource(1))
	for i := 0; i < 300; i++ {
		var rows [][]*string
		for j := r.Intn(4); j > 0; j-- {
			var row []*string
			for k := r.Intn(4); k > 0; k-- {
				if r.Intn(5) == 0 {
					row = append(row, nil)
					continue
				}
				var sb strings.Builder
				for n := r.Intn(6); n > 0; n-- {
					sb.WriteRune([]rune("ab\"\\/\n\t é🙂;|0")[r.Intn(13)])
				}
				s := sb.String()
				row = append(row, &s)
			}
			rows = append(rows, row)
		}
		b, _ := json.Marshal(rows)
		inputs = append(inputs, string(b))
	}
	var l rowList
	for _, in := range inputs {
		var want [][]*string
		wantOK := json.Unmarshal([]byte(in), &want) == nil
		ok := l.parse([]byte(in))
		if ok != wantOK {
			t.Fatalf("%q: ok %v, encoding/json %v", in, ok, wantOK)
		}
		if !ok {
			continue
		}
		got := make([][]*string, l.rows())
		for i := range got {
			got[i] = []*string{}
			for _, v := range l.row(i) {
				if v == nil {
					got[i] = append(got[i], nil)
					continue
				}
				s := string(v)
				got[i] = append(got[i], &s)
			}
		}
		if render(got) != render(want) {
			t.Fatalf("%q:\n got  %s\n want %s", in, render(got), render(want))
		}
	}
}

func render(rows [][]*string) string {
	var sb strings.Builder
	for _, r := range rows {
		sb.WriteString("[")
		for _, v := range r {
			if v == nil {
				sb.WriteString("NULL,")
			} else {
				fmt.Fprintf(&sb, "%q,", *v)
			}
		}
		sb.WriteString("]")
	}
	return sb.String()
}

// pgList is a list of rows like PostgreSQL's json_agg writes it.
func pgList(n int) []byte {
	var sb strings.Builder
	sb.WriteString("[")
	for i := 0; i < n; i++ {
		if i > 0 {
			sb.WriteString(", \n ")
		}
		fmt.Fprintf(&sb, `["%d", "%d"]`, 5000+i, i)
	}
	sb.WriteString("]")
	return []byte(sb.String())
}

// Reading a list of 1,000 rows, as a count over 1,000 rows sends it.
func BenchmarkRowList(b *testing.B) {
	in := pgList(1000)
	b.Run("encoding-json", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			var rows [][]*string
			if err := json.Unmarshal(in, &rows); err != nil {
				b.Fatal(err)
			}
			for _, r := range rows {
				vals := make([][]byte, len(r))
				for j, v := range r {
					if v != nil {
						vals[j] = []byte(*v)
					}
				}
				_ = vals
			}
		}
	})
	b.Run("rowList", func(b *testing.B) {
		b.ReportAllocs()
		var l rowList
		for i := 0; i < b.N; i++ {
			if !l.parse(in) || l.rows() != 1000 {
				b.Fatal("parse")
			}
			for r := 0; r < l.rows(); r++ {
				_ = l.row(r)
			}
		}
	})
}
