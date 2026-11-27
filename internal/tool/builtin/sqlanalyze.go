package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/semay-cli/minig-v0/internal/safety"
)

// sqlAnalyzeTool reads the SQL side of a codebase without a database: the
// schema rebuilt from migrations, .sql files and Prisma models, the SQL
// embedded in application code, and the risks a reviewer looks for.
type sqlAnalyzeTool struct {
	ws *safety.Workspace
}

func (t *sqlAnalyzeTool) Name() string               { return "sql_analyze" }
func (t *sqlAnalyzeTool) ReadOnly() bool             { return true }
func (t *sqlAnalyzeTool) MaxDuration() time.Duration { return 60 * time.Second }
func (t *sqlAnalyzeTool) Description() string {
	return "Analyse SQL in the codebase without a database. action=schema rebuilds tables, columns, keys, and indexes from migrations, .sql files, and schema.prisma. action=queries lists SQL embedded in code with file:line and tables. action=issues flags SQL built by string concatenation or formatting (injection risk), UPDATE/DELETE without WHERE, SELECT *, tables without a primary key, unindexed foreign keys, and tables used in code but never defined (or defined but unused). action=table shows one table and every place that uses it. Optional path narrows the scan."
}
func (t *sqlAnalyzeTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"action": {"type": "string", "description": "schema (default), queries, issues, table"},
			"table": {"type": "string", "description": "Table name for action=table"},
			"path": {"type": "string", "description": "Folder to scan (default the workspace)"},
			"limit": {"type": "integer", "description": "Rows per section (default 40)"}
		}
	}`)
}

type sqlColumn struct {
	Name, Type string
	NotNull    bool
	PK         bool
	Ref        string // table(col)
}

type sqlTable struct {
	Name    string
	Columns []sqlColumn
	PK      []string
	Indexes [][]string
	Source  string
	Kind    string // table | view | model
}

type sqlUse struct {
	File  string
	Line  int
	Text  string
	Verb  string
	Table string
}

type sqlIssue struct {
	Where, What string
}

var (
	createTable = regexp.MustCompile(`(?is)\bCREATE\s+(?:UNLOGGED\s+|TEMP(?:ORARY)?\s+)?TABLE\s+(?:IF\s+NOT\s+EXISTS\s+)?([\w."` + "`" + `]+)\s*\((.*?)\)\s*(?:[A-Z\s=_0-9]*)?;`)
	createView  = regexp.MustCompile(`(?is)\bCREATE\s+(?:OR\s+REPLACE\s+)?(?:MATERIALIZED\s+)?VIEW\s+(?:IF\s+NOT\s+EXISTS\s+)?([\w."` + "`" + `]+)`)
	alterAddCol = regexp.MustCompile(`(?is)\bALTER\s+TABLE\s+(?:ONLY\s+)?(?:IF\s+EXISTS\s+)?([\w."` + "`" + `]+)\s+ADD\s+(?:COLUMN\s+)?(?:IF\s+NOT\s+EXISTS\s+)?([\w"` + "`" + `]+)\s+([^,;]+)`)
	alterAddFK  = regexp.MustCompile(`(?is)\bALTER\s+TABLE\s+(?:ONLY\s+)?([\w."` + "`" + `]+)\s+ADD\s+(?:CONSTRAINT\s+[\w"]+\s+)?FOREIGN\s+KEY\s*\(([^)]+)\)\s*REFERENCES\s+([\w."]+)\s*\(([^)]+)\)`)
	dropTable   = regexp.MustCompile(`(?is)\bDROP\s+TABLE\s+(?:IF\s+EXISTS\s+)?([\w."` + "`" + `]+)`)
	createIndex = regexp.MustCompile(`(?is)\bCREATE\s+(?:UNIQUE\s+)?INDEX\s+(?:CONCURRENTLY\s+)?(?:IF\s+NOT\s+EXISTS\s+)?[\w."]*\s*ON\s+(?:ONLY\s+)?([\w."]+)\s*(?:USING\s+\w+\s*)?\(([^)]+)\)`)
	refClause   = regexp.MustCompile(`(?i)\bREFERENCES\s+([\w."]+)\s*(?:\(([^)]+)\))?`)
	prismaModel = regexp.MustCompile(`(?s)\bmodel\s+(\w+)\s*\{(.*?)\n\}`)
	sqlInCode   = regexp.MustCompile(`(?i)\b(SELECT\b[^;]{0,400}?\bFROM\s+([\w."` + "`" + `]+)|INSERT\s+INTO\s+([\w."` + "`" + `]+)|UPDATE\s+([\w."` + "`" + `]+)\s+SET\b|DELETE\s+FROM\s+([\w."` + "`" + `]+))`)
	dynamicSQL  = regexp.MustCompile(`(?i)(["'` + "`" + `]\s*\+\s*\w|\w\s*\+\s*["'` + "`" + `]|Sprintf\(\s*["` + "`" + `][^"` + "`" + `]*%[svdq]|\$\{[^}]+\}|\bf["'][^"']*\{|\.format\(|["']\s*%\s*\(|String\.format\()`)
	codeExt     = map[string]bool{".go": true, ".ts": true, ".tsx": true, ".js": true, ".jsx": true, ".mjs": true, ".py": true, ".java": true, ".kt": true, ".rb": true, ".php": true, ".cs": true, ".rs": true, ".scala": true, ".ex": true, ".exs": true}
	skipDirs    = map[string]bool{"node_modules": true, ".git": true, "vendor": true, "dist": true, "build": true, ".next": true, "target": true, ".venv": true, "venv": true, "__pycache__": true, ".minig": true}
)

func (t *sqlAnalyzeTool) Execute(ctx context.Context, rawArgs json.RawMessage) (string, error) {
	var args struct {
		Action, Table, Path string
		Limit               int
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return "", fmt.Errorf("parse sql_analyze arguments: %w", err)
	}
	if args.Limit <= 0 {
		args.Limit = 40
	}
	root := t.ws.Root()
	if p := strings.TrimSpace(args.Path); p != "" && p != "." {
		abs, err := t.ws.ResolveExisting(p)
		if err != nil {
			return "", err
		}
		// A single file cannot be analysed alone: schema and the code that
		// queries it are read together, so a file path scans the project.
		if info, err := os.Stat(abs); err == nil && info.IsDir() {
			root = abs
		}
	}
	tables, order, uses, issues, err := t.scan(ctx, root)
	if err != nil {
		return "", err
	}
	switch strings.ToLower(strings.TrimSpace(args.Action)) {
	case "", "schema":
		return renderSchema(tables, order, args.Limit), nil
	case "queries":
		return renderUses(uses, args.Limit), nil
	case "issues":
		return renderIssues(tables, order, uses, issues, args.Limit), nil
	case "table":
		name := normalizeIdent(args.Table)
		if name == "" {
			return "", fmt.Errorf("action=table needs table")
		}
		var b strings.Builder
		if tb, ok := tables[name]; ok {
			b.WriteString(renderSchema(map[string]*sqlTable{name: tb}, []string{name}, 1))
		} else {
			b.WriteString("table " + name + " is not defined in the scanned schema files\n")
		}
		var hits []sqlUse
		for _, u := range uses {
			if u.Table == name {
				hits = append(hits, u)
			}
		}
		b.WriteString(fmt.Sprintf("\nused in code (%d):\n", len(hits)))
		b.WriteString(renderUses(hits, args.Limit))
		return b.String(), nil
	}
	return "", fmt.Errorf("unknown action %q", args.Action)
}

func normalizeIdent(s string) string {
	s = strings.Trim(strings.TrimSpace(s), "\"`[]")
	s = strings.ReplaceAll(s, "\"", "")
	s = strings.ReplaceAll(s, "`", "")
	if i := strings.LastIndex(s, "."); i >= 0 {
		s = s[i+1:] // public.users → users
	}
	return strings.ToLower(s)
}

func (t *sqlAnalyzeTool) scan(ctx context.Context, root string) (map[string]*sqlTable, []string, []sqlUse, []sqlIssue, error) {
	tables := map[string]*sqlTable{}
	var order []string
	var uses []sqlUse
	var issues []sqlIssue
	var sqlFiles, codeFiles []string
	files := 0
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if d.IsDir() {
			if p != root && (skipDirs[d.Name()] || strings.HasPrefix(d.Name(), ".")) {
				return filepath.SkipDir
			}
			return nil
		}
		files++
		if files > 20000 {
			return filepath.SkipAll
		}
		name := strings.ToLower(d.Name())
		switch {
		case strings.HasSuffix(name, ".sql") && !strings.Contains(name, ".down.") && !strings.HasSuffix(name, "_down.sql"):
			sqlFiles = append(sqlFiles, p)
		case name == "schema.prisma":
			sqlFiles = append(sqlFiles, p)
		case codeExt[filepath.Ext(name)]:
			codeFiles = append(codeFiles, p)
		}
		return nil
	})
	if err != nil {
		return nil, nil, nil, nil, err
	}
	sort.Strings(sqlFiles) // migrations apply in name order
	rel := func(p string) string {
		if r, err := filepath.Rel(t.ws.Root(), p); err == nil {
			return r
		}
		return p
	}
	define := func(tb *sqlTable) {
		if _, ok := tables[tb.Name]; !ok {
			order = append(order, tb.Name)
		}
		tables[tb.Name] = tb
	}
	for _, f := range sqlFiles {
		raw, err := os.ReadFile(f)
		if err != nil || len(raw) > 8<<20 {
			continue
		}
		text := string(raw)
		if strings.HasSuffix(strings.ToLower(f), ".prisma") {
			for _, m := range prismaModel.FindAllStringSubmatch(text, -1) {
				define(parsePrismaModel(m[1], m[2], rel(f)))
			}
			continue
		}
		text = stripSQLComments(text)
		for _, m := range createTable.FindAllStringSubmatch(text, -1) {
			define(parseCreateTable(normalizeIdent(m[1]), m[2], rel(f)))
		}
		for _, m := range createView.FindAllStringSubmatch(text, -1) {
			define(&sqlTable{Name: normalizeIdent(m[1]), Source: rel(f), Kind: "view"})
		}
		for _, m := range alterAddCol.FindAllStringSubmatch(text, -1) {
			col := strings.ToUpper(strings.Trim(m[2], "\"`"))
			if col == "CONSTRAINT" || col == "PRIMARY" || col == "FOREIGN" || col == "UNIQUE" || col == "CHECK" {
				continue
			}
			if tb := tables[normalizeIdent(m[1])]; tb != nil {
				tb.Columns = append(tb.Columns, parseColumn(strings.Trim(m[2], "\"`")+" "+m[3]))
			}
		}
		for _, m := range alterAddFK.FindAllStringSubmatch(text, -1) {
			if tb := tables[normalizeIdent(m[1])]; tb != nil {
				for _, c := range splitCols(m[2]) {
					for i := range tb.Columns {
						if tb.Columns[i].Name == c {
							tb.Columns[i].Ref = normalizeIdent(m[3]) + "(" + strings.Join(splitCols(m[4]), ",") + ")"
						}
					}
				}
			}
		}
		for _, m := range createIndex.FindAllStringSubmatch(text, -1) {
			if tb := tables[normalizeIdent(m[1])]; tb != nil {
				tb.Indexes = append(tb.Indexes, splitCols(m[2]))
			}
		}
		for _, m := range dropTable.FindAllStringSubmatch(text, -1) {
			delete(tables, normalizeIdent(m[1]))
		}
		for i, stmt := range strings.Split(text, ";") {
			s := strings.ToUpper(strings.Join(strings.Fields(stmt), " "))
			if (strings.HasPrefix(s, "UPDATE ") || strings.HasPrefix(s, "DELETE FROM ")) && !strings.Contains(s, " WHERE ") {
				issues = append(issues, sqlIssue{rel(f) + fmt.Sprintf(" (statement %d)", i+1), "UPDATE/DELETE without WHERE changes every row: " + clipText(stmt, 120)})
			}
		}
	}
	kept := order[:0]
	for _, n := range order {
		if tables[n] != nil {
			kept = append(kept, n)
		}
	}
	order = kept

	for _, f := range codeFiles {
		raw, err := os.ReadFile(f)
		if err != nil || len(raw) > 2<<20 {
			continue
		}
		for i, line := range strings.Split(string(raw), "\n") {
			for _, m := range sqlInCode.FindAllStringSubmatch(line, -1) {
				verb := strings.ToUpper(strings.Fields(m[1])[0])
				table := ""
				for _, g := range m[2:] {
					if g != "" {
						table = normalizeIdent(g)
						break
					}
				}
				u := sqlUse{File: rel(f), Line: i + 1, Text: strings.TrimSpace(line), Verb: verb, Table: table}
				uses = append(uses, u)
				where := fmt.Sprintf("%s:%d", u.File, u.Line)
				upper := strings.ToUpper(line)
				if dynamicSQL.MatchString(line) {
					issues = append(issues, sqlIssue{where, "SQL built from strings (concatenation/formatting): injection risk unless every value is a bound parameter"})
				}
				if verb == "SELECT" && strings.Contains(upper, "SELECT *") {
					issues = append(issues, sqlIssue{where, "SELECT * reads every column; list the columns the code uses"})
				}
				if (verb == "UPDATE" || verb == "DELETE") && !strings.Contains(upper, "WHERE") && !strings.HasSuffix(strings.TrimSpace(line), "+") {
					issues = append(issues, sqlIssue{where, verb + " without WHERE on this line (check the rest of the statement)"})
				}
			}
		}
	}
	return tables, order, uses, issues, nil
}

