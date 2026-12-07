package capture

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/DCchoudhury15/isowatch/history"
)

// oldKey is how keys were made before keyOf: the same hashes must come
// out, so histories from older apps still match.
func oldKey(mode KeyMode, vals []string) string {
	if mode == RawKeys {
		return strings.Join(vals, "|")
	}
	h := sha256.New()
	for _, v := range vals {
		fmt.Fprintf(h, "%d:%s;", len(v), v)
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

func TestKeysAreUnchanged(t *testing.T) {
	inputs := [][]string{{"1"}, {"42", "7"}, {""}, {"a;", "b"}, {"a", ";b"}, {"ann@example.com"}, {strings.Repeat("x", 300)}, {"é", "🙂", "a|b"}}
	for _, mode := range []KeyMode{HashKeys, RawKeys} {
		m := &Monitor{cfg: Config{KeyMode: mode}}
		for _, in := range inputs {
			b := make([][]byte, len(in))
			for i, v := range in {
				b[i] = []byte(v)
			}
			if got, want := m.keyOf(b, keyInput(nil, b)), oldKey(mode, in); got != want {
				t.Fatalf("mode %d %q: %s, want %s", mode, in, got, want)
			}
			// decode, with its one-key cache, gives the same.
			tx := &Tx{m: m}
			vals := [][]byte{[]byte("77")}
			for _, v := range in {
				vals = append(vals, []byte(v))
			}
			for i := 0; i < 2; i++ {
				if x, k, ok := tx.decode(vals); !ok || x != 77 || k != oldKey(mode, in) {
					t.Fatalf("decode %q: %d %s %v", in, x, k, ok)
				}
			}
		}
	}
	// The cache must not mix up keys whose values only differ in where
	// they are split.
	m := &Monitor{cfg: Config{KeyMode: HashKeys}}
	tx := &Tx{m: m}
	_, k1, _ := tx.decode([][]byte{[]byte("1"), []byte("a;"), []byte("b")})
	_, k2, _ := tx.decode([][]byte{[]byte("1"), []byte("a"), []byte(";b")})
	if k1 == k2 {
		t.Fatal("different keys gave the same hash")
	}
}

func TestParseXminLikeParseUint(t *testing.T) {
	for _, s := range []string{"0", "1", "4294967295", "4294967296", "18446744073709551616", "", "-1", "+1", "1_0", "12a", " 1", "0001", "99999999999"} {
		want, err := strconv.ParseUint(s, 10, 32)
		got, ok := parseXmin([]byte(s))
		if ok != (err == nil) || (ok && uint64(got) != want) {
			t.Fatalf("%q: got %d %v, ParseUint %d %v", s, got, ok, want, err)
		}
	}
}

// Statement indexes stay right past the first few statements, when the
// lookup moves from a list to a map.
func TestQueryIndexManyStatements(t *testing.T) {
	tx := &Tx{m: &Monitor{}, txn: history.Txn{}}
	for round := 0; round < 2; round++ {
		for i := 0; i < 20; i++ {
			sql := fmt.Sprintf("SELECT %d", i)
			if q := tx.queryIndex(sql, sql); q != i {
				t.Fatalf("round %d: %s got index %d", round, sql, q)
			}
		}
	}
	if len(tx.txn.Statements) != 20 || tx.txn.Statements[19] != "SELECT 19" {
		t.Fatalf("statements %v", tx.txn.Statements)
	}
}
