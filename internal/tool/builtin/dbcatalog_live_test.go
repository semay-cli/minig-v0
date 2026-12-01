package builtin

import (
	"context"
	"os"
	"testing"
)

// TestLiveCatalog checks the real service: the whole structure is read, and
// the filter forms the engine relies on work. It is off unless
// MINIG_LIVE_DB=1. It reads only primary keys and never prints a value.
func TestLiveCatalog(t *testing.T) {
	if os.Getenv("MINIG_LIVE_DB") != "1" {
		t.Skip("set MINIG_LIVE_DB=1 to check the configured database service")
	}
	db := newDBGraphQLTool()
	if db == nil {
		t.Skip("MINIG_DB_GRAPHQL_URL=off")
	}
	cat, err := db.Catalog(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	columns, keys := 0, 0
	for _, tbl := range cat.Tables {
		columns += len(tbl.Columns)
		keys += len(tbl.ForeignKeys)
	}
	t.Logf("%d tables, %d columns, %d foreign keys, operators %v", len(cat.Tables), columns, keys, cat.Operators)
	if columns == 0 || len(cat.Operators) == 0 {
		t.Fatal("no columns or no filter operators")
	}
	for _, tbl := range cat.Tables {
		id := tbl.Column("id")
		if id == nil || !id.PrimaryKey || id.DataType != "integer" {
			continue
		}
		read := func(filters ...DBFilter) DBRows {
			rows, err := db.ReadRows(context.Background(), DBQuery{Schema: tbl.Schema, Table: tbl.Name, Columns: []string{"id"}, Filters: filters, Limit: 2})
			if err != nil {
				t.Fatalf("%v: %v", filters, err)
			}
			return rows
		}
		all := read()
		if len(all.Rows) < 2 {
			continue
		}
		first := all.Rows[0]["id"]
		t.Logf("ids arrive as %T; more rows: %t", first, all.HasMore)
		if n := len(read(DBFilter{Column: "id", Operator: "IN", Value: []any{first, all.Rows[1]["id"]}}).Rows); n != 2 {
			t.Fatalf("IN found %d of 2 rows", n)
		}
		if n := len(read(DBFilter{Column: "id", Operator: "EQ", Value: first}).Rows); n != 1 {
			t.Fatalf("EQ found %d of 1 row", n)
		}
		if n := len(read(DBFilter{Column: "id", Operator: "IS_NULL"}).Rows); n != 0 {
			t.Fatalf("IS_NULL found %d rows on a primary key", n)
		}
		return
	}
	t.Skip("no table has an integer id and two rows")
}