func stripSQLComments(s string) string {
	s = regexp.MustCompile(`(?s)/\*.*?\*/`).ReplaceAllString(s, " ")
	return regexp.MustCompile(`--[^\n]*`).ReplaceAllString(s, " ")
}

// splitTop splits a column list on commas outside parentheses.
func splitTop(body string) []string {
	var out []string
	depth, start := 0, 0
	for i, r := range body {
		switch r {
		case '(':
			depth++
		case ')':
			depth--
		case ',':
			if depth == 0 {
				out = append(out, strings.TrimSpace(body[start:i]))
				start = i + 1
			}
		}
	}
	return append(out, strings.TrimSpace(body[start:]))
}

func splitCols(s string) []string {
	var out []string
	for _, c := range strings.Split(s, ",") {
		if c = normalizeIdent(strings.Fields(strings.TrimSpace(c) + " ")[0]); c != "" {
			out = append(out, c)
		}
	}
	return out
}

func parseCreateTable(name, body, source string) *sqlTable {
	tb := &sqlTable{Name: name, Source: source, Kind: "table"}
	for _, item := range splitTop(body) {
		if item == "" {
			continue
		}
		upper := strings.ToUpper(item)
		switch {
		case strings.HasPrefix(upper, "PRIMARY KEY"):
			if m := regexp.MustCompile(`\(([^)]+)\)`).FindStringSubmatch(item); m != nil {
				tb.PK = splitCols(m[1])
			}
		case strings.HasPrefix(upper, "FOREIGN KEY"), strings.HasPrefix(upper, "CONSTRAINT"):
			if fk := regexp.MustCompile(`(?i)FOREIGN\s+KEY\s*\(([^)]+)\)\s*REFERENCES\s+([\w."]+)\s*\(([^)]+)\)`).FindStringSubmatch(item); fk != nil {
				for _, c := range splitCols(fk[1]) {
					for i := range tb.Columns {
						if tb.Columns[i].Name == c {
							tb.Columns[i].Ref = normalizeIdent(fk[2]) + "(" + strings.Join(splitCols(fk[3]), ",") + ")"
						}
					}
				}
			}
			if pk := regexp.MustCompile(`(?i)PRIMARY\s+KEY\s*\(([^)]+)\)`).FindStringSubmatch(item); pk != nil {
				tb.PK = splitCols(pk[1])
			}
		case strings.HasPrefix(upper, "UNIQUE"), strings.HasPrefix(upper, "CHECK"), strings.HasPrefix(upper, "INDEX"), strings.HasPrefix(upper, "KEY "), strings.HasPrefix(upper, "EXCLUDE"):
			if strings.HasPrefix(upper, "UNIQUE") || strings.HasPrefix(upper, "INDEX") || strings.HasPrefix(upper, "KEY ") {
				if m := regexp.MustCompile(`\(([^)]+)\)`).FindStringSubmatch(item); m != nil {
					tb.Indexes = append(tb.Indexes, splitCols(m[1]))
				}
			}
		default:
			col := parseColumn(item)
			if col.PK {
				tb.PK = append(tb.PK, col.Name)
			}
			tb.Columns = append(tb.Columns, col)
		}
	}
	return tb
}

