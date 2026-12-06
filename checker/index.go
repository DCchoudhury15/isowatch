package checker

import (
	"math"
	"strings"
	"time"
)

// The window can hold millions of transactions, and Go's garbage collector
// scans every pointer in it on each cycle. So the indexes hold no pointers:
// rows, versions, nodes and transactions are numbers, kept in slices and
// in maps whose keys and values are plain numbers. The collector skips
// that memory without looking inside it. The strings of a row are kept
// once, in the row table.

// vid names one row version: the row number in the high 32 bits and the
// xmin in the low 32. Row numbers include the source, so versions from two
// clusters never match, even with the same table, key and xmin.
type vid uint64

func mkvid(row, xmin uint32) vid { return vid(row)<<32 | vid(xmin) }

func (v vid) row() uint32  { return uint32(v >> 32) }
func (v vid) xmin() uint32 { return uint32(v) }

// names gives each source and table name a number. There are few of them,
// so they are never forgotten.
type names struct {
	ids  map[string]uint32
	list []string
}

func (n *names) id(s string) uint32 {
	if i, ok := n.ids[s]; ok {
		return i
	}
	if n.ids == nil {
		n.ids = map[string]uint32{}
	}
	i := uint32(len(n.list))
	s = strings.Clone(s) // kept for good: not a slice of something bigger
	n.ids[s] = i
	n.list = append(n.list, s)
	return i
}

// smallMax is how many entries a listMap keeps before it adds an index.
const smallMax = 8

// listMap is a map kept as two slices, in insertion order. Once it holds
// more than smallMax entries it also keeps a position index, so lookups
// and deletes stay fast on a hot row with thousands of readers. Most sets
// are small, and slices use much less memory than a map. Going through
// the entries is always in slice order, so results do not depend on Go's
// random map order. Keys and values should hold no pointers.
type listMap[K comparable, V any] struct {
	keys []K
	vals []V
	pos  map[K]int32
}

func (m *listMap[K, V]) find(k K) int {
	if m.pos != nil {
		if i, ok := m.pos[k]; ok {
			return int(i)
		}
		return -1
	}
	for i, x := range m.keys {
		if x == k {
			return i
		}
	}
	return -1
}

func (m *listMap[K, V]) has(k K) bool { return m.find(k) >= 0 }

func (m *listMap[K, V]) get(k K) (V, bool) {
	if i := m.find(k); i >= 0 {
		return m.vals[i], true
	}
	var zero V
	return zero, false
}

// ptr returns a pointer to the value of k, or nil. It is valid until the
// next put or del.
func (m *listMap[K, V]) ptr(k K) *V {
	if i := m.find(k); i >= 0 {
		return &m.vals[i]
	}
	return nil
}

func (m *listMap[K, V]) put(k K, v V) {
	if i := m.find(k); i >= 0 {
		m.vals[i] = v
		return
	}
	m.keys = append(m.keys, k)
	m.vals = append(m.vals, v)
	if m.pos != nil {
		m.pos[k] = int32(len(m.keys) - 1)
	} else if len(m.keys) > smallMax {
		m.pos = make(map[K]int32, 2*len(m.keys))
		for i, x := range m.keys {
			m.pos[x] = int32(i)
		}
	}
}

// del removes k. The last entry takes its place.
func (m *listMap[K, V]) del(k K) {
	i := m.find(k)
	if i < 0 {
		return
	}
	last := len(m.keys) - 1
	if m.pos != nil {
		delete(m.pos, k)
		if i != last {
			m.pos[m.keys[last]] = int32(i)
		}
	}
	m.keys[i], m.vals[i] = m.keys[last], m.vals[last]
	var zk K
	var zv V
	m.keys[last], m.vals[last] = zk, zv
	m.keys, m.vals = m.keys[:last], m.vals[:last]
	if m.pos != nil && len(m.keys) <= smallMax/2 {
		m.pos = nil
	}
}

func (m *listMap[K, V]) len() int { return len(m.keys) }

// reset empties m and keeps small slices for reuse.
func (m *listMap[K, V]) reset() {
	if cap(m.keys) > 4*smallMax {
		m.keys, m.vals = nil, nil
	} else {
		clear(m.keys)
		clear(m.vals)
		m.keys, m.vals = m.keys[:0], m.vals[:0]
	}
	m.pos = nil
}

// listSet is a listMap without values.
type listSet[K comparable] struct {
	keys []K
	pos  map[K]int32
}

