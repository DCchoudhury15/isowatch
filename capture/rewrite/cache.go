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

	// Shapes of statements with constants (see shape.go), kept the same
	// way.
	shapes, oldShapes map[string]*shapeEntry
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
	p, ok := c.lookup(sql)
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

// Plan returns the plan for sql. On a miss it calls plan, which must plan
// any SQL string the same way: Plan also calls it with the shape of sql,
// the SQL with its constants replaced by placeholders. Statements that
// differ only in their constants then share one plan of their shape, from
// the second time the shape is seen (see shape.go).
func (c *Cache) Plan(sql string, plan func(string) *Plan) *Plan {
	c.mu.Lock()
	p, ok := c.lookup(sql)
	c.mu.Unlock()
	if ok {
		return p
	}
	p = c.planShape(sql, plan)
	c.mu.Lock()
	c.put(sql, p)
	c.mu.Unlock()
	return p
}

func (c *Cache) planShape(sql string, plan func(string) *Plan) *Plan {
	if len(sql) > maxShapeSQL {
		return plan(sql)
	}
	sc, ok := scanConsts(sql)
	if !ok {
		return plan(sql)
	}
	c.mu.Lock()
	e := c.shapes[sc.shape]
	if e == nil {
		if e = c.oldShapes[sc.shape]; e != nil {
			delete(c.oldShapes, sc.shape)
			c.putShape(sc.shape, e)
		}
	}
	c.mu.Unlock()
	switch {
	case e == nil:
		p := plan(sql)
		c.mu.Lock()
		c.putShape(sc.shape, &shapeEntry{first: sql, firstPlan: p})
		c.mu.Unlock()
		return p
	case e.shared == nil:
		e = &shapeEntry{shared: share(sc, plan, e.first, e.firstPlan)}
		c.mu.Lock()
		c.putShape(sc.shape, e)
		c.mu.Unlock()
	}
	if !e.shared.ok {
		return plan(sql)
	}
	return e.shared.instance(sql, sc)
}

func (c *Cache) lookup(sql string) (*Plan, bool) {
	p, ok := c.cur[sql]
	if !ok {
		if p, ok = c.old[sql]; ok {
			delete(c.old, sql)
			c.put(sql, p)
		}
	}
	return p, ok
}

func (c *Cache) putShape(shape string, e *shapeEntry) {
	if c.shapes == nil || len(c.shapes) >= c.size {
		c.oldShapes = c.shapes
		c.shapes = map[string]*shapeEntry{}
	}
	c.shapes[shape] = e
}

func (c *Cache) put(sql string, p *Plan) {
	if len(c.cur) >= c.size {
		c.old = c.cur
		c.cur = map[string]*Plan{}
	}
	c.cur[sql] = p
}
