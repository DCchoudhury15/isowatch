package capture

import (
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/DCchoudhury15/isowatch/capture/rewrite"
)

// A name without a schema means the first table of that name on the
// connection's search_path. The Monitor finds the watched tables once, with
// the search_path of its own connection. On a connection with another one
// (an app with a schema for each tenant, for example) the same name can be
// another table. Rewriting it there would ask that table for columns it may
// not have, and make the app's query fail. So on such a connection only
// tables named with their schema are tracked.

const reasonOtherPath = "table named without its schema on a connection with another search_path"

// SamePath reports whether a name without a schema means the same table on
// a connection with this search_path (as PostgreSQL reports it) as on the
// Monitor's own. `"$user", public` and `public` are the same path unless
// the Monitor's role has a schema of its own.
func (m *Monitor) SamePath(path string) bool {
	if path == m.searchPath {
		return true
	}
	return m.paths.get(path, func() bool {
		return slices.Equal(pathSchemas(path, m.ownSchema), pathSchemas(m.searchPath, m.ownSchema))
	})
}

// PlanQualified is Plan for a connection with another search_path (see
// SamePath): only tables named with their schema are tracked.
func (m *Monitor) PlanQualified(sql string) *rewrite.Plan {
	return m.pathPlans.Plan(sql, func(sql string) *rewrite.Plan {
		p := rewrite.MakeWith(sql, qualifiedOnly{m}, m.RewriteOptions())
		if !p.Watched && m.plan(sql).Watched {
			// Counted as a gap in the coverage report, so it is not missed
			// in silence.
			p.Watched, p.Normalized, p.Reason = true, rewrite.Normalize(sql), reasonOtherPath
			m.pathLog.Do(func() {
				if m.cfg.Logger != nil {
					m.cfg.Logger.Warn("isowatch: a connection has another search_path than the one the watched tables were found with, so tables named without their schema are not tracked on it",
						"search_path", m.searchPath, "statement", compactSQL(p.Normalized))
				}
			})
		}
		return p
	})
}

// qualifiedOnly finds only tables named with their schema.
type qualifiedOnly struct{ cat rewrite.Catalog }

func (q qualifiedOnly) Lookup(schema, name string) (*rewrite.Table, bool) {
	if schema == "" {
		return nil, false
	}
	return q.cat.Lookup(schema, name)
}

// planOn plans a statement for conn. PostgreSQL 18 reports search_path to
// the client when it changes, so pgx always knows it.
func (m *Monitor) planOn(conn *pgx.Conn, sql string) *rewrite.Plan {
	p := m.plan(sql)
	if tracks(p) && m.otherPath(conn) {
		return m.PlanQualified(sql)
	}
	return p
}

// otherPath reports whether conn has another search_path than the
// Monitor's. A connection pooler may not pass the setting on; then it is
// taken as the same.
func (m *Monitor) otherPath(conn *pgx.Conn) bool {
	path := conn.PgConn().ParameterStatus("search_path")
	return path != "" && !m.SamePath(path)
}

// pathSchemas splits a search_path into schema names, like PostgreSQL does:
// names without quotes are lower case. "$user" becomes own, the schema
// named like the role, or nothing when there is none.
func pathSchemas(path, own string) []string {
	const space = " \t\n\r\v\f"
	var out []string
	for path = strings.TrimLeft(path, space); path != ""; path = strings.TrimLeft(path, space) {
		var name string
		if path[0] == '"' {
			for path[0] == '"' {
				var part string
				var closed bool
				if part, path, closed = strings.Cut(path[1:], `"`); !closed || path == "" {
					name += part
					break
				}
				name += part
				if path[0] == '"' {
					name += `"` // two quotes are one quote in the name
				}
			}
			_, path, _ = strings.Cut(path, ",")
		} else {
			name, path, _ = strings.Cut(path, ",")
			name = strings.ToLower(strings.TrimRight(name, space))
		}
		if name == "$user" {
			name = own
		}
		if name != "" {
			out = append(out, name)
		}
	}
	return out
}
