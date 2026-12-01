package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"slices"
	"sort"
	"strings"

	"github.com/semay-cli/minig-v0/internal/tool/builtin"
)

// --- counts and totals ---

// summarise reads every matching row and computes the measures, because the
// service itself cannot count or add.
func (s *dataSession) summarise(ctx context.Context, l *lookup, q builtin.DBQuery, step dataStep, empty bool) error {
	groups := slices.Clone(l.show)
	type measure struct{ op, column, name string }
	var measures []measure
	for _, m := range step.Measures {
		out := measure{op: strings.ToLower(strings.TrimSpace(m.Op)), name: "count"}
		if out.op != "count" {
			col, err := readable(l.table, m.Column)
			if err != nil {
				return err
			}
			if (out.op == "sum" || out.op == "avg") && !integerType.MatchString(col.DataType) && !decimalType.MatchString(col.DataType) {
				return fmt.Errorf("%s needs a number, and %s is %s", out.op, col.Name, col.DataType)
			}
			out.column, out.name = col.Name, out.op+"_"+col.Name
			if !slices.Contains(q.Columns, col.Name) {
				q.Columns = append(q.Columns, col.Name)
			}
		}
		if !slices.Contains(l.show, out.name) {
			measures = append(measures, out)
			l.show = append(l.show, out.name)
		}
	}
	for _, c := range l.table.Columns {
		// The key keeps rows apart while paging, and something must be read
		// to count rows.
		if (c.PrimaryKey || len(q.Columns) == 0) && !secretColumn.MatchString(c.Name) && !slices.Contains(q.Columns, c.Name) {
			q.Columns = append(q.Columns, c.Name)
		}
	}
	// An order that cannot be applied is left out, and its limit with it: the
	// first rows in no order would look like the largest.
	step.OrderBy = slices.DeleteFunc(slices.Clone(step.OrderBy), func(o builtin.DBOrder) bool {
		return !slices.Contains(l.show, o.Column)
	})
	if len(groups) > 0 {
		l.what += " by " + strings.Join(groups, ", ")
	}
	if err := s.once(l, q, step, step.Limit); err != nil {
		return err
	}
	var rows []map[string]any
	if !empty {
		s.announce(l)
		var more bool
		var err error
		var request builtin.DBRows
		if rows, more, request, err = s.read(ctx, q, maxScannedRows); err != nil {
			return err
		}
		l.requests = append(l.requests, request)
		l.more = l.more || more
	}

	type bucket struct {
		row  map[string]any
		rows []map[string]any
	}
	byKey := map[string]*bucket{}
	var buckets []*bucket
	for _, row := range rows {
		head := map[string]any{}
		var key []string
		for _, g := range groups {
			head[g] = row[g]
			key = append(key, fmt.Sprintf("%T:%v", row[g], row[g]))
		}
		k := strings.Join(key, "\x00")
		if byKey[k] == nil {
			byKey[k] = &bucket{row: head}
			buckets = append(buckets, byKey[k])
		}
		byKey[k].rows = append(byKey[k].rows, row)
	}
	if len(groups) == 0 && len(buckets) == 0 {
		buckets = append(buckets, &bucket{row: map[string]any{}}) // a count of 0 is a result
	}
	for _, b := range buckets {
		for _, m := range measures {
			b.row[m.name] = measureRows(m.op, m.column, b.rows)
		}
		l.rows = append(l.rows, b.row)
	}
	sort.SliceStable(l.rows, func(i, j int) bool {
		for _, o := range step.OrderBy {
			if c := compareValues(l.rows[i][o.Column], l.rows[j][o.Column]); c != 0 {
				return (c < 0) == (direction(o.Direction) == "ASC")
			}
		}
		return false
	})
	if step.Limit > 0 && len(step.OrderBy) > 0 && len(l.rows) > step.Limit {
		l.rows = l.rows[:step.Limit]
	} else if len(l.rows) > maxLinkedRows {
		l.rows, l.more = l.rows[:maxLinkedRows], true
	}
	return nil
}

