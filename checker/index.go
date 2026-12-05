package checker

import (
	"time"

	"github.com/DCchoudhury15/isowatch/history"
)

// verKey names one row version on one cluster. It is the key of every
// index. Its strings are the ones in the transaction, so making a key
// allocates nothing. The source is part of it, so versions from two
// PostgreSQL clusters never match, even with the same table, key and xmin.
type verKey struct {
	src, table, key string
	xmin            uint32
}

func vkey(src string, v history.Version) verKey {
	return verKey{src: src, table: v.Table, key: v.Key, xmin: v.Xmin}
}

func (k verKey) version() history.Version {
	return history.Version{Table: k.table, Key: k.key, Xmin: k.xmin}
}

// rowID names one row on one cluster: a verKey without the xmin.
type rowID struct {
	src, table, key string
}

func (k verKey) row() rowID { return rowID{k.src, k.table, k.key} }

// smallMax is how many entries a smallMap keeps in its slices before it
// moves them into a map.
const smallMax = 8

// smallMap is a map that stays two short slices while it is small. Most row
// versions have one or two readers and most rows a few writes, and slices
// use much less memory than a map. A hot row with thousands of readers or
// writes gets a real map, so adding and removing stay fast.
type smallMap[K comparable, V any] struct {
	keys []K
	vals []V
	m    map[K]V
}

func (s *smallMap[K, V]) get(k K) (V, bool) {
	if s.m != nil {
		v, ok := s.m[k]
		return v, ok
	}
	for i, x := range s.keys {
		if x == k {
			return s.vals[i], true
		}
	}
	var zero V
	return zero, false
}

func (s *smallMap[K, V]) put(k K, v V) {
	if s.m != nil {
		s.m[k] = v
		return
	}
	for i, x := range s.keys {
		if x == k {
			s.vals[i] = v
			return
		}
	}
	if len(s.keys) < smallMax {
		s.keys = append(s.keys, k)
		s.vals = append(s.vals, v)
		return
	}
	s.m = make(map[K]V, 2*smallMax)
	for i, x := range s.keys {
		s.m[x] = s.vals[i]
	}
	s.m[k] = v
	s.keys, s.vals = nil, nil
}

func (s *smallMap[K, V]) del(k K) {
	if s.m != nil {
		delete(s.m, k)
		return
	}
	for i, x := range s.keys {
		if x == k {
			last := len(s.keys) - 1
			s.keys[i], s.vals[i] = s.keys[last], s.vals[last]
			var zk K
			var zv V
			s.keys[last], s.vals[last] = zk, zv
			s.keys, s.vals = s.keys[:last], s.vals[:last]
			return
		}
	}
}

// keyList returns the keys, so s may be changed while going through them.
func (s *smallMap[K, V]) keyList() []K {
	if s.m == nil {
		return append([]K(nil), s.keys...)
	}
	out := make([]K, 0, len(s.m))
	for k := range s.m {
		out = append(out, k)
	}
	return out
}

func (s *smallMap[K, V]) len() int {
	if s.m != nil {
		return len(s.m)
	}
	return len(s.keys)
}

// each calls f for every entry, in no particular order. f must not change s.
func (s *smallMap[K, V]) each(f func(K, V)) {
	if s.m != nil {
		for k, v := range s.m {
			f(k, v)
		}
		return
	}
	for i, k := range s.keys {
		f(k, s.vals[i])
	}
}

// timed is a value with a time.
type timed[T any] struct {
	at time.Time
	v  T
}

// timeHeap gives back values oldest first. Commits arrive almost in time
// order, so a push usually costs one comparison.
type timeHeap[T any] []timed[T]

func (h *timeHeap[T]) push(at time.Time, v T) {
	*h = append(*h, timed[T]{at: at, v: v})
	s := *h
	i := len(s) - 1
	for i > 0 {
		p := (i - 1) / 2
		if !s[i].at.Before(s[p].at) {
			break
		}
		s[i], s[p] = s[p], s[i]
		i = p
	}
}

// oldest returns the time of the oldest value, and false when h is empty.
func (h timeHeap[T]) oldest() (time.Time, bool) {
	if len(h) == 0 {
		return time.Time{}, false
	}
	return h[0].at, true
}

func (h *timeHeap[T]) pop() timed[T] {
	s := *h
	top := s[0]
	last := len(s) - 1
	s[0] = s[last]
	s[last] = timed[T]{}
	s = s[:last]
	i := 0
	for {
		l, r, m := 2*i+1, 2*i+2, i
		if l < len(s) && s[l].at.Before(s[m].at) {
			m = l
		}
		if r < len(s) && s[r].at.Before(s[m].at) {
			m = r
		}
		if m == i {
			break
		}
		s[i], s[m] = s[m], s[i]
		i = m
	}
	*h = s
	return top
}
