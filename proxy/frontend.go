package proxy

import (
	"encoding/binary"

	"github.com/DCchoudhury15/isowatch/capture"
	"github.com/DCchoudhury15/isowatch/capture/rewrite"
)

// fromClient handles one client message. It queues what the server will
// answer before it forwards the message, so the reply never arrives before
// its entry.
func (c *conn) fromClient(typ byte, body []byte) error {
	switch typ {
	case 'Q':
		return c.query(body)
	case 'P':
		return c.parse(body)
	case 'B':
		return c.bind(body)
	case 'D':
		return c.describe(body)
	case 'E':
		return c.execute(body)
	case 'C':
		return c.closeMsg(body)
	case 'S', 'F':
		c.q.push(&entry{typ: typ})
	}
	return writeMsg(c.sw, typ, body)
}

// prepare plans one SQL string. Comments are removed before planning, so
// statements that differ only in their sqlcommenter tags share one plan.
func (c *conn) prepare(sql string) *stmtInfo {
	return c.prepareWith(sql, c.otherPath())
}

// otherPath reports whether the connection's search_path is not the
// Monitor's, or may be about to change. A name without a schema can then
// mean another table, so only names with one are tracked.
func (c *conn) otherPath() bool {
	return c.pathPending.Load() > 0 || c.pathOther.Load()
}

func (c *conn) prepareWith(sql string, otherPath bool) *stmtInfo {
	stripped, comments := splitComments(sql)
	mon := c.p.cfg.Monitor
	info := &stmtInfo{
		plan:      mon.Plan(stripped),
		meta:      parseMeta(comments),
		original:  stripped,
		comments:  comments,
		sql:       sql,
		otherPath: otherPath,
	}
	info.ctl = c.p.classifyCached(stripped, info.plan.Reason == "multiple statements")
	if otherPath && info.tracked() {
		info.plan = mon.PlanQualified(stripped)
	}
	return info
}

// sendSQL is the SQL to send for a statement: the rewritten SQL with the
// comments put back, or the original SQL unchanged.
func (i *stmtInfo) sendSQL(original string) string {
	if !i.tracked() {
		return original
	}
	return withComments(i.plan.SQL, i.comments)
}

func (c *conn) query(body []byte) error {
	sql, _, err := cstring(body)
	if err != nil {
		// PostgreSQL rejects it and ends the connection.
		c.q.push(&entry{typ: 'Q', portal: &portal{}})
		return writeMsg(c.sw, 'Q', body)
	}
	info := c.prepare(sql)
	pt := &portal{info: info}
	if info.tracked() && info.plan.Insert {
		if cp, from, _ := c.checksFor(info, 0, true); cp != info.plan {
			info = info.withPlan(cp)
			pt.info, pt.checks = info, from
		}
	}
	e := &entry{typ: 'Q', info: info, portal: pt}
	c.sideEffects(e, info)
	c.q.push(e)
	c.noteSent(info, pt, nil)
	if !info.tracked() {
		return writeMsg(c.sw, 'Q', body)
	}
	out := make([]byte, 0, len(info.plan.SQL)+64)
	out = append(out, info.sendSQL(sql)...)
	out = append(out, 0)
	return writeMsg(c.sw, 'Q', out)
}

// endsBlock reports whether a statement ends a transaction, or a part of one.
func (i *stmtInfo) endsBlock() bool {
	switch i.ctl.kind {
	case ctlCommit, ctlRollback, ctlPrepare:
		return true
	}
	return i.plan.Kind == rewrite.RollbackTo
}

// sideEffects applies what a statement does to prepared statements and
// search_path, as it is sent. Changes are undone if it fails.
func (c *conn) sideEffects(e *entry, info *stmtInfo) {
	if info == nil {
		return
	}
	// The end of a transaction, or a rollback to a savepoint, undoes a SET.
	if info.ctl.searchPath || (c.pathSeen.Load() && info.endsBlock()) {
		c.pathPending.Add(1)
		e.pathChange = true
	}
	if !info.ctl.deallocAll && len(info.ctl.dealloc) == 0 {
		return
	}
	c.stmtMu.Lock()
	defer c.stmtMu.Unlock()
	e.restore = map[string]*stmtInfo{}
	if info.ctl.deallocAll {
		for k, v := range c.stmts {
			e.restore[k] = v
		}
		c.stmts = map[string]*stmtInfo{}
		c.portals = map[string]*portal{}
		return
	}
	for _, name := range info.ctl.dealloc {
		if v, ok := c.stmts[name]; ok {
			e.restore[name] = v
			delete(c.stmts, name)
		}
	}
}

func (c *conn) parse(body []byte) error {
	name, rest, err := cstring(body)
	if err != nil {
		c.q.push(&entry{typ: 'P'})
		return writeMsg(c.sw, 'P', body)
	}
	sql, params, err := cstring(rest)
	if err != nil {
		c.q.push(&entry{typ: 'P'})
		return writeMsg(c.sw, 'P', body)
	}
	info := c.prepare(sql)
	info.params = append([]byte(nil), params...)
	c.stmtMu.Lock()
	prev := c.stmts[name]
	c.stmts[name] = info
	c.stmtMu.Unlock()
	c.q.push(&entry{typ: 'P', name: name, info: info, prev: prev})
	if !info.tracked() {
		return writeMsg(c.sw, 'P', body)
	}
	return writeMsg(c.sw, 'P', parseBody(name, info.sendSQL(sql), params))
}

