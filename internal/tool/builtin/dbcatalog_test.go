package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The service lists one key several times and reads an IN list as one
// comma-separated value, as the real one does.
func TestCatalogAndRowsMatchTheRealService(t *testing.T) {
	text := `{"kind":"SCALAR","name":"String"}`
	required := `{"kind":"NON_NULL","ofType":` + text + `}`
	schema := `{"queryType":{"name":"Query"},"types":[
{"kind":"OBJECT","name":"Query","fields":[
 {"name":"schemas","args":[],"type":{"kind":"OBJECT","name":"DatabaseSchema"}},
 {"name":"table","args":[{"name":"schema","type":` + required + `},{"name":"name","type":` + required + `}],"type":{"kind":"OBJECT","name":"Table"}},
 {"name":"rows","args":[{"name":"schema","type":` + required + `},{"name":"table","type":` + required + `},{"name":"filters","type":{"kind":"LIST","ofType":{"kind":"INPUT_OBJECT","name":"FilterInput"}}}],"type":{"kind":"OBJECT","name":"RowResult"}}]},
{"kind":"OBJECT","name":"DatabaseSchema","fields":[{"name":"name","type":` + text + `}]},
{"kind":"OBJECT","name":"Table","fields":[{"name":"name","type":` + text + `}]},
{"kind":"OBJECT","name":"RowResult","fields":[{"name":"hasMore","type":` + text + `}]},
{"kind":"ENUM","name":"FilterOperator","enumValues":[{"name":"IN"},{"name":"EQ"}]}]}`
	var tables []string
	for i := range catalogBatch + 2 {
		tables = append(tables, fmt.Sprintf(`{"name":"t%d","kind":"BASE TABLE"}`, i))
	}
	batches := 0
	var in any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query     string
			Variables map[string]any
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch {
		case strings.Contains(req.Query, "__schema"):
			fmt.Fprintf(w, `{"data":{"__schema":%s}}`, schema)
		case strings.Contains(req.Query, "t0: table(schema: $schema0, name: $name0)"):
			batches++
			key := `{"columnName":"a","referencedSchema":"s","referencedTable":"t1","referencedColumn":"id"}`
			out := map[string]json.RawMessage{}
			for i := 0; req.Variables[fmt.Sprintf("name%d", i)] != nil; i++ {
				out[fmt.Sprintf("t%d", i)] = json.RawMessage(fmt.Sprintf(`{"columns":[{"name":"of_%v","dataType":"text"}],"foreignKeys":[%s,%s]}`, req.Variables[fmt.Sprintf("name%d", i)], key, key))
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"data": out})
		case strings.Contains(req.Query, "rows("):
			in = req.Variables["filters"].([]any)[0].(map[string]any)["value"]
			fmt.Fprint(w, `{"data":{"rows":{"hasMore":true,"rows":[{"fields":[{"name":"id","value":9007199254740993,"isNull":false}]}]}}}`)
		default:
			fmt.Fprintf(w, `{"data":{"schemas":[{"name":"s","tables":[%s]}]}}`, strings.Join(tables, ","))
		}
	}))
	defer srv.Close()
	db := &dbGraphQLTool{endpoint: srv.URL, auth: defaultDBAuth}

	cat, err := db.Catalog(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	last := cat.Tables[len(cat.Tables)-1]
	if batches != 2 || len(cat.Tables) != catalogBatch+2 || last.Columns[0].Name != "of_"+last.Name {
		t.Fatalf("batches=%d tables=%d last=%+v", batches, len(cat.Tables), last)
	}
	if len(last.ForeignKeys) != 1 {
		t.Fatalf("a repeated key is one key: %+v", last.ForeignKeys)
	}
	if strings.Join(cat.Operators, " ") != "EQ IN" {
		t.Fatalf("operators = %v", cat.Operators)
	}

	ask := func(values ...any) (DBRows, error) {
		return db.ReadRows(context.Background(), DBQuery{Schema: "s", Table: "t1", Filters: []DBFilter{{Column: "id", Operator: "IN", Value: values}}})
	}
	rows, err := ask(json.Number("1"), json.Number("3"))
	if err != nil || in != "1,3" || !rows.HasMore {
		t.Fatalf("IN sent %#v, rows=%+v, err=%v", in, rows, err)
	}
	if got := fmt.Sprint(rows.Rows[0]["id"]); got != "9007199254740993" {
		t.Fatalf("a large id lost digits: %s", got)
	}
	in = nil
	if _, err := ask("a,b"); err == nil || in != nil {
		t.Fatalf("a value with a comma would match other rows: sent %v, err=%v", in, err)
	}
	if !db.Serves(strings.Replace(srv.URL, "127.0.0.1", "localhost", 1)+"/graphiql") || db.Serves("http://localhost:1/graphql") {
		t.Fatal("Serves must compare host and port")
	}
}