func parseColumn(item string) sqlColumn {
	fields := strings.Fields(item)
	col := sqlColumn{Name: normalizeIdent(fields[0])}
	if len(fields) > 1 {
		typ := fields[1]
		if len(fields) > 2 && (strings.EqualFold(fields[2], "precision") || strings.EqualFold(fields[2], "varying") || strings.HasPrefix(fields[2], "(")) {
			typ += " " + fields[2]
		}
		col.Type = strings.ToLower(typ)
	}
	upper := strings.ToUpper(item)
	col.NotNull = strings.Contains(upper, "NOT NULL")
	col.PK = strings.Contains(upper, "PRIMARY KEY")
	if m := refClause.FindStringSubmatch(item); m != nil {
		target := normalizeIdent(m[1])
		if m[2] != "" {
			target += "(" + strings.Join(splitCols(m[2]), ",") + ")"
		}
		col.Ref = target
	}
	return col
}

func parsePrismaModel(name, body, source string) *sqlTable {
	tb := &sqlTable{Name: strings.ToLower(name), Source: source, Kind: "model"}
	for _, line := range strings.Split(body, "\n") {
		f := strings.Fields(strings.TrimSpace(line))
		if len(f) < 2 || strings.HasPrefix(f[0], "//") || strings.HasPrefix(f[0], "@@") {
			if len(f) > 0 && strings.HasPrefix(f[0], "@@map(") {
				tb.Name = normalizeIdent(strings.Trim(strings.TrimSuffix(strings.TrimPrefix(f[0], "@@map("), ")"), `"`))
			}
			if len(f) > 0 && (strings.HasPrefix(f[0], "@@index(") || strings.HasPrefix(f[0], "@@unique(")) {
				if m := regexp.MustCompile(`\[([^\]]+)\]`).FindStringSubmatch(line); m != nil {
					tb.Indexes = append(tb.Indexes, splitCols(m[1]))
				}
			}
			continue
		}
		col := sqlColumn{Name: strings.ToLower(f[0]), Type: f[1], NotNull: !strings.HasSuffix(f[1], "?")}
		if strings.Contains(line, "@id") {
			col.PK = true
			tb.PK = append(tb.PK, col.Name)
		}
		if m := regexp.MustCompile(`@relation\([^)]*fields:\s*\[([^\]]+)\][^)]*references:\s*\[([^\]]+)\]`).FindStringSubmatch(line); m != nil {
			target := strings.ToLower(strings.TrimSuffix(strings.TrimSuffix(f[1], "?"), "[]"))
			for _, fc := range splitCols(m[1]) {
				for i := range tb.Columns {
					if tb.Columns[i].Name == fc {
						tb.Columns[i].Ref = target + "(" + strings.Join(splitCols(m[2]), ",") + ")"
					}
				}
			}
			continue // the relation field itself is not a column
		}
		if strings.HasSuffix(f[1], "[]") {
			continue
		}
		tb.Columns = append(tb.Columns, col)
	}
	return tb
}