// measureRows computes one measure exactly, without rounding sums of money.
// Like SQL, it leaves out empty values.
func measureRows(op, column string, rows []map[string]any) any {
	if op == "count" {
		return json.Number(fmt.Sprint(len(rows)))
	}
	total, n := new(big.Rat), int64(0)
	var best any
	for _, row := range rows {
		v := row[column]
		if v == nil {
			continue
		}
		if op == "min" || op == "max" {
			if c := compareValues(v, best); best == nil || (op == "min" && c < 0) || (op == "max" && c > 0) {
				best = v
			}
			continue
		}
		if r, ok := rational(v); ok {
			total.Add(total, r)
			n++
		}
	}
	switch {
	case op == "min" || op == "max":
		return best
	case n == 0:
		return nil
	case op == "avg":
		total.Quo(total, new(big.Rat).SetInt64(n))
	}
	if total.IsInt() {
		return json.Number(total.Num().String())
	}
	return json.Number(strings.TrimRight(strings.TrimRight(total.FloatString(6), "0"), "."))
}

func rational(v any) (*big.Rat, bool) {
	switch v.(type) {
	case json.Number, string, float64:
		return new(big.Rat).SetString(strings.TrimSpace(fmt.Sprint(v)))
	}
	return nil, false
}

// compareValues orders numbers as numbers and everything else as text. An
// empty value comes first.
func compareValues(a, b any) int {
	switch {
	case a == nil && b == nil:
		return 0
	case a == nil:
		return -1
	case b == nil:
		return 1
	}
	if x, ok := rational(a); ok {
		if y, ok := rational(b); ok {
			return x.Cmp(y)
		}
	}
	return strings.Compare(fmt.Sprint(a), fmt.Sprint(b))
}

// --- present ---

type dataReport struct {
	Summary string `json:"summary"`
	Tables  []struct {
		Columns textList `json:"columns"`
	} `json:"tables"`
	NotFound string `json:"not_found"`
}

// present lets the model lay out the answer and fills it from the rows.
func (s *dataSession) present(ctx context.Context, stopped string) (RunResult, error) {
	if len(s.lookups) == 0 && len(s.misses) > 0 && stopped == "" {
		return s.result("completed", "Nothing in the database matches.\n\n- "+strings.Join(s.misses, "\n- ")+"\n\nSource: the live database through `db_graphql`. Name another schema, table, or spelling to search there."), nil
	}
	if len(s.lookups) == 0 {
		return s.result("incomplete", "The database was reached, but no lookup could be run, so there is nothing to report: "+firstNonEmpty(stopped, "no lookup was chosen")+"."), nil
	}
	var refs []string
	for _, l := range s.lookups {
		if l.link {
			continue
		}
		for _, c := range l.show {
			refs = append(refs, l.id+"."+c)
		}
	}
	user := "Tables:\n" + s.structureText() + "\nQuestion: " + s.request + "\n\nLookups:\n" + s.lookupText()
	if stopped != "" {
		user += "\nThe lookups ended early (" + stopped + "), so some of the answer may be missing."
	}
	format := schemaFormat("report", orderedObject([]string{"summary", "tables", "not_found"}, schemaMap{
		"summary": schemaText(900),
		"tables": schemaList(orderedObject([]string{"columns"}, schemaMap{
			"columns": schemaList(schemaEnum(refs...), 1, 10),
		}), 0, 8),
		"not_found": schemaText(300),
	}))
	var report dataReport
	raw, err := s.e.planCall(ctx, s.ledger, dataAnswerSystemPrompt, user, format, 0, 1536)
	if ctx.Err() != nil {
		return RunResult{}, ctx.Err()
	}
	parsed := false
	if err == nil {
		if obj, ok := extractJSONObject(raw); ok {
			parsed = json.Unmarshal([]byte(obj), &report) == nil
		}
	}

	var b strings.Builder
	if text := strings.TrimSpace(report.Summary); text != "" {
		b.WriteString(text + "\n\n")
	}
	var layouts [][]string
	for _, t := range report.Tables {
		layouts = append(layouts, t.Columns)
	}
	if !parsed || (len(layouts) == 0 && strings.TrimSpace(report.Summary) == "") {
		// No usable layout: the rows themselves are still the answer.
		for _, l := range s.lookups {
			if !l.link {
				layouts = append(layouts, l.refs())
			}
		}
	}
	b.WriteString(s.tables(layouts))
	if text := strings.TrimSpace(report.NotFound); text != "" {
		b.WriteString("Not found: " + text + "\n\n")
	}
	for _, miss := range s.misses {
		b.WriteString(miss + "\n\n")
	}
	status := "completed"
	for _, l := range s.lookups {
		if l.more {
			b.WriteString("These results are partial: more rows match than were read. Ask for something narrower to see the rest.\n\n")
			status = "incomplete"
			break
		}
	}
	if len(s.overlaps) > 0 {
		b.WriteString("Not counted as belonging, because the records only have something in common: " + strings.Join(s.overlaps, "; ") + ".\n\n")
	}
	if len(s.skipped) > 0 {
		b.WriteString("These results may be partial: " + strings.Join(s.skipped, "; ") + ".\n\n")
		status = "incomplete"
	}
	if stopped != "" {
		b.WriteString("Not everything was looked up: " + stopped + ".\n\n")
		status = "incomplete"
	}
	b.WriteString(s.sources())
	return s.result(status, strings.TrimSpace(b.String())), nil
}

