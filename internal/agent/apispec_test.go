package agent

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A test fixture in the shape of a Swagger 2.0 document.
const fixtureSwagger = `{
  "swagger": "2.0",
  "info": {"title": "Shop API", "version": "1.0"},
  "basePath": "/api/v1",
  "securityDefinitions": {"ApiKeyAuth": {"type": "apiKey", "in": "header", "name": "X-APP-TOKEN"}},
  "paths": {
    "/items": {
      "get": {"tags": ["Items"], "security": [{"ApiKeyAuth": []}],
        "parameters": [{"name": "page", "in": "query", "required": true, "type": "integer"}],
        "responses": {"200": {"schema": {"allOf": [{"$ref": "#/definitions/common.ResponseHTTP-any"}, {"properties": {"data": {"type": "array", "items": {"$ref": "#/definitions/models.Item"}}}}]}}}},
      "post": {"tags": ["Items"], "security": [{"ApiKeyAuth": []}],
        "parameters": [{"name": "item", "in": "body", "schema": {"$ref": "#/definitions/models.Item"}}],
        "responses": {"200": {"schema": {"$ref": "#/definitions/models.Item"}}}}
    },
    "/login": {"post": {"tags": ["Auth"], "responses": {"200": {"schema": {"type": "string"}}}}}
  },
  "definitions": {
    "models.Item": {"type": "object", "required": ["name"], "properties": {"name": {"type": "string"}, "price": {"type": "number"}}},
    "common.ResponseHTTP-any": {"type": "object", "properties": {"data": {}, "success": {"type": "boolean"}}},
    "common.ResponseHTTP-models_Item": {"type": "object"}
  }
}`

func TestPastedSpecLeavesTheInstruction(t *testing.T) {
	request := fixtureSwagger + "\n\nbuild a FastAPI service for the spec above"
	rest, raw, doc := pastedSpec(request)
	if doc == nil || !strings.HasPrefix(raw, "{") {
		t.Fatal("the spec is found")
	}
	if !strings.Contains(rest, "build a FastAPI service for the spec above") || strings.Contains(rest, `"swagger"`) || !strings.Contains(rest, "summarized under API SPEC") {
		t.Fatalf("rest = %q", rest)
	}
	sum := doc.summary("pasted by the user", maxSpecSummary)
	for _, want := range []string{
		`"Shop API" version 1.0, base path "/api/v1"`,
		"ApiKeyAuth (apiKey header X-APP-TOKEN)",
		"Every endpoint needs ApiKeyAuth unless marked otherwise.",
		"- GET /items (?page*) -> ResponseHTTP<models.Item[]>",
		"- POST /items (body models.Item) -> models.Item",
		"- POST /login -> string [no auth]",
		"- models.Item: name* string, price number",
		"- common.ResponseHTTP-any: data any, success boolean",
	} {
		if !strings.Contains(sum, want) {
			t.Errorf("summary lacks %q:\n%s", want, sum)
		}
	}
	if strings.Contains(sum, "ResponseHTTP-models_Item") {
		t.Error("a filled-in envelope is not listed as a schema")
	}
	if strings.Index(sum, "Schemas (") > strings.Index(sum, "Endpoints (") {
		t.Error("schemas come first, so a clipped copy keeps them")
	}

	// Too little room: what is left out is named.
	if small := doc.summary("x", 900); !strings.Contains(small, "more ") {
		t.Errorf("a clipped summary says what is missing:\n%s", small)
	}
}

func TestOtherJSONIsNotASpec(t *testing.T) {
	for _, request := range []string{
		`fix the parser for {"a": 1} inputs`,
		`{"swagger": "2.0", "paths": {}} is empty`,
		"no braces at all",
		`{"openapi": "3.0.0", "paths": {"/x": {"get": {}}}`, // cut off
	} {
		if rest, _, doc := pastedSpec(request); doc != nil || rest != request {
			t.Errorf("%q was taken as a spec", request)
		}
	}
}

func TestOpenAPI3IsSummarizedToo(t *testing.T) {
	request := `make a client for this: {"openapi":"3.0.1","info":{"title":"Pets","version":"2"},"servers":[{"url":"/v2"}],
	"paths":{"/pets":{"post":{"tags":["Pets"],"requestBody":{"content":{"application/json":{"schema":{"$ref":"#/components/schemas/Pet"}}}},
	"responses":{"201":{"content":{"application/json":{"schema":{"$ref":"#/components/schemas/Pet"}}}}}}}},
	"components":{"schemas":{"Pet":{"properties":{"name":{"type":"string"}}}}}}`
	rest, _, doc := pastedSpec(request)
	if doc == nil {
		t.Fatal("an OpenAPI 3 document is a spec")
	}
	sum := doc.summary("pasted", maxSpecSummary)
	for _, want := range []string{"OpenAPI 3.0.1", `base path "/v2"`, "- POST /pets (body Pet) -> Pet", "- Pet: name string"} {
		if !strings.Contains(sum, want) {
			t.Errorf("summary lacks %q:\n%s", want, sum)
		}
	}
	if !strings.HasPrefix(rest, "make a client for this:") {
		t.Errorf("rest = %q", rest)
	}
}

func TestSpecAtALocalURLIsReadNotServed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("method %s", r.Method)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(fixtureSwagger))
	}))
	defer srv.Close()
	cfg, _ := writableEnv(t)
	e := &Engine{cfg: cfg}
	request := "build a FastAPI service from the docs at " + srv.URL + "/docs/doc.json"
	rest, ctx := e.liftSpec(context.Background(), request)
	if !strings.HasPrefix(rest, request) || !strings.Contains(rest, "It is not a file to serve.") {
		t.Fatalf("rest = %q", rest)
	}
	if sum := apiSpecFrom(ctx); !strings.Contains(sum, "read from "+srv.URL+"/docs/doc.json") || !strings.Contains(sum, "GET /items") {
		t.Fatalf("summary = %q", sum)
	}
	if strings.Contains(apiSpecFrom(ctx), ".minig") {
		t.Fatal("the prompt does not name minig's folder")
	}
	if saved, err := os.ReadFile(filepath.Join(cfg.WorkspaceRoot, ".minig", apiSpecFile)); err != nil || string(saved) != fixtureSwagger {
		t.Fatalf("saved spec: %v", err)
	}

	// A request without a spec is left alone and nothing is fetched.
	if rest, ctx := e.liftSpec(context.Background(), "print hello"); rest != "print hello" || apiSpecFrom(ctx) != "" {
		t.Fatal("no spec, no change")
	}
}
