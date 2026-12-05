package rewrite

import "sync"

// Cache keeps plans by SQL text, so a statement is parsed once and not on
// every run. It holds at most about 2*size plans, in two generations. When
// the current one is full it becomes the old one and a new one starts; a
// plan found in the old generation moves back to the current one. So the
// statements an app keeps running stay planned, while SQL that is never
// repeated (for example with values written into the text) only passes
// through.
type Cache struct {
	mu       sync.Mutex
	size     int
	cur, old map[string]*Plan
}

// NewCache returns a Cache that keeps about size to 2*size plans.
func NewCache(size int) *Cache {
	if size < 1 {
		size = 1
	}
	return &Cache{size: size, cur: make(map[string]*Plan, size)}
}

// Get returns the plan for sql, calling make on a miss.
func (c *Cache) Get(sql string, make func() *Plan) *Plan {
	c.mu.Lock()
	p, ok := c.cur[sql]
	if !ok {
		if p, ok = c.old[sql]; ok {
			delete(c.old, sql)
			c.put(sql, p)
		}
	}
	c.mu.Unlock()
	if ok {
		return p
	}
	p = make()
	c.mu.Lock()
	c.put(sql, p)
	c.mu.Unlock()
	return p
}

func (c *Cache) put(sql string, p *Plan) {
	if len(c.cur) >= c.size {
		c.old = c.cur
		c.cur = map[string]*Plan{}
	}
	c.cur[sql] = p
}
