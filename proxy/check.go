package proxy

import (
	"encoding/binary"

	"github.com/DCchoudhury15/isowatch/capture"
	"github.com/DCchoudhury15/isowatch/capture/rewrite"
)

// Check, then insert, through the proxy (see capture/check.go)
//
// The client side remembers the last reads of the transaction that an
// INSERT can check, as it sends them: the statement, its portal and its
// values. When it then sends an INSERT into the table of one of them, the
// INSERT goes out with their conditions added: in the simple protocol as
// new SQL, in the extended protocol through a hidden prepared statement
// (closed and parsed again each time, so it never goes stale), with the
// conditions' values added to the Bind. The server side tells the
// Recorder which reads they came from when the INSERT starts, and only
// uses a read that ran in the same transaction.

// maxChecks is how many reads the client side remembers.
const maxChecks = 8

// checkStmt is the name of the hidden prepared statement.
const checkStmt = "__isowatch_check"

// sentRead is a read sent in this transaction that an INSERT may check.
type sentRead struct {
	info *stmtInfo
	pt   *portal
	args [][]byte // its values, as bindParams gives them; nil in the simple protocol
}

// carried is one condition an INSERT carries: the read and its condition.
type carried struct {
	pt   *portal
	pred rewrite.Pred
	args [][]byte
}

// noteSent remembers a read an INSERT may check, and forgets them all at
// BEGIN, COMMIT and ROLLBACK.
func (c *conn) noteSent(info *stmtInfo, pt *portal, args [][]byte) {
	if info == nil {
		return
	}
	switch info.ctl.kind {
	case ctlBegin, ctlCommit, ctlRollback:
		c.sent, c.nsent = c.sent[:0], 0
		return
	}
	if !info.tracked() || !capture.CanCheck(info.plan) {
		return
	}
	r := sentRead{info: info, pt: pt, args: args}
	if len(c.sent) < maxChecks {
		c.sent = append(c.sent, r)
	} else {
		c.sent[c.nsent%maxChecks] = r
	}
	c.nsent++
}

// checksFor returns the plan to send an INSERT with, the conditions it
// carries (indexed like the conds given to CheckPlan), and the extra
// parameter values (as bindParams gives them). simple is true for the
// simple protocol, which cannot carry parameters. Without reads to check
// it returns info's plan and nil.
func (c *conn) checksFor(info *stmtInfo, nargs int, simple bool) (*rewrite.Plan, []carried, [][]byte) {
	p := info.plan
	if !p.Insert || len(c.sent) == 0 || len(p.Groups) == 0 {
		return p, nil, nil
	}
	m := c.p.cfg.Monitor
	table := p.Groups[0].Table.QualifiedName()
	var conds []string
	var from []carried
	var vals [][][]byte
	for i := max(0, c.nsent-maxChecks); i < c.nsent; i++ {
		r := c.sent[i%maxChecks]
		for _, pr := range m.CheckConds(r.info.original, r.info.plan) {
			if pr.Text == "" || pr.Table.QualifiedName() != table || (simple && len(pr.Params) > 0) {
				continue
			}
			v := make([][]byte, len(pr.Params))
			ok := true
			for j, n := range pr.Params {
				if n < 1 || n > len(r.args) {
					ok = false
					break
				}
				v[j] = r.args[n-1]
			}
			if !ok {
				continue
			}
			conds, from, vals = append(conds, pr.Text), append(from, carried{pt: r.pt, pred: pr, args: r.args}), append(vals, v)
		}
	}
	if len(conds) == 0 {
		return p, nil, nil
	}
	cp := m.CheckPlan(p, conds, nargs)
	if cp == nil {
		return p, nil, nil
	}
	var extra [][]byte
	for _, ck := range cp.Checks {
		extra = append(extra, vals[ck.Of]...)
	}
	return cp, from, extra
}

// startChecks tells the Recorder which reads an INSERT that started
// carries. Only reads that ran in this transaction are used.
func (c *conn) startChecks(pt *portal, rec *capture.Recorder) {
	p := pt.info.plan
	if len(p.Checks) == 0 || len(pt.checks) == 0 {
		return
	}
	from := make([]*capture.CheckFrom, len(p.Checks))
	for i, ck := range p.Checks {
		if ck.Of >= len(pt.checks) {
			continue
		}
		cr := pt.checks[ck.Of]
		if cr.pt == nil || !cr.pt.started || cr.pt.rec != rec {
			continue
		}
		from[i] = &capture.CheckFrom{Stmt: cr.pt.stmt, Pred: cr.pred, Args: cr.args}
	}
	rec.Checks(p, from)
}

// bindWith returns a Bind message like body, for statement stmt, with the
// extra parameter values (as bindParams gives them: a format code, then
// the value; nil for NULL) after the client's, and a text result format
// for each of the hidden columns when the client gave one code per
// column. ok is false if body cannot be read.
func bindWith(body []byte, stmt string, extra [][]byte, hidden int) ([]byte, bool) {
	portalName, rest, err := cstring(body)
	if err != nil {
		return nil, false
	}
	if _, rest, err = cstring(rest); err != nil {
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
	codes := make([]uint16, nf)
	for i := range codes {
		codes[i] = binary.BigEndian.Uint16(body[pos:])
		pos += 2
	}
	np, ok := u16()
	if !ok || (nf > 1 && nf != np) {
		return nil, false
	}
	valuesAt := pos
	for i := 0; i < np; i++ {
		if pos+4 > len(body) {
			return nil, false
		}
		l := int(int32(binary.BigEndian.Uint32(body[pos:])))
		pos += 4
		if l > 0 {
			if pos+l > len(body) {
				return nil, false
			}
			pos += l
		}
	}
	values := body[valuesAt:pos]
	resultsAt := pos
	nr, ok := u16()
	if !ok || pos+2*nr != len(body) {
		return nil, false
	}
	results := body[resultsAt:] // the count, then the codes

	// One format code per parameter, or none when all are text.
	all := make([]uint16, 0, np+len(extra))
	for i := 0; i < np; i++ {
		switch nf {
		case 0:
			all = append(all, 0)
		case 1:
			all = append(all, codes[0])
		default:
			all = append(all, codes[i])
		}
	}
	text := true
	for _, v := range extra {
		var f uint16
		if v != nil {
			f = uint16(v[0])
		}
		all = append(all, f)
	}
	for _, f := range all {
		text = text && f == 0
	}

	out := make([]byte, 0, len(body)+len(stmt)+64)
	out = append(out, portalName...)
	out = append(out, 0)
	out = append(out, stmt...)
	out = append(out, 0)
	if text {
		out = binary.BigEndian.AppendUint16(out, 0)
	} else {
		out = binary.BigEndian.AppendUint16(out, uint16(len(all)))
		for _, f := range all {
			out = binary.BigEndian.AppendUint16(out, f)
		}
	}
	out = binary.BigEndian.AppendUint16(out, uint16(np+len(extra)))
	out = append(out, values...)
	for _, v := range extra {
		if v == nil {
			out = binary.BigEndian.AppendUint32(out, 0xFFFFFFFF)
			continue
		}
		out = binary.BigEndian.AppendUint32(out, uint32(len(v)-1))
		out = append(out, v[1:]...)
	}
	if nr > 1 {
		out = binary.BigEndian.AppendUint16(out, uint16(nr+hidden))
		out = append(out, results[2:]...)
		out = append(out, make([]byte, 2*hidden)...)
	} else {
		out = append(out, results...)
	}
	return out, true
}