// tables lays out the answer. Each lookup starts at most one table, so the
// same rows never appear under two headings, and related records the model
// asked for are always shown, also when there are none.
func (s *dataSession) tables(layouts [][]string) string {
	columns := map[string][]string{}
	covered := map[string]bool{}
	for _, refs := range layouts {
		id := ""
		for _, ref := range refs {
			l, _, err := s.reference(ref)
			if err != nil || l.link {
				continue
			}
			if id == "" {
				id = l.id
			}
			if !slices.Contains(columns[id], ref) {
				columns[id] = append(columns[id], ref)
			}
			covered[l.id] = true
		}
	}
	var b strings.Builder
	for _, l := range s.lookups {
		refs := columns[l.id]
		if len(refs) == 0 && l.wanted && !covered[l.id] {
			refs = l.refs()
		}
		if len(l.rows) == 0 && (l.wanted || len(refs) > 0) {
			b.WriteString("### " + s.title(l) + "\n\nNone.\n\n")
		} else if len(refs) > 0 {
			if text := s.table(s.title(l), refs); text != "" {
				b.WriteString(text + "\n")
			}
		}
	}
	return b.String()
}

// refs are all the columns a reader may see, as "L1.name". Keys that only
// point elsewhere are left out when there is something else to show.
func (l *lookup) refs() []string {
	var all, plain []string
	for _, c := range l.show {
		all = append(all, l.id+"."+c)
		col := l.table.Column(c)
		foreign := slices.ContainsFunc(l.table.ForeignKeys, func(fk builtin.DBForeignKey) bool { return fk.Column == c })
		if l.summary || (!foreign && (col == nil || !col.PrimaryKey)) {
			plain = append(plain, l.id+"."+c)
		}
	}
	if len(plain) > 0 {
		return plain
	}
	return all
}

// title says what the rows really are. It comes from the lookup, not from
// the model, so a heading cannot claim something else.
func (s *dataSession) title(l *lookup) string {
	name := func(text string) string { return strings.ReplaceAll(text, "_", " ") }
	title := name(l.table.Name)
	if title != "" {
		title = strings.ToUpper(title[:1]) + title[1:]
	}
	if slices.ContainsFunc(s.lookups, func(o *lookup) bool { return o.table.Schema != l.table.Schema }) {
		title = l.table.Schema + ": " + title
	}
	if l.base == nil {
		return title + l.what
	}
	if l.unclear {
		title += " connected to " + name(l.base.table.Name)
	} else {
		title += " of " + name(l.base.table.Name)
	}
	if len(l.through) > 0 {
		title += " (through " + name(strings.Join(l.through, ", ")) + ")"
	}
	return title
}

