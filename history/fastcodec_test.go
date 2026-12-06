package history

import (
	"encoding/json"
	"math/rand"
	"reflect"
	"strings"
	"testing"
)

// randString returns plain text, or text that encoding/json escapes:
// quotes, backslashes, <, >, &, control characters, Unicode, U+2028 and
// invalid UTF-8.
func randString(rng *rand.Rand) string {
	parts := []string{"", "public.accounts", "a1b2c3d4e5f60718", `SELECT "id" FROM "Users" WHERE x < $1 AND y > 2 & 3`,
		"line\nbreak\ttab", `back\slash`, "café ünïcödé 日本", "sep\u2028x", "bad\xffutf8", "nul\x00x", "7712774237395902507"}
	var b strings.Builder
	for i := rng.Intn(3); i >= 0; i-- {
		b.WriteString(parts[rng.Intn(len(parts))])
	}
	return b.String()
}

func randTxn(rng *rand.Rand) *Txn {
	u32 := func() uint32 {
		switch rng.Intn(4) {
		case 0:
			return 0
		case 1:
			return 1<<32 - 1
		}
		return rng.Uint32()
	}
	t := &Txn{}
	for i := rng.Intn(4); i > 0; i-- {
		t.Reads = append(t.Reads, Read{Table: randString(rng), Key: randString(rng), Xmin: u32(), Stmt: rng.Intn(1000), Q: rng.Intn(10), P: int32(rng.Intn(3))})
	}
	for i := rng.Intn(4); i > 0; i-- {
		t.Writes = append(t.Writes, Write{Table: randString(rng), OldKey: randString(rng), OldXmin: u32(),
			NewKey: randString(rng), NewXmin: u32(), Stmt: rng.Intn(1000), Q: rng.Intn(10)})
	}
	for i := rng.Intn(3); i > 0; i-- {
		t.Statements = append(t.Statements, randString(rng))
	}
	for i := rng.Intn(3); i > 0; i-- {
		p := PredRead{Stmt: rng.Intn(1000), Q: rng.Intn(10), Table: randString(rng), Pred: randString(rng), Snap: randString(rng)}
		for j := rng.Intn(3); j > 0; j-- {
			p.Own = append(p.Own, Version{Table: randString(rng), Key: randString(rng), Xmin: u32()})
		}
		t.Preds = append(t.Preds, p)
	}
	return t
}

// same reports whether a decoded transaction holds what payload p holds.
func same(got *Txn, p payload) bool {
	return reflect.DeepEqual(got.Reads, p.Reads) && reflect.DeepEqual(got.Writes, p.Writes) &&
		reflect.DeepEqual(got.Statements, p.Statements) && reflect.DeepEqual(got.Preds, p.Preds)
}

// The fast encoder writes exactly the bytes encoding/json writes, so a
// collector of any version reads them the same way.
func TestEncodeMatchesEncodingJSON(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	for i := 0; i < 5000; i++ {
		x := randTxn(rng)
		want, err := json.Marshal(payload{Reads: x.Reads, Writes: x.Writes, Statements: x.Statements, Preds: x.Preds})
		if err != nil {
			t.Fatal(err)
		}
		got, _ := EncodeHistory(x)
		if got != string(want) {
			t.Fatalf("case %d:\n got  %s\n want %s", i, got, want)
		}
	}
}

// slowDecode is the plain encoding/json way.
func slowDecode(s string) (payload, error) {
	var p payload
	err := json.Unmarshal([]byte(s), &p)
	return p, err
}

func sameAsSlow(t *testing.T, s string) {
	t.Helper()
	var got Txn
	if !decodeFast(s, &got) {
		return // falls back to encoding/json, nothing to compare
	}
	want, err := slowDecode(s)
	if err != nil {
		t.Fatalf("fast path took %q, but encoding/json rejects it: %v", s, err)
	}
	if !same(&got, want) {
		t.Fatalf("fast path differs for %q:\n got  %+v %+v %q %+v\n want %+v %+v %q %+v", s, got.Reads, got.Writes, got.Statements, got.Preds, want.Reads, want.Writes, want.Statements, want.Preds)
	}
}

func TestDecodeMatchesEncodingJSON(t *testing.T) {
	rng := rand.New(rand.NewSource(2))
	fast := 0
	for i := 0; i < 5000; i++ {
		s, _ := EncodeHistory(randTxn(rng))
		sameAsSlow(t, s)
		var x Txn
		if decodeFast(s, &x) {
			fast++
		}
	}
	if fast != 5000 {
		t.Fatalf("everything EncodeHistory writes must take the fast path, %d of 5000 did", fast)
	}
}

