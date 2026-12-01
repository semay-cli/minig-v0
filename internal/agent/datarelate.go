package agent

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/semay-cli/minig-v0/internal/tool/builtin"
)

// Following relations. The model names the tables it wants for the rows it
// has; the route is worked out from the real foreign keys. Nothing here
// knows a table name.

const maxRelationRoutes = 4

// hop matches a column of the next table to a column of the one before it.
type hop struct {
	table    *builtin.DBTable
	column   string // in table
	previous string // in the table before
	link     bool   // table only connects two others
}

// What a route means. Foreign keys look the same in both directions: a user
// has a group's scopes, but a user who holds one of them is not in the group.
type meaning int

const (
	unclear meaning = iota // connected, but not known to belong
	belongs
	overlap // the two records only have one in common
)

type route struct {
	hops  []hop
	means meaning
}

// relation is one step between records: up to the record a foreign key
// points to, down to the records that point here, or across a link table.
type relation struct {
	kind string // up | down | link
	hops []hop
}

func (r relation) end() *builtin.DBTable { return r.hops[len(r.hops)-1].table }

// isLink is true for a table that mainly connects others: foreign keys to at
// least two tables and little else.
func isLink(t *builtin.DBTable) bool {
	targets, keys := map[string]bool{}, map[string]bool{}
	for _, fk := range t.ForeignKeys {
		targets[fk.Target()] = true
		keys[fk.Column] = true
	}
	extra := 0
	for _, c := range t.Columns {
		if !keys[c.Name] && !c.PrimaryKey {
			extra++
		}
	}
	return len(targets) > 1 && extra <= 3
}

func (s *dataSession) relations(t *builtin.DBTable, target *builtin.DBTable) []relation {
	var out []relation
	usable := func(t *builtin.DBTable) bool { return t != nil && !secretTable.MatchString(t.Name) }
	for _, fk := range t.ForeignKeys {
		if up := s.catalog.Table(fk.Target()); usable(up) && up != t {
			out = append(out, relation{"up", []hop{{table: up, column: fk.RefColumn, previous: fk.Column}}})
		}
	}
	for _, child := range s.catalog.Tables {
		if child == t || !usable(child) {
			continue
		}
		for _, fk := range child.ForeignKeys {
			if fk.Target() != t.FullName() {
				continue
			}
			down := hop{table: child, column: fk.Column, previous: fk.RefColumn}
			if !isLink(child) || child == target {
				out = append(out, relation{"down", []hop{down}})
				continue
			}
			down.link = true
			for _, other := range child.ForeignKeys {
				if far := s.catalog.Table(other.Target()); usable(far) && far != t {
					out = append(out, relation{"link", []hop{down, {table: far, column: other.RefColumn, previous: other.Column}}})
				}
			}
		}
	}
	return out
}

// routes are the ways from one table to another. Direct relations and chains
// of two link tables both count: access is often held directly and through a
// group. Other two-step routes are used only when there is nothing closer.
// A route never goes up to a shared record and down again: two records of
// the same application do not belong to each other.
// The second result is how many routes were left out.
func (s *dataSession) routes(from, to *builtin.DBTable) ([]route, int) {
	var near, linked, far []route
	for _, first := range s.relations(from, to) {
		if first.end() == to {
			near = append(near, route{first.hops, belongs})
			continue
		}
		for _, second := range s.relations(first.end(), to) {
			if second.end() != to || slices.ContainsFunc(second.hops, func(h hop) bool { return h.table == from }) {
				continue
			}
			if first.kind == "up" && second.kind != "up" {
				continue
			}
			r := route{hops: append(slices.Clone(first.hops), second.hops...)}
			switch {
			case first.kind == "link" && second.kind == "link":
				r.means = linkMeaning(owner(from, first), owner(first.end(), second))
				linked = append(linked, r)
			case first.kind == second.kind:
				// An order's customer's country, a customer's orders' items.
				r.means = belongs
				far = append(far, r)
			default:
				far = append(far, r)
			}
		}
	}
	out := append(near, linked...)
	if len(out) == 0 {
		out = far
	}
	if left := len(out) - maxRelationRoutes; left > 0 {
		return out[:maxRelationRoutes], left
	}
	return out, 0
}

// owner reads a link table's name, which by convention starts with the side
// that has the other: group_scopes holds the scopes of groups. It is 1 when
// that is the near side, -1 for the far side, and 0 when the name fits
// neither or both.
func owner(near *builtin.DBTable, r relation) int {
	link := strings.ToLower(r.hops[0].table.Name)
	starts := func(t *builtin.DBTable) bool {
		name := strings.ToLower(t.Name)
		return strings.HasPrefix(link, name+"_") || strings.HasPrefix(link, singular(name)+"_")
	}
	switch a, b := starts(near), starts(r.end()); {
	case a && !b:
		return 1
	case b && !a:
		return -1
	}
	return 0
}