// table fills one result table: a row for each row of the first column's
// lookup, with the related values of the other lookups beside it.
func (s *dataSession) table(title string, refs []string) string {
	type column struct {
		l    *lookup
		name string
		path []dataLink
	}
	var columns []column
	var head []string
	for _, ref := range refs {
		l, name, err := s.reference(ref)
		if err != nil || !slices.Contains(l.show, name) {
			continue
		}
		c := column{l: l, name: name}
		if len(columns) > 0 && l != columns[0].l {
			if c.path = s.path(columns[0].l, l); c.path == nil {
				continue // unrelated rows side by side would be a false match
			}
		}
		columns = append(columns, c)
		label := strings.ReplaceAll(name, "_", " ")
		if slices.Contains(head, label) {
			label = strings.ReplaceAll(l.table.Name, "_", " ") + " " + label
		}
		head = append(head, label)
	}
	if len(columns) == 0 || len(columns[0].l.rows) == 0 {
		return ""
	}
	base := columns[0].l
	// One row may show a lookup only once per value, so the same name found
	// through two keys is not listed twice.
	var rows [][]string
	seen := map[string]bool{}
	for _, row := range base.rows {
		cells := make([]string, 0, len(columns))
		for _, c := range columns {
			if c.l == base {
				cells = append(cells, cell(row[c.name]))
				continue
			}
			var values []string
			for _, related := range s.follow(row, c.path) {
				if v := cell(related[c.name]); v != "" && !slices.Contains(values, v) {
					values = append(values, v)
				}
			}
			cells = append(cells, strings.Join(values, ", "))
		}
		// Rows that differ only in columns not shown stay separate records.
		if id := rowKey(base, row); id != "" {
			if seen[id] {
				continue
			}
			seen[id] = true
		}
		rows = append(rows, cells)
	}
	out := ""
	if title = strings.TrimSpace(strings.ReplaceAll(title, "\n", " ")); title != "" {
		out = "### " + title + "\n\n"
	}
	if hidden := len(rows) - maxShownRows; hidden > 0 {
		return out + markdownTable(head, rows[:maxShownRows]) + fmt.Sprintf("\n%d more rows were read but are not shown.\n", hidden)
	}
	return out + markdownTable(head, rows)
}

// rowKey is the row's primary key, or "" when its rows have none.
func rowKey(l *lookup, row map[string]any) string {
	var parts []string
	for _, c := range l.table.Columns {
		if c.PrimaryKey {
			v, ok := row[c.Name]
			if !ok {
				return ""
			}
			parts = append(parts, fmt.Sprint(v))
		}
	}
	return strings.Join(parts, "\x00")
}

// path finds how two lookups are connected: by the links the lookups were
// made with, or by one foreign key between them. Foreign keys are never
// chained here, because a shared parent does not relate two records.
func (s *dataSession) path(from, to *lookup) []dataLink {
	var links []dataLink
	for _, l := range s.lookups {
		links = append(links, l.links...)
	}
	if p := findPath(from.id, to.id, links); p != nil {
		return p
	}
	direct := func(a, b *lookup) []dataLink {
		for _, fk := range a.table.ForeignKeys {
			if b.table.FullName() == fk.Target() && slices.Contains(a.columns(), fk.Column) && slices.Contains(b.columns(), fk.RefColumn) {
				return []dataLink{{from: a.id, fromColumn: fk.Column, to: b.id, toColumn: fk.RefColumn}}
			}
		}
		return nil
	}
	if p := direct(from, to); p != nil {
		return p
	}
	return findPath(from.id, to.id, direct(to, from))
}

// findPath is the shortest chain of links, each turned to lead onward.
func findPath(from, to string, links []dataLink) []dataLink {
	type state struct {
		at   string
		path []dataLink
	}
	queue, seen := []state{{at: from}}, map[string]bool{from: true}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, l := range links {
			if l.to == cur.at {
				l = dataLink{from: l.to, fromColumn: l.toColumn, to: l.from, toColumn: l.fromColumn}
			}
			if l.from != cur.at || seen[l.to] {
				continue
			}
			next := append(slices.Clone(cur.path), l)
			if l.to == to {
				return next
			}
			seen[l.to] = true
			queue = append(queue, state{at: l.to, path: next})
		}
	}
	return nil
}

