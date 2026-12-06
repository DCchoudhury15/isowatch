package capture

import (
	"database/sql/driver"
	"testing"
	"time"

	"github.com/DCchoudhury15/isowatch/capture/rewrite"
)

type valuer struct{ v any }

func (v valuer) Value() (driver.Value, error) { return v.v, nil }

type noValue struct{ a int }

func TestArgBytes(t *testing.T) {
	one := int64(1)
	str := "1"
	same := [][2]any{
		{1, int64(1)},
		{int32(7), uint8(7)},
		{&one, int64(1)},
		{valuer{"x"}, "x"},
		{valuer{nil}, nil},
		{(*int64)(nil), nil},
		{time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC), time.Date(2026, 1, 1, 13, 0, 0, 0, time.FixedZone("x", 3600))},
		{[]int{1, 2}, []int64{1, 2}},
		{[]byte(nil), nil},
	}
	for _, p := range same {
		a, okA := argBytes(p[0], 0)
		b, okB := argBytes(p[1], 0)
		if !okA || !okB || string(a) != string(b) || (a == nil) != (b == nil) {
			t.Errorf("%#v and %#v should encode the same: %q %v, %q %v", p[0], p[1], a, okA, b, okB)
		}
	}
	differ := [][2]any{
		{1, "1"},
		{&str, 1},
		{"", nil},
		{[]byte{}, nil},
		{[]byte("a"), "a"},
		{true, "B1"},
		{1.5, "1.5"},
		{[]string{"a", "b"}, []string{"ab"}},
		{[]string{"a", ""}, []any{"a", nil}},
	}
	for _, p := range differ {
		a, _ := argBytes(p[0], 0)
		b, _ := argBytes(p[1], 0)
		if string(a) == string(b) && (a == nil) == (b == nil) {
			t.Errorf("%#v and %#v must not encode the same: %q", p[0], p[1], a)
		}
	}
	if _, ok := argBytes(noValue{1}, 0); ok {
		t.Error("a struct without a Value method cannot be encoded for sure")
	}
}

func TestPredIDs(t *testing.T) {
	p := &rewrite.Plan{Snap: 3, Preds: []rewrite.Pred{
		{Text: "SELECT 1 FROM t WHERE a = $1", Params: []int{2}},
		{Text: ""},
		{Text: "SELECT 1 FROM t"},
	}}
	args := func(vals ...[]byte) func(int) ([]byte, bool) {
		return func(n int) ([]byte, bool) {
			if n < 1 || n > len(vals) {
				return nil, false
			}
			return vals[n-1], true
		}
	}
	a := predIDs(p, args([]byte("x"), []byte("5")))
	b := predIDs(p, args([]byte("y"), []byte("5")))
	c := predIDs(p, args([]byte("x"), []byte("6")))
	d := predIDs(p, args([]byte("x"), nil))
	e := predIDs(p, args([]byte("x"), []byte{}))
	if a[0] == "" || a[0] != b[0] {
		t.Fatalf("only $2 is used, so $1 must not matter: %v %v", a, b)
	}
	if a[0] == c[0] || d[0] == e[0] || d[0] == "" {
		t.Fatalf("different values must give different ids: %v %v %v %v", a, c, d, e)
	}
	if a[1] != "" || a[2] == "" || a[2] != c[2] {
		t.Fatalf("no text gives no id; no parameters gives one id: %v %v", a, c)
	}
	if u := predIDs(p, noArgs); u[0] != "" || u[2] == "" {
		t.Fatalf("unknown values give no id: %v", u)
	}
	if predIDs(&rewrite.Plan{Preds: p.Preds}, noArgs) != nil {
		t.Fatal("no snapshot column, no ids")
	}
}
