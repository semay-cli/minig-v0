package builtin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strings"
)

// DatabaseReader gives the engine the database as data instead of text: its
// whole structure, and rows. db_graphql implements it. Every request is
// generated from the schema the service itself reports.
type DatabaseReader interface {
	Catalog(ctx context.Context) (*DBCatalog, error)
	ReadRows(ctx context.Context, q DBQuery) (DBRows, error)
	// Serves is true when a URL points to this database service.
	Serves(rawURL string) bool
}

const (
	maxCatalogTables = 600
	catalogBatch     = 25
)

type DBColumn struct {
	Name       string `json:"name"`
	DataType   string `json:"dataType"`
	PrimaryKey bool   `json:"primaryKey"`
}

type DBForeignKey struct {
	Column    string `json:"columnName"`
	RefSchema string `json:"referencedSchema"`
	RefTable  string `json:"referencedTable"`
	RefColumn string `json:"referencedColumn"`
}

// Target is the "schema.table" the key points to.
func (k DBForeignKey) Target() string { return k.RefSchema + "." + k.RefTable }

type DBTable struct {
	Schema      string         `json:"schema"`
	Name        string         `json:"name"`
	Kind        string         `json:"kind"`
	Columns     []DBColumn     `json:"columns"`
	ForeignKeys []DBForeignKey `json:"foreignKeys"`
}

func (t *DBTable) FullName() string { return t.Schema + "." + t.Name }

// Column returns the column with exactly this name, or nil.
func (t *DBTable) Column(name string) *DBColumn {
	for i := range t.Columns {
		if t.Columns[i].Name == name {
			return &t.Columns[i]
		}
	}
	return nil
}

type DBCatalog struct {
	Tables    []*DBTable
	Operators []string // the filter operators the service supports
	Omitted   int      // tables beyond maxCatalogTables
}

func (c *DBCatalog) Table(full string) *DBTable {
	for _, t := range c.Tables {
		if t.FullName() == full {
			return t
		}
	}
	return nil
}

type DBFilter struct {
	Column, Operator string
	Value            any
}

type DBOrder struct{ Column, Direction string }

type DBQuery struct {
	Schema, Table string
	Columns       []string
	Filters       []DBFilter
	OrderBy       []DBOrder
	Limit, Offset int
}

type DBRows struct {
	Rows    []map[string]any
	HasMore bool
	// Query and Variables are the request exactly as it was sent.
	Query     string
	Variables map[string]any
}

// Serves compares host and port, with the loopback names as one host.
func (t *dbGraphQLTool) Serves(rawURL string) bool {
	host := func(raw string) string {
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" {
			return ""
		}
		name := strings.ToLower(u.Hostname())
		if name == "127.0.0.1" || name == "::1" {
			name = "localhost"
		}
		return name + ":" + u.Port()
	}
	h := host(rawURL)
	return h != "" && h == host(t.endpoint)
}

// Catalog reads every table's columns and foreign keys, many tables to a
// request.
func (t *dbGraphQLTool) Catalog(ctx context.Context) (*DBCatalog, error) {
	c, err := t.catalog(ctx)
	if err != nil {
		return nil, errors.New(t.redact(err.Error()))
	}
	return c, nil
}

func (t *dbGraphQLTool) catalog(ctx context.Context) (*DBCatalog, error) {
	sch, err := t.loadSchema(ctx)
	if err != nil {
		return nil, err
	}
	data, err := t.call(ctx, sch, "schemas", nil, 2)
	if err != nil {
		return nil, err
	}
	var schemas []struct {
		Name   string    `json:"name"`
		Tables []DBTable `json:"tables"`
	}
	if err := json.Unmarshal(data, &schemas); err != nil {
		return nil, fmt.Errorf("unexpected schemas response: %w", err)
	}
	cat := &DBCatalog{}
	for _, v := range sch.Types {
		if v.Name == "FilterOperator" {
			for _, op := range v.EnumValues {
				cat.Operators = append(cat.Operators, op.Name)
			}
		}
	}
	sort.Strings(cat.Operators)
	for _, s := range schemas {
		for _, tbl := range s.Tables {
			if len(cat.Tables) == maxCatalogTables {
				cat.Omitted++
				continue
			}
			cat.Tables = append(cat.Tables, &DBTable{Schema: s.Name, Name: tbl.Name, Kind: tbl.Kind})
		}
	}
	for start := 0; start < len(cat.Tables); start += catalogBatch {
		batch := cat.Tables[start:min(start+catalogBatch, len(cat.Tables))]
		query, vars, err := batchQuery(sch, batch)
		if err != nil {
			return nil, err
		}
		data, err := t.post(ctx, query, vars)
		if err != nil {
			return nil, err
		}
		var described map[string]*DBTable
		if err := json.Unmarshal(data, &described); err != nil {
			return nil, fmt.Errorf("unexpected table response: %w", err)
		}
		for i, tbl := range batch {
			if d := described[fmt.Sprintf("t%d", i)]; d != nil {
				tbl.Columns = d.Columns
				for _, fk := range d.ForeignKeys {
					// The service can list the same key several times.
					if !slices.Contains(tbl.ForeignKeys, fk) {
						tbl.ForeignKeys = append(tbl.ForeignKeys, fk)
					}
				}
			}
		}
	}
	return cat, nil
}