// follow walks the links from one row to the related rows.
func (s *dataSession) follow(row map[string]any, path []dataLink) []map[string]any {
	current := []map[string]any{row}
	for _, link := range path {
		keys := map[string]bool{}
		for _, r := range current {
			if v := r[link.fromColumn]; v != nil {
				keys[fmt.Sprint(v)] = true
			}
		}
		current = nil
		for _, l := range s.lookups {
			if l.id != link.to {
				continue
			}
			for _, r := range l.rows {
				if v := r[link.toColumn]; v != nil && keys[fmt.Sprint(v)] {
					current = append(current, r)
				}
			}
		}
	}
	return current
}

// sources says where the answer comes from, what was protected, and the
// exact requests.
func (s *dataSession) sources() string {
	var tables, schemas, hidden, others []string
	names := map[string]bool{}
	for _, l := range s.lookups {
		if full := l.table.FullName(); !slices.Contains(tables, full) {
			tables = append(tables, full)
			names[l.table.Name] = true
			for _, c := range l.table.Columns {
				if secretColumn.MatchString(c.Name) {
					hidden = append(hidden, full+"."+c.Name)
				}
			}
		}
		if !slices.Contains(schemas, l.table.Schema) {
			schemas = append(schemas, l.table.Schema)
		}
	}
	for _, t := range s.catalog.Tables {
		if names[t.Name] && !slices.Contains(schemas, t.Schema) && !slices.Contains(others, t.Schema) {
			others = append(others, t.Schema)
		}
	}
	var b strings.Builder
	b.WriteString("Source: the live database through `db_graphql` (" + strings.Join(tables, ", ") + ").\n")
	if len(others) > 0 {
		b.WriteString("Some of these tables also exist in " + strings.Join(others, ", ") + ". Name a schema in your request to use it instead.\n")
	}
	if len(hidden) > 0 {
		b.WriteString("Protected columns, not read: " + strings.Join(hidden, ", ") + ".\n")
	}
	b.WriteString("\nGraphQL requests (for a longer result, only the first page is listed):\n\n```graphql\n")
	last := ""
	for _, l := range s.lookups {
		if len(l.requests) == 0 {
			fmt.Fprintf(&b, "# %s%s: not sent, because the earlier lookup found nothing\n", l.table.FullName(), l.what)
		}
		for _, r := range l.requests {
			if r.Query != last {
				b.WriteString(r.Query + "\n")
				last = r.Query
			}
			if vars, err := json.Marshal(r.Variables); err == nil {
				fmt.Fprintf(&b, "# variables: %s\n", vars)
			}
		}
	}
	b.WriteString("```\n")
	return b.String()
}

// result records each lookup as a step. Rows stay out of the trace, so they
// are not saved with it.
func (s *dataSession) result(status, answer string) RunResult {
	res := RunResult{Status: status, Answer: answer, Stats: s.ledger.Stats(), Planned: len(s.lookups)}
	for _, l := range s.lookups {
		found := fmt.Sprintf("%d row(s)", len(l.rows))
		goal := "Read " + l.table.FullName() + l.what
		res.Tasks = append(res.Tasks, TaskResult{
			Task:      MicroTask{ID: l.id, Goal: goal, Tools: []string{"db_graphql"}},
			Status:    "ok",
			Output:    found,
			ToolCalls: 1,
			ToolTrace: []ToolTraceItem{{TaskID: l.id, Tool: "db_graphql", Args: clip(goal, 240), Output: found}},
		})
	}
	return res
}

func cell(v any) string {
	if v == nil {
		return ""
	}
	text := ""
	switch x := v.(type) {
	case map[string]any, []any:
		raw, _ := json.Marshal(x)
		text = string(raw)
	default:
		text = fmt.Sprint(x)
	}
	return clip(strings.Join(strings.Fields(text), " "), 300)
}

func markdownTable(head []string, rows [][]string) string {
	escape := strings.NewReplacer("|", `\|`, "<", "&lt;", ">", "&gt;")
	line := func(cells []string) string {
		out := make([]string, len(cells))
		for i, c := range cells {
			if out[i] = escape.Replace(c); out[i] == "" {
				out[i] = "-"
			}
		}
		return "| " + strings.Join(out, " | ") + " |\n"
	}
	var b strings.Builder
	b.WriteString(line(head))
	b.WriteString("|" + strings.Repeat(" --- |", len(head)) + "\n")
	for _, r := range rows {
		b.WriteString(line(r))
	}
	return b.String()
}
