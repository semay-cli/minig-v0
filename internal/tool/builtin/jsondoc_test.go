package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
)

func TestJSONDocPagesKeepEveryRecord(t *testing.T) {
	paths := map[string]any{}
	for i := 0; i < 10; i++ {
		paths[fmt.Sprintf("/widgets/%d", i)] = map[string]any{
			"get": map[string]any{
				"tags":    []string{"Widgets"},
				"summary": strings.Repeat("field ", 180) + fmt.Sprintf("marker-%d", i),
				"parameters": []any{
					map[string]any{"name": "id", "in": "path", "type": "string", "required": true},
				},
				"responses": map[string]any{
					"200": map[string]any{"schema": map[string]any{"$ref": "#/definitions/models.Widget"}},
				},
			},
		}
	}
	raw, err := json.Marshal(map[string]any{
		"swagger": "2.0",
		"paths":   paths,
		"definitions": map[string]any{
			"models.Widget": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"id":   map[string]any{"type": "string"},
					"name": map[string]any{"type": "string"},
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx := WithScratchpadSession(context.Background(), "json-doc-pages")
	defer CleanupDocs("json-doc-pages")
	text, ok := AbsorbJSON(ctx, "memory", raw)
	if !ok {
		t.Fatal("expected the spec to be ingested")
	}
	if strings.Contains(text, "truncated") || strings.Contains(text, "omitted") {
		t.Fatalf("manifest drops data: %s", text)
	}
	pages := DocPageCount(ctx, "d1")
	if pages < 2 {
		t.Fatalf("expected multiple pages, got %d\n%s", pages, text)
	}
	var joined strings.Builder
	for page := 1; page <= pages; page++ {
		body := DocPage(ctx, "d1", page)
		if strings.Contains(body, "marker-") && !strings.Contains(body, "GET /widgets/") {
			t.Fatalf("page %d split an operation: %s", page, body)
		}
		joined.WriteString(body)
		joined.WriteByte('\n')
	}
	for i := 0; i < 10; i++ {
		needle := fmt.Sprintf("marker-%d", i)
		if !strings.Contains(joined.String(), needle) {
			t.Fatalf("missing %s across %d pages", needle, pages)
		}
	}
	if !strings.Contains(joined.String(), "id:string") || !strings.Contains(joined.String(), "name:string") {
		t.Fatalf("schema fields missing:\n%s", joined.String())
	}

	op, err := (&jsonDocTool{}).Execute(ctx, json.RawMessage(`{"operation":"read","doc_id":"d1","path":"/widgets/3","method":"get"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(op, "marker-3") || !strings.Contains(op, "complete: true") {
		t.Fatalf("raw operation was not complete: %s", op)
	}
}

func TestJSONDocGenericArrayIsPaged(t *testing.T) {
	var items []any
	for i := 0; i < 12; i++ {
		items = append(items, map[string]any{
			"id":   i,
			"blob": strings.Repeat("x", 800),
		})
	}
	raw, _ := json.Marshal(items)
	ctx := WithScratchpadSession(context.Background(), "json-doc-array")
	defer CleanupDocs("json-doc-array")
	if _, ok := AbsorbJSON(ctx, "memory", raw); !ok {
		t.Fatal("expected a large array to be ingested")
	}
	var joined strings.Builder
	for page := 1; page <= DocPageCount(ctx, "d1"); page++ {
		joined.WriteString(DocPage(ctx, "d1", page))
	}
	for i := 0; i < 12; i++ {
		if !strings.Contains(joined.String(), fmt.Sprintf(`"id":%d`, i)) {
			t.Fatalf("array item %d missing", i)
		}
	}
}

func TestLiveOpenAPISpecIsFullyAddressable(t *testing.T) {
	raw, err := os.ReadFile("/tmp/doc.json")
	if err != nil {
		t.Skip("live spec not available")
	}
	var spec struct {
		Paths map[string]map[string]any `json:"paths"`
	}
	if err := json.Unmarshal(raw, &spec); err != nil {
		t.Fatal(err)
	}
	ctx := WithScratchpadSession(context.Background(), "live-spec")
	defer CleanupDocs("live-spec")
	text, ok := AbsorbJSON(ctx, "http://localhost:7500/blue_admin/docs/doc.json", raw)
	if !ok {
		t.Fatal("expected live spec to be ingested")
	}
	if strings.Contains(text, "truncated") {
		t.Fatalf("manifest truncates: %s", text)
	}
	var joined strings.Builder
	pages := DocPageCount(ctx, "d1")
	if pages < 2 {
		t.Fatalf("live spec fit in %d pages; it should have been split", pages)
	}
	for page := 1; page <= pages; page++ {
		body := DocPage(ctx, "d1", page)
		if len(body) > docPageBytes+len("[schemas]\n") && strings.Count(body, "\n") == 0 {
			t.Fatalf("page %d is an unbounded line (%d bytes)", page, len(body))
		}
		joined.WriteString(body)
		joined.WriteByte('\n')
	}
	all := joined.String()
	for path, methods := range spec.Paths {
		for method := range methods {
			switch strings.ToLower(method) {
			case "get", "post", "put", "patch", "delete":
			default:
				continue
			}
			needle := strings.ToUpper(method) + " " + path
			if !strings.Contains(all, needle) {
				t.Fatalf("missing %s", needle)
			}
		}
	}
	schema, err := (&jsonDocTool{}).Execute(ctx, json.RawMessage(`{"operation":"read","schema":"models.AppGet"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(schema, "redirect_url") || !strings.Contains(schema, "complete: true") {
		t.Fatalf("schema was not complete: %s", schema)
	}
}