// batchQuery asks for several tables at once, each under its own alias. The
// single-table query is generated first, so the operation, its arguments and
// its fields are the ones the service has.
func batchQuery(sch *gqlSchema, tables []*DBTable) (string, map[string]any, error) {
	one, err := generateQuery(sch, "table", map[string]any{"schema": "", "name": ""}, 2)
	if err != nil {
		return "", nil, err
	}
	head, body, ok := strings.Cut(strings.TrimSuffix(one, " }"), ") { ")
	if !ok {
		return "", nil, errors.New("the table query cannot be batched")
	}
	decl := strings.TrimPrefix(head, "query(")
	var decls, fields []string
	vars := map[string]any{}
	for i, tbl := range tables {
		number := func(s string) string {
			return variableName.ReplaceAllStringFunc(s, func(v string) string { return fmt.Sprintf("%s%d", v, i) })
		}
		decls = append(decls, number(decl))
		fields = append(fields, fmt.Sprintf("t%d: %s", i, number(body)))
		vars[fmt.Sprintf("schema%d", i)], vars[fmt.Sprintf("name%d", i)] = tbl.Schema, tbl.Name
	}
	return "query(" + strings.Join(decls, ", ") + ") { " + strings.Join(fields, " ") + " }", vars, nil
}

var variableName = regexp.MustCompile(`\$\w+`)

// ReadRows reads one page of rows.
func (t *dbGraphQLTool) ReadRows(ctx context.Context, q DBQuery) (DBRows, error) {
	out, err := t.readRows(ctx, q)
	if err != nil {
		return DBRows{Query: out.Query, Variables: out.Variables}, errors.New(t.redact(err.Error()))
	}
	return out, nil
}

func (t *dbGraphQLTool) readRows(ctx context.Context, q DBQuery) (DBRows, error) {
	sch, err := t.loadSchema(ctx)
	if err != nil {
		return DBRows{}, err
	}
	args := map[string]any{"schema": q.Schema, "table": q.Table}
	if len(q.Columns) > 0 {
		args["columns"] = q.Columns
	}
	if len(q.Filters) > 0 {
		var list []any
		for _, f := range q.Filters {
			item := map[string]any{"column": f.Column, "operator": f.Operator}
			if list, ok := f.Value.([]any); ok {
				// The service reads a list as one comma-separated value.
				joined, err := commaList(list)
				if err != nil {
					return DBRows{}, err
				}
				item["value"] = joined
			} else if f.Value != nil {
				item["value"] = f.Value
			}
			list = append(list, item)
		}
		args["filters"] = list
	}
	if len(q.OrderBy) > 0 {
		var list []any
		for _, o := range q.OrderBy {
			list = append(list, map[string]any{"column": o.Column, "direction": o.Direction})
		}
		args["orderBy"] = list
	}
	if q.Limit > 0 {
		args["limit"] = q.Limit
	}
	if q.Offset > 0 {
		args["offset"] = q.Offset
	}
	query, err := generateQuery(sch, "rows", args, 3)
	if err != nil {
		return DBRows{}, err
	}
	out := DBRows{Query: query, Variables: args}
	// Values travel as variables: none of them can change the query.
	data, err := t.post(ctx, query, args)
	if err != nil {
		return out, err
	}
	var doc struct {
		Rows *struct {
			HasMore bool
			Rows    []struct {
				Fields []struct {
					Name   string
					Value  any
					IsNull bool
				}
			}
		} `json:"rows"`
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber() // a large id must not lose digits
	if err := dec.Decode(&doc); err != nil || doc.Rows == nil {
		return out, errors.New("the database service returned no rows object")
	}
	out.HasMore = doc.Rows.HasMore
	for _, r := range doc.Rows.Rows {
		row := make(map[string]any, len(r.Fields))
		for _, f := range r.Fields {
			if f.IsNull {
				f.Value = nil
			}
			row[f.Name] = f.Value
		}
		out.Rows = append(out.Rows, row)
	}
	return out, nil
}

// commaList joins values for an IN filter. A value with a comma would be
// read as two values and match the wrong rows, so it is refused.
func commaList(values []any) (string, error) {
	parts := make([]string, 0, len(values))
	for _, v := range values {
		text := fmt.Sprint(v)
		if strings.Contains(text, ",") {
			return "", errors.New("a value with a comma cannot be used with IN; use EQ for one value")
		}
		parts = append(parts, text)
	}
	return strings.Join(parts, ","), nil
}