func renderSchema(tables map[string]*sqlTable, order []string, limit int) string {
	if len(order) == 0 {
		return "no schema found (no CREATE TABLE in .sql files and no schema.prisma)"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d tables/views/models\n", len(order))
	for i, n := range order {
		if i >= limit && limit > 1 {
			fmt.Fprintf(&b, "… %d more (use action=table)\n", len(order)-i)
			break
		}
		tb := tables[n]
		fmt.Fprintf(&b, "\n%s %s  (%s)\n", tb.Kind, tb.Name, tb.Source)
		if len(tb.PK) > 0 {
			fmt.Fprintf(&b, "  primary key: %s\n", strings.Join(tb.PK, ", "))
		}
		for _, c := range tb.Columns {
			line := "  " + c.Name + " " + c.Type
			if c.NotNull {
				line += " not null"
			}
			if c.Ref != "" {
				line += " → " + c.Ref
			}
			b.WriteString(line + "\n")
		}
		for _, idx := range tb.Indexes {
			fmt.Fprintf(&b, "  index (%s)\n", strings.Join(idx, ", "))
		}
	}
	return b.String()
}

func renderUses(uses []sqlUse, limit int) string {
	if len(uses) == 0 {
		return "no SQL found in code files"
	}
	var b strings.Builder
	byTable := map[string]int{}
	for _, u := range uses {
		byTable[u.Table]++
	}
	fmt.Fprintf(&b, "%d SQL statements in code; by table: ", len(uses))
	var parts []string
	for _, k := range sortedByCount(byTable) {
		parts = append(parts, fmt.Sprintf("%s=%d", k, byTable[k]))
	}
	b.WriteString(strings.Join(parts, " ") + "\n")
	for i, u := range uses {
		if i >= limit {
			fmt.Fprintf(&b, "… %d more\n", len(uses)-i)
			break
		}
		fmt.Fprintf(&b, "  %s:%d [%s %s] %s\n", u.File, u.Line, u.Verb, u.Table, clipText(u.Text, 160))
	}
	return b.String()
}

func renderIssues(tables map[string]*sqlTable, order []string, uses []sqlUse, issues []sqlIssue, limit int) string {
	used := map[string]bool{}
	for _, u := range uses {
		used[u.Table] = true
	}
	for _, n := range order {
		tb := tables[n]
		if tb.Kind == "table" && len(tb.PK) == 0 {
			issues = append(issues, sqlIssue{tb.Source, "table " + n + " has no primary key"})
		}
		for _, c := range tb.Columns {
			if c.Ref == "" {
				continue
			}
			indexed := len(tb.PK) > 0 && tb.PK[0] == c.Name
			for _, idx := range tb.Indexes {
				if len(idx) > 0 && idx[0] == c.Name {
					indexed = true
				}
			}
			if !indexed && tb.Kind != "model" {
				issues = append(issues, sqlIssue{tb.Source, fmt.Sprintf("foreign key %s.%s → %s has no index (joins and cascading deletes scan the table)", n, c.Name, c.Ref)})
			}
		}
		if len(uses) > 0 && !used[n] {
			issues = append(issues, sqlIssue{tb.Source, n + " is defined but no code file queries it (may be used through an ORM)"})
		}
	}
	if len(order) > 0 {
		missing := map[string]bool{}
		for _, u := range uses {
			if u.Table != "" && tables[u.Table] == nil && !missing[u.Table] {
				missing[u.Table] = true
				issues = append(issues, sqlIssue{fmt.Sprintf("%s:%d", u.File, u.Line), "table " + u.Table + " is queried but not defined in the scanned schema"})
			}
		}
	}
	if len(issues) == 0 {
		return "no issues found"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d issues\n", len(issues))
	for i, is := range issues {
		if i >= limit {
			fmt.Fprintf(&b, "… %d more\n", len(issues)-i)
			break
		}
		fmt.Fprintf(&b, "  %s: %s\n", is.Where, is.What)
	}
	return b.String()
}