// Inputs the fast path must either read exactly like encoding/json, or
// leave to it.
var oddHistories = []string{
	`{}`,
	`{"r":[],"w":[],"q":[]}`,
	` { "r" : [ { "t" : "a" , "k" : "1" , "x" : 5 , "s" : 0 , "q" : 0 } ] } `,
	`{"r":[{"t":"a","k":"1","x":5,"s":0,"q":0}],"r":[{"t":"b","k":"2","x":6,"s":1,"q":1}]}`,
	`{"r":[{"t":"a","k":"1","x":5,"x":7,"s":0,"q":0}]}`,
	`{"r":null}`,
	`{"R":[{"t":"a"}]}`,
	`{"r":[{"T":"a"}]}`,
	`{"r":[{"t":"a","k":"1","x":5.0,"s":0,"q":0}]}`,
	`{"r":[{"t":"a","k":"1","x":1e3,"s":0,"q":0}]}`,
	`{"r":[{"t":"a","k":"1","x":05,"s":0,"q":0}]}`,
	`{"r":[{"t":"a","k":"1","x":4294967296,"s":0,"q":0}]}`,
	`{"r":[{"t":"a","k":"1","x":-1,"s":0,"q":0}]}`,
	`{"r":[{"t":"a","k":"1","x":5,"s":-1,"q":0}]}`,
	`{"q":["a\"b","\u003c\u0026","\ud83d\ude00","\ud800"]}`,
	`{"q":["café"]}`,
	"{\"q\":[\"bad\xff\"]}",
	"{\"q\":[\"ctl\x01\"]}",
	"{\"q\":[\"abcdefgh\x1fij\", \"abcdefghi\x7f\"]}",
	"{\"q\":[\"abcdefghij\xc3\xa9klmnop\"]}",
	`{"q":["abcdefghij\"klmnop", "x\\"]}`,
	`{"q":["abcdefghij\u0041"]}`,
	`{"q":["a"]} x`,
	`{"q":["a"],}`,
	`{"q":["a",]}`,
	`{"q":["a"]`,
	`[]`,
	``,
	`{"p":[]}`,
	`{"p":null}`,
	`{"p":[{}]}`,
	`{"p":[{"s":1,"q":0,"t":"a","h":"x","n":"5:9:6,7","o":[]}]}`,
	`{"p":[{"s":1,"q":0,"t":"a","h":"x","n":"5:9:","o":[{"t":"a","k":"1","x":6}]}],"p":[]}`,
	`{"p":[{"o":null}]}`,
	`{"p":[{"o":[{"t":"a","x":-1}]}]}`,
	`{"p":[{"H":"x"}]}`,
	`{"r":[{"t":"a","k":"1","x":5,"s":0,"q":0,"p":0}]}`,
	`{"r":[{"t":"a","k":"1","x":5,"s":0,"q":0,"p":2}]}`,
	`{"r":[{"t":"a","k":"1","x":5,"s":0,"q":0,"p":-2}]}`,
	`{"r":[{"t":"a","k":"1","x":5,"s":0,"q":0,"p":2147483648}]}`,
}

// plainRun checks 8 bytes at a time. It must agree with a byte by byte
// check for every byte value at every position, including the ends of
// each 8 byte block and the short tail.
func TestPlainRunMatchesByteLoop(t *testing.T) {
	slow := func(s string) bool {
		for i := 0; i < len(s); i++ {
			if s[i] < 0x20 || s[i] >= 0x80 {
				return false
			}
		}
		return true
	}
	for n := 0; n <= 20; n++ {
		base := []byte(strings.Repeat("a", n))
		if plainRun(string(base)) != true {
			t.Fatalf("%q must be plain", base)
		}
		for p := 0; p < n; p++ {
			for b := 0; b < 256; b++ {
				x := append([]byte(nil), base...)
				x[p] = byte(b)
				if got, want := plainRun(string(x)), slow(string(x)); got != want {
					t.Fatalf("len %d, byte %#x at %d: plainRun %v, want %v", n, b, p, got, want)
				}
			}
		}
	}
}

func TestDecodeOddInputs(t *testing.T) {
	for _, s := range oddHistories {
		sameAsSlow(t, s)
		var got Txn
		gotErr := DecodeHistory(s, &got)
		want, wantErr := slowDecode(s)
		if (gotErr == nil) != (wantErr == nil) {
			t.Fatalf("%q: DecodeHistory error %v, encoding/json error %v", s, gotErr, wantErr)
		}
		if gotErr == nil && !same(&got, want) {
			t.Fatalf("%q: DecodeHistory differs from encoding/json", s)
		}
	}
}

func FuzzDecodeHistory(f *testing.F) {
	rng := rand.New(rand.NewSource(3))
	for i := 0; i < 20; i++ {
		s, _ := EncodeHistory(randTxn(rng))
		f.Add(s)
	}
	for _, s := range oddHistories {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) { sameAsSlow(t, s) })
}

func BenchmarkEncodeHistory(b *testing.B) {
	x := benchTxn()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_, _ = EncodeHistory(x)
	}
}

func BenchmarkDecodeHistory(b *testing.B) {
	s, _ := EncodeHistory(benchTxn())
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		var t Txn
		if err := DecodeHistory(s, &t); err != nil {
			b.Fatal(err)
		}
	}
}

// benchTxn reads a balance and updates it, like the demo bank.
func benchTxn() *Txn {
	return &Txn{
		Reads:      []Read{{Table: "public.accounts", Key: "3f2a9c0d1e4b5a67", Xmin: 1234567, Stmt: 0, Q: 0}},
		Writes:     []Write{{Table: "public.accounts", OldKey: "3f2a9c0d1e4b5a67", OldXmin: 1234567, NewKey: "3f2a9c0d1e4b5a67", NewXmin: 1234890, Stmt: 1, Q: 1}},
		Statements: []string{"SELECT balance FROM accounts WHERE id = $1", "UPDATE accounts SET balance = $1 WHERE id = $2"},
	}
}