func (m *listSet[K]) find(k K) int {
	if m.pos != nil {
		if i, ok := m.pos[k]; ok {
			return int(i)
		}
		return -1
	}
	for i, x := range m.keys {
		if x == k {
			return i
		}
	}
	return -1
}

func (m *listSet[K]) has(k K) bool { return m.find(k) >= 0 }

func (m *listSet[K]) put(k K) {
	if m.find(k) >= 0 {
		return
	}
	m.keys = append(m.keys, k)
	if m.pos != nil {
		m.pos[k] = int32(len(m.keys) - 1)
	} else if len(m.keys) > smallMax {
		m.pos = make(map[K]int32, 2*len(m.keys))
		for i, x := range m.keys {
			m.pos[x] = int32(i)
		}
	}
}

// del removes k. The last entry takes its place.
func (m *listSet[K]) del(k K) {
	i := m.find(k)
	if i < 0 {
		return
	}
	last := len(m.keys) - 1
	if m.pos != nil {
		delete(m.pos, k)
		if i != last {
			m.pos[m.keys[last]] = int32(i)
		}
	}
	m.keys[i] = m.keys[last]
	var zk K
	m.keys[last] = zk
	m.keys = m.keys[:last]
	if m.pos != nil && len(m.keys) <= smallMax/2 {
		m.pos = nil
	}
}

func (m *listSet[K]) len() int { return len(m.keys) }

// reset empties m and keeps small slices for reuse.
func (m *listSet[K]) reset() {
	if cap(m.keys) > 4*smallMax {
		m.keys = nil
	} else {
		clear(m.keys)
		m.keys = m.keys[:0]
	}
	m.pos = nil
}

// chunkLen is how many records one block of a slab holds.
const (
	chunkShift = 9
	chunkLen   = 1 << chunkShift
	chunkMask  = chunkLen - 1
)

// slab stores records in blocks of chunkLen that never move. Growing it
// never copies a record, and a pointer to a record stays valid until the
// record is freed. So a record can keep its first few entries in arrays
// of its own, with slices pointing at them: append moves them to the heap
// only when they outgrow the array. Position 0 is never handed out, so
// 0 can mean "none".
type slab[T any] struct {
	chunks []*[chunkLen]T
	n      int32 // positions handed out so far, including 0
	free   []int32
}

func (s *slab[T]) at(i int32) *T { return &s.chunks[i>>chunkShift][i&chunkMask] }

// alloc returns a free position. A reused record is as release left it.
func (s *slab[T]) alloc() int32 {
	if k := len(s.free); k > 0 {
		i := s.free[k-1]
		s.free = s.free[:k-1]
		return i
	}
	if s.n == 0 {
		s.n = 1 // position 0 stays unused
	}
	if int(s.n>>chunkShift) == len(s.chunks) {
		s.chunks = append(s.chunks, new([chunkLen]T))
	}
	i := s.n
	s.n++
	return i
}

func (s *slab[T]) release(i int32) { s.free = append(s.free, i) }

// stamp turns a time into Unix nanoseconds, so heaps and nodes keep a
// plain number instead of a time.Time (which holds a pointer). Times out
// of range, like the zero time, become the smallest or largest number, so
// they still sort the same way.
func stamp(t time.Time) int64 {
	if t.Before(minStamp) {
		return math.MinInt64
	}
	if t.After(maxStamp) {
		return math.MaxInt64
	}
	return t.UnixNano()
}

var (
	minStamp = time.Unix(0, math.MinInt64)
	maxStamp = time.Unix(0, math.MaxInt64)
)

// timed is a value with a time.
type timed[T any] struct {
	at int64
	v  T
}

// timeHeap gives back values oldest first. Commits arrive almost in time
// order, so a push usually costs one comparison.
type timeHeap[T any] []timed[T]

func (h *timeHeap[T]) push(at time.Time, v T) {
	*h = append(*h, timed[T]{at: stamp(at), v: v})
	s := *h
	i := len(s) - 1
	for i > 0 {
		p := (i - 1) / 2
		if s[i].at >= s[p].at {
			break
		}
		s[i], s[p] = s[p], s[i]
		i = p
	}
}

// oldest returns the time of the oldest value, and false when h is empty.
func (h timeHeap[T]) oldest() (int64, bool) {
	if len(h) == 0 {
		return 0, false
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
		if l < len(s) && s[l].at < s[m].at {
			m = l
		}
		if r < len(s) && s[r].at < s[m].at {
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