// linkMeaning compares the direction of two links. In the same direction the
// records pass on what they have, read forwards (the scopes of a user's
// groups) or backwards (the users of a scope's groups). In opposite
// directions they only meet at the record in the middle.
func linkMeaning(first, second int) meaning {
	switch first * second {
	case 1:
		return belongs
	case -1:
		return overlap
	}
	return unclear
}

// related reads the records of each named table that belong to the rows of
// an earlier lookup, over every route.
func (s *dataSession) related(ctx context.Context, from string, tables []string) error {
	id, _, _ := strings.Cut(strings.TrimSpace(from), ".")
	i := slices.IndexFunc(s.lookups, func(l *lookup) bool { return l.id == id })
	if i < 0 {
		return fmt.Errorf("%q is not an earlier lookup; find the subject first, then use its id, such as L1", from)
	}
	base := s.lookups[i]
	if base.summary {
		return fmt.Errorf("%s holds totals, not records; start from a lookup of records", id)
	}
	if len(base.rows) == 0 {
		return fmt.Errorf("%s found nothing, so nothing is related to it", id)
	}
	names := make([]string, 0, len(s.catalog.Tables))
	for _, t := range s.catalog.Tables {
		names = append(names, t.FullName())
	}
	read := 0
	var unreachable []string
	type plan struct {
		key    string
		routes []route
	}
	var plans []plan
	for _, name := range s.linkTargets(base.table, tables, names) {
		to := s.catalog.Table(name)
		if to == nil || to == base.table || secretTable.MatchString(to.Name) {
			continue
		}
		key := "related " + base.id + " " + to.FullName()
		if s.seen[key] {
			continue
		}
		routes, left := s.routes(base.table, to)
		if left > 0 {
			s.skipped = append(s.skipped, fmt.Sprintf("%d more ways from %s to %s were not followed", left, base.table.FullName(), to.FullName()))
		}
		if len(routes) == 0 {
			unreachable = append(unreachable, to.FullName())
			continue
		}
		plans = append(plans, plan{key, routes})
	}
	for _, p := range plans {
		for _, r := range p.routes {
			if r.means == overlap {
				if text := routeText(base.table, r.hops); !slices.Contains(s.overlaps, text) {
					s.overlaps = append(s.overlaps, text)
				}
				continue
			}
			if err := s.followRoute(ctx, base, r); err != nil {
				return err
			}
		}
		s.seen[p.key] = true
		read++
	}
	switch {
	case read > 0:
		return nil
	case len(unreachable) > 0:
		return fmt.Errorf("no foreign keys lead from %s to %s; if a column holds the same value, use a lookup with from", base.table.FullName(), strings.Join(unreachable, ", "))
	}
	return errRepeated
}

// routeText shows the records on a route, with the link tables between them.
func routeText(from *builtin.DBTable, route []hop) string {
	text := from.Name
	for _, h := range route {
		if h.link {
			text += " -(" + h.table.Name + ")"
		} else {
			text += "-> " + h.table.Name
		}
	}
	return text
}

// linkTargets replaces a link table that holds nothing but keys with the
// tables it leads to: its rows alone would be bare ids.
func (s *dataSession) linkTargets(from *builtin.DBTable, tables, names []string) []string {
	var out []string
	add := func(name string) {
		if !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	for _, name := range tables {
		t := s.catalog.Table(fullTableName(name, names))
		if t == nil {
			continue
		}
		onlyKeys := isLink(t)
		for _, c := range t.Columns {
			key := c.PrimaryKey || slices.ContainsFunc(t.ForeignKeys, func(fk builtin.DBForeignKey) bool { return fk.Column == c.Name })
			onlyKeys = onlyKeys && key
		}
		if !onlyKeys {
			add(t.FullName())
			continue
		}
		for _, fk := range t.ForeignKeys {
			if fk.Target() != from.FullName() {
				add(fk.Target())
			}
		}
	}
	return out
}

// followRoute makes one lookup for each hop. Routes that begin the same way
// share those lookups.
func (s *dataSession) followRoute(ctx context.Context, base *lookup, r route) error {
	at := base
	var through []string
	for i, h := range r.hops {
		last := i == len(r.hops)-1
		key := fmt.Sprintf("hop %s %s %s %s", at.id, at.table.FullName(), h.table.FullName(), h.column)
		if next := s.hops[key]; next != nil {
			at = next
		} else {
			if len(s.lookups) >= maxLookups {
				return errors.New("the limit of lookups is reached; answer now")
			}
			l, err := s.run(ctx, dataStep{
				Table:   h.table.FullName(),
				Filters: []dataFilter{{Column: h.column, Operator: "IN", From: at.id + "." + h.previous}},
			}, true)
			if err != nil {
				return err
			}
			l.base, l.through, l.link = base, slices.Clone(through), h.link
			s.lookups = append(s.lookups, l)
			s.hops[key] = l
			at = l
		}
		if last {
			at.wanted, at.link, at.unclear = true, false, r.means != belongs
		}
		through = append(through, h.table.Name)
	}
	return nil
}
