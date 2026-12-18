package proxy

import (
	"bytes"
	"encoding/binary"
	"testing"
)

// bindMsg builds a Bind body: portal, statement, parameter format codes,
// values (nil for NULL) and result format codes.
func bindBody(portal, stmt string, codes []uint16, values [][]byte, results []uint16) []byte {
	b := append([]byte(portal), 0)
	b = append(append(b, stmt...), 0)
	b = binary.BigEndian.AppendUint16(b, uint16(len(codes)))
	for _, c := range codes {
		b = binary.BigEndian.AppendUint16(b, c)
	}
	b = binary.BigEndian.AppendUint16(b, uint16(len(values)))
	for _, v := range values {
		if v == nil {
			b = binary.BigEndian.AppendUint32(b, 0xFFFFFFFF)
			continue
		}
		b = binary.BigEndian.AppendUint32(b, uint32(len(v)))
		b = append(b, v...)
	}
	b = binary.BigEndian.AppendUint16(b, uint16(len(results)))
	for _, r := range results {
		b = binary.BigEndian.AppendUint16(b, r)
	}
	return b
}

// The Bind an INSERT with checks is sent with: the hidden statement, the
// client's values then the extra ones, one format code per value unless
// all are text, and text result codes for the hidden columns.
func TestBindWith(t *testing.T) {
	bin := []byte{0, 0, 0, 5}
	for _, tc := range []struct {
		name  string
		in    []byte
		extra [][]byte
		want  []byte
	}{
		{"all text", bindBody("", "s1", nil, [][]byte{[]byte("1"), nil}, nil),
			[][]byte{append([]byte{0}, "5"...), nil},
			bindBody("", checkStmt, nil, [][]byte{[]byte("1"), nil, []byte("5"), nil}, nil)},
		{"one binary code", bindBody("p", "s1", []uint16{1}, [][]byte{bin}, []uint16{1}),
			[][]byte{append([]byte{0}, "x"...)},
			bindBody("p", checkStmt, []uint16{1, 0}, [][]byte{bin, []byte("x")}, []uint16{1})},
		{"binary extra", bindBody("", "s1", []uint16{0, 0}, [][]byte{[]byte("a"), []byte("b")}, nil),
			[][]byte{append([]byte{1}, bin...)},
			bindBody("", checkStmt, []uint16{0, 0, 1}, [][]byte{[]byte("a"), []byte("b"), bin}, nil)},
		{"result codes per column", bindBody("", "s1", nil, [][]byte{[]byte("1")}, []uint16{1, 0}),
			nil,
			bindBody("", checkStmt, nil, [][]byte{[]byte("1")}, []uint16{1, 0, 0, 0, 0})},
	} {
		got, ok := bindWith(tc.in, checkStmt, tc.extra, 3)
		if !ok || !bytes.Equal(got, tc.want) {
			t.Errorf("%s:\n got  %v %v\n want %v", tc.name, got, ok, tc.want)
		}
		// The values read back as the client's, then the extra ones.
		vals, ok := bindParams(got)
		orig, _ := bindParams(tc.in)
		if !ok || len(vals) != len(orig)+len(tc.extra) {
			t.Errorf("%s: read back %v", tc.name, vals)
			continue
		}
		for i, v := range tc.extra {
			if !bytes.Equal(vals[len(orig)+i], v) {
				t.Errorf("%s: extra %d is %v, want %v", tc.name, i, vals[len(orig)+i], v)
			}
		}
	}
	for _, bad := range [][]byte{nil, []byte("p\x00"), bindBody("", "s", []uint16{0, 0}, [][]byte{[]byte("1")}, nil)} {
		if _, ok := bindWith(bad, checkStmt, nil, 1); ok {
			t.Errorf("%v: read", bad)
		}
	}
}