func parseBody(name, sql string, params []byte) []byte {
	out := make([]byte, 0, len(name)+len(sql)+len(params)+2)
	out = append(out, name...)
	out = append(out, 0)
	out = append(out, sql...)
	out = append(out, 0)
	return append(out, params...)
}

// stmt returns the prepared statement a Bind or Describe names. PostgreSQL
// parses a prepared statement again when search_path changed, so its names
// may now mean other tables, and the hidden columns could break it. So
// after a change from the Monitor's search_path to another one, or back,
// the statement is planned again first.
func (c *conn) stmt(name string) (*stmtInfo, error) {
	c.stmtMu.Lock()
	old := c.stmts[name]
	gone := old != nil && old.gone
	c.stmtMu.Unlock()
	other := c.otherPath()
	if old == nil || old.params == nil || (old.otherPath == other && !gone) {
		return old, nil
	}
	info := c.prepareWith(old.sql, other)
	info.params = old.params
	if !gone && info.plan.SQL == old.plan.SQL && info.plan.Kind == old.plan.Kind {
		old.otherPath = other
		return old, nil
	}
	return info, c.reprepare(name, old, info)
}

// reprepare closes a prepared statement and prepares it again as info. The
// client does not see the replies.
func (c *conn) reprepare(name string, old, info *stmtInfo) error {
	c.stmtMu.Lock()
	c.stmts[name] = info
	c.stmtMu.Unlock()
	c.q.push(&entry{typ: 'C', target: 'S', name: name, prev: old, internal: true})
	c.q.push(&entry{typ: 'P', name: name, info: info, prev: old, internal: true})
	closeBody := append(append([]byte{'S'}, name...), 0)
	if err := writeMsg(c.sw, 'C', closeBody); err != nil {
		return err
	}
	return writeMsg(c.sw, 'P', parseBody(name, info.sendSQL(old.sql), old.params))
}

func (c *conn) bind(body []byte) error {
	portalName, rest, err1 := cstring(body)
	stmtName, _, err2 := cstring(rest)
	if err1 != nil || err2 != nil {
		c.q.push(&entry{typ: 'B'})
		return writeMsg(c.sw, 'B', body)
	}
	info, err := c.stmt(stmtName)
	if err != nil {
		return err
	}
	pt := &portal{info: info}
	if info.tracked() && (capture.NeedsArgs(info.plan) || capture.CanCheck(info.plan) || info.plan.Insert) {
		// The values name the statement's reads by condition. Unknown
		// values only mean those reads are recorded as plain reads.
		pt.args, pt.argsOK = bindParams(body)
	}
	if info.tracked() && info.plan.Insert && pt.argsOK {
		if cp, from, extra := c.checksFor(info, len(pt.args), false); cp != info.plan {
			if out, ok := bindWith(body, checkStmt, extra, cp.Hidden); ok {
				return c.bindChecks(portalName, pt, info, cp, from, out)
			}
		}
	}
	// After stmt: a Close and Parse it sends go out before this Bind.
	c.q.push(&entry{typ: 'B'})
	if len(c.portals) >= 10000 {
		// Named portals end with their transaction. Clients that never
		// close them should not make this map grow forever.
		c.portals = map[string]*portal{}
	}
	if pt.argsOK && capture.CanCheck(info.plan) {
		pt.sentArgs = pt.args // for an INSERT that may check it
	}
	if pt.argsOK && !capture.NeedsArgs(info.plan) {
		pt.args, pt.argsOK = nil, false
	}
	c.portals[portalName] = pt
	if info.tracked() && info.plan.Hidden > 0 {
		if out, ok := addResultFormats(body, info.plan.Hidden); ok {
			return writeMsg(c.sw, 'B', out)
		}
	}
	return writeMsg(c.sw, 'B', body)
}

func (c *conn) describe(body []byte) error {
	e := &entry{typ: 'D'}
	if len(body) > 0 {
		e.target = body[0]
		if name, _, err := cstring(body[1:]); err == nil {
			if e.target == 'S' {
				if e.info, err = c.stmt(name); err != nil {
					return err
				}
			} else if pt := c.portals[name]; pt != nil {
				e.info = pt.info
			}
		}
	}
	c.q.push(e)
	return writeMsg(c.sw, 'D', body)
}

func (c *conn) execute(body []byte) error {
	pt := &portal{}
	if name, _, err := cstring(body); err == nil {
		if p := c.portals[name]; p != nil {
			pt = p
		}
	}
	e := &entry{typ: 'E', info: pt.info, portal: pt}
	c.sideEffects(e, pt.info)
	c.q.push(e)
	c.noteSent(pt.info, pt, pt.sentArgs)
	return writeMsg(c.sw, 'E', body)
}

