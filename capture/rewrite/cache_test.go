package rewrite

import (
	"fmt"
	"testing"
)

// An app runs a few statements all the time, and also SQL that is never
// repeated. The statements it keeps running must stay planned.
func TestCacheKeepsHotStatements(t *testing.T) {
	c := NewCache(100)
	made := map[string]int{}
	get := func(sql string) {
		c.Get(sql, func() *Plan { made[sql]++; return &Plan{SQL: sql} })
	}
	for i := 0; i < 10_000; i++ {
		get(fmt.Sprint("SELECT ", i)) // never repeated
		if i%50 == 0 {
			get("SELECT balance FROM accounts WHERE id = $1")
		}
	}
	if n := made["SELECT balance FROM accounts WHERE id = $1"]; n != 1 {
		t.Fatalf("the hot statement was planned %d times, want 1", n)
	}
	if n := len(c.cur) + len(c.old); n > 200 {
		t.Fatalf("the cache holds %d plans, want at most 200", n)
	}
}

func TestCacheReturnsTheSamePlan(t *testing.T) {
	c := NewCache(2)
	a := c.Get("a", func() *Plan { return &Plan{SQL: "a"} })
	c.Get("b", func() *Plan { return &Plan{SQL: "b"} })
	c.Get("c", func() *Plan { return &Plan{SQL: "c"} }) // a and b move to old
	if got := c.Get("a", func() *Plan { t.Fatal("a must still be cached"); return nil }); got != a {
		t.Fatal("want the cached plan for a")
	}
}