// bindChecks sends an INSERT's Bind through the hidden statement, parsed
// again with the plan that carries the checks: Close and Parse first,
// whose replies the client does not see, then the Bind with the extra
// values (out).
func (c *conn) bindChecks(portalName string, pt *portal, info *stmtInfo, cp *rewrite.Plan, from []carried, out []byte) error {
	pt.info, pt.checks = info.withPlan(cp), from
	if !capture.NeedsArgs(cp) {
		pt.args, pt.argsOK = nil, false
	}
	params := info.params
	if params == nil {
		params = []byte{0, 0}
	}
	c.q.push(&entry{typ: 'C', target: 'S', name: checkStmt, internal: true})
	c.q.push(&entry{typ: 'P', name: checkStmt, internal: true})
	c.q.push(&entry{typ: 'B'})
	if len(c.portals) >= 10000 {
		c.portals = map[string]*portal{}
	}
	c.portals[portalName] = pt
	closeBody := append(append([]byte{'S'}, checkStmt...), 0)
	if err := writeMsg(c.sw, 'C', closeBody); err != nil {
		return err
	}
	if err := writeMsg(c.sw, 'P', parseBody(checkStmt, withComments(cp.SQL, info.comments), params)); err != nil {
		return err
	}
	return writeMsg(c.sw, 'B', out)
}

func (c *conn) closeMsg(body []byte) error {
	e := &entry{typ: 'C'}
	if len(body) > 0 {
		e.target = body[0]
		if name, _, err := cstring(body[1:]); err == nil {
			e.name = name
			if e.target == 'S' {
				c.stmtMu.Lock()
				e.prev = c.stmts[name]
				delete(c.stmts, name)
				c.stmtMu.Unlock()
			} else {
				delete(c.portals, name)
			}
		}
	}
	c.q.push(e)
	return writeMsg(c.sw, 'C', body)
}

// bindParams returns the parameter values of a Bind message. Each value
// starts with its format code (0 text, 1 binary), so the same value sent
// in the two formats is never taken as equal. NULL is nil. ok is false if
// the message cannot be read.
func bindParams(body []byte) ([][]byte, bool) {
	_, rest, err := cstring(body)
	if err != nil {
		return nil, false
	}
	_, rest, err = cstring(rest)
	if err != nil {
		return nil, false
	}
	pos := len(body) - len(rest)
	u16 := func() (int, bool) {
		if pos+2 > len(body) {
			return 0, false
		}
		v := int(binary.BigEndian.Uint16(body[pos:]))
		pos += 2
		return v, true
	}
	nf, ok := u16()
	if !ok || pos+2*nf > len(body) {
		return nil, false
	}
	formats := make([]byte, nf)
	for i := range formats {
		formats[i] = byte(binary.BigEndian.Uint16(body[pos:]))
		pos += 2
	}
	np, ok := u16()
	if !ok || (nf > 1 && nf != np) {
		return nil, false
	}
	out := make([][]byte, np)
	for i := 0; i < np; i++ {
		if pos+4 > len(body) {
			return nil, false
		}
		l := int(int32(binary.BigEndian.Uint32(body[pos:])))
		pos += 4
		if l < 0 {
			continue // NULL
		}
		if pos+l > len(body) {
			return nil, false
		}
		var f byte
		switch nf {
		case 0:
		case 1:
			f = formats[0]
		default:
			f = formats[i]
		}
		v := make([]byte, 0, 1+l)
		out[i] = append(append(v, f), body[pos:pos+l]...)
		pos += l
	}
	return out, true
}

// addResultFormats adds a text format code for each hidden column to a
// Bind message. With zero codes (all text) or one code (used for every
// column) nothing changes: the hidden columns are text, and text in binary
// format is the same bytes. ok is false if the message cannot be read.
func addResultFormats(body []byte, hidden int) ([]byte, bool) {
	_, rest, err := cstring(body)
	if err != nil {
		return nil, false
	}
	_, rest, err = cstring(rest)
	if err != nil {
		return nil, false
	}
	pos := len(body) - len(rest)
	u16 := func() (int, bool) {
		if pos+2 > len(body) {
			return 0, false
		}
		v := int(binary.BigEndian.Uint16(body[pos:]))
		pos += 2
		return v, true
	}
	nf, ok := u16()
	if !ok {
		return nil, false
	}
	pos += 2 * nf
	np, ok := u16()
	if !ok {
		return nil, false
	}
	for i := 0; i < np; i++ {
		if pos+4 > len(body) {
			return nil, false
		}
		l := int(int32(binary.BigEndian.Uint32(body[pos:])))
		pos += 4
		if l > 0 {
			pos += l
		}
	}
	countAt := pos
	nr, ok := u16()
	if !ok || pos+2*nr != len(body) {
		return nil, false
	}
	if nr <= 1 {
		return body, true
	}
	out := make([]byte, 0, len(body)+2*hidden)
	out = append(out, body[:countAt]...)
	out = binary.BigEndian.AppendUint16(out, uint16(nr+hidden))
	out = append(out, body[countAt+2:]...)
	out = append(out, make([]byte, 2*hidden)...)
	return out, true
}
