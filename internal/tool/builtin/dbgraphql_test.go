package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/semay-cli/minig-v0/internal/safety"
	"github.com/semay-cli/minig-v0/internal/tool"
)

const dbTestSchema = `{"queryType":{"name":"Query"},"types":[
{"kind":"OBJECT","name":"Query","fields":[
 {"name":"schemas","args":[{"name":"refresh","type":{"kind":"SCALAR","name":"Boolean"}}],"type":{"kind":"LIST","ofType":{"kind":"OBJECT","name":"DatabaseSchema"}}},
 {"name":"table","args":[{"name":"schema","type":{"kind":"NON_NULL","ofType":{"kind":"SCALAR","name":"String"}}},{"name":"name","type":{"kind":"NON_NULL","ofType":{"kind":"SCALAR","name":"String"}}}],"type":{"kind":"OBJECT","name":"Table"}}]},
{"kind":"OBJECT","name":"DatabaseSchema","fields":[{"name":"name","type":{"kind":"SCALAR","name":"String"}},{"name":"tables","type":{"kind":"LIST","ofType":{"kind":"OBJECT","name":"Table"}}}]},
{"kind":"OBJECT","name":"Table","fields":[{"name":"name","type":{"kind":"SCALAR","name":"String"}},{"name":"kind","type":{"kind":"SCALAR","name":"String"}},{"name":"schema","type":{"kind":"SCALAR","name":"String"}},{"name":"columns","type":{"kind":"LIST","ofType":{"kind":"OBJECT","name":"Column"}}}]},
{"kind":"OBJECT","name":"Column","fields":[{"name":"name","type":{"kind":"SCALAR","name":"String"}},{"name":"dataType","type":{"kind":"SCALAR","name":"String"}},{"name":"primaryKey","type":{"kind":"SCALAR","name":"Boolean"}}]}]}`

// dbServer is a database service at /graphql that requires an exact header.
func dbServer(t *testing.T, auth string) (*httptest.Server, *[]string) {
	t.Helper()
	var queries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/graphql" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != auth {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		queries = append(queries, req.Query)
		switch {
		case strings.Contains(req.Query, "__schema"):
			fmt.Fprintf(w, `{"data":{"__schema":%s}}`, dbTestSchema)
		case strings.Contains(req.Query, "leak"):
			fmt.Fprintf(w, `{"errors":[{"message":"bad token %s"}]}`, strings.TrimPrefix(auth, "Bearer "))
		case strings.Contains(req.Query, "table("):
			if req.Variables["name"] != "users" {
				fmt.Fprint(w, `{"data":{"table":null}}`)
				return
			}
			fmt.Fprint(w, `{"data":{"table":{"schema":"app","name":"users","kind":"BASE TABLE","columns":[{"name":"id","dataType":"uuid","primaryKey":true,"nullable":false}],"foreignKeys":[]}}}`)
		default:
			fmt.Fprint(w, `{"data":{"schemas":[{"name":"app","tables":[{"name":"users","kind":"BASE TABLE"}]}]}}`)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &queries
}

func TestDBGraphQLGeneratesQueriesFromTheLiveSchema(t *testing.T) {
	srv, queries := dbServer(t, "Bearer secret-token")
	db := &dbGraphQLTool{endpoint: srv.URL, auth: "Bearer secret-token"}
	run := func(args string) (string, error) { return db.Execute(context.Background(), json.RawMessage(args)) }

	out, err := run(`{}`)
	if err != nil || !strings.Contains(out, "app (1 tables): users") {
		t.Fatalf("schemas: %q %v", out, err)
	}
	if q := (*queries)[1]; !strings.Contains(q, "schemas { name tables { name kind schema } }") {
		t.Fatalf("generated query = %s", q)
	}
	if _, err = run(`{"action":"schemas","refresh":true}`); err != nil {
		t.Fatal(err)
	}
	if q := (*queries)[2]; !strings.Contains(q, "query($refresh: Boolean) { schemas(refresh: $refresh)") {
		t.Fatalf("generated query = %s", q)
	}
	out, err = run(`{"action":"describe","table":"app.users"}`)
	if err != nil || !strings.Contains(out, "id uuid primary_key not_null") {
		t.Fatalf("describe: %q %v", out, err)
	}
	if q := (*queries)[3]; !strings.Contains(q, "query($schema: String!, $name: String!) { table(schema: $schema, name: $name)") {
		t.Fatalf("generated query = %s", q)
	}
	if _, err = run(`{"action":"describe","schema":"app","table":"nope"}`); err == nil || !strings.Contains(err.Error(), "no table app.nope") {
		t.Fatalf("missing table: %v", err)
	}
	if _, err = run(`{"action":"rows","schema":"app","table":"users"}`); err == nil || !strings.Contains(err.Error(), `no query "rows"`) {
		t.Fatalf("an operation the service lacks must be reported, not invented: %v", err)
	}
	if _, err = run(`{"action":"call","field":"table","args":{"name":"users"}}`); err == nil || !strings.Contains(err.Error(), "needs argument schema") {
		t.Fatalf("missing argument: %v", err)
	}
	if _, err = run(`{"action":"call","field":"schemas","args":{"nope":1}}`); err == nil || !strings.Contains(err.Error(), "no argument nope") {
		t.Fatalf("unknown argument: %v", err)
	}
}

func TestDBGraphQLKeepsTheCredentialPrivate(t *testing.T) {
	srv, _ := dbServer(t, "Bearer secret-token")
	db := &dbGraphQLTool{endpoint: srv.URL, auth: "Bearer secret-token"}
	_, err := db.Execute(context.Background(), json.RawMessage(`{"action":"query","query":"{ leak }"}`))
	if err == nil || strings.Contains(err.Error(), "secret-token") || !strings.Contains(err.Error(), "[redacted]") {
		t.Fatalf("error = %v", err)
	}
	if strings.Contains(string(db.Parameters()), "endpoint") || strings.Contains(string(db.Parameters()), "headers") {
		t.Fatal("the model must not choose the endpoint or the headers")
	}

	wrong := &dbGraphQLTool{endpoint: srv.URL, auth: defaultDBAuth}
	if _, err := wrong.Execute(context.Background(), nil); err == nil || !strings.Contains(err.Error(), "MINIG_DB_GRAPHQL_AUTH") {
		t.Fatalf("a refused header must say what to set: %v", err)
	}

	followed := false
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { followed = true }))
	defer other.Close()
	hop := httptest.NewServer(http.RedirectHandler(other.URL, http.StatusTemporaryRedirect))
	defer hop.Close()
	redirected := &dbGraphQLTool{endpoint: hop.URL, auth: "Bearer secret-token"}
	if _, err := redirected.Execute(context.Background(), nil); err == nil || followed {
		t.Fatalf("redirect followed=%v err=%v", followed, err)
	}
}

func TestDBGraphQLOnlyReads(t *testing.T) {
	for q, ok := range map[string]bool{
		`{ schemas { name } }`:                           true,
		`query mutation { schemas { name } }`:            true,
		`query Q { rows(filter: "mutation { x }") }`:     true,
		"# mutation\nquery { schemas { name } }":         true,
		`query { mutation { name } }`:                    true,
		`mutation { drop }`:                              false,
		`query A { a } mutation B { drop }`:              false,
		"fragment F on T { a }\nmutation{ drop }":        false,
		"query A { a }\n# note\nsubscription S { rows }": false,
		``: false,
	} {
		if err := readOnlyDocument(q); (err == nil) != ok {
			t.Errorf("%q: err = %v, want allowed=%v", q, err, ok)
		}
	}
}

func TestDBGraphQLRegistration(t *testing.T) {
	has := func(register func(*tool.Registry) error) bool {
		reg, err := tool.NewRegistry(8192, 0)
		if err != nil {
			reg, err = tool.NewRegistry(8192, 1e9)
			if err != nil {
				t.Fatal(err)
			}
		}
		if err := register(reg); err != nil {
			t.Fatal(err)
		}
		_, ok := reg.Lookup("db_graphql")
		return ok
	}
	ws, err := safety.NewWorkspace(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	local := func(r *tool.Registry) error { return RegisterAll(r, ws, false) }

	t.Setenv("MINIG_DB_GRAPHQL_URL", "")
	t.Setenv("MINIG_DB_GRAPHQL_AUTH", "")
	if !has(local) || has(RegisterHeadless) {
		t.Fatal("by default the tool is for local workspaces only")
	}
	if db := newDBGraphQLTool(); db.endpoint != "http://localhost:9500" || db.auth != "{PlaceHolder}" {
		t.Fatalf("defaults = %q %q", db.endpoint, db.auth)
	}
	t.Setenv("MINIG_DB_GRAPHQL_URL", "http://localhost:9500")
	if !has(RegisterHeadless) {
		t.Fatal("configuring the URL enables it in headless mode")
	}
	t.Setenv("MINIG_DB_GRAPHQL_URL", "off")
	if has(local) || has(RegisterHeadless) {
		t.Fatal("off disables it")
	}
}

// The service returns a row as a list of fields; the tool prints one JSON
// object per row, and a null field stays null.
func TestDBGraphQLRowsArePrintedCompactly(t *testing.T) {
	got := formatDBRows(json.RawMessage(`{"returned":1,"hasMore":true,"columns":[{"name":"id","dataType":"bigint"}],"rows":[{"fields":[{"name":"id","value":7,"isNull":false},{"name":"note","value":"","isNull":true}]}]}`))
	if want := "1 row(s), more available: true\n{\"id\":7,\"note\":null}\n"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	for _, q := range []string{
		"query {\n  schemas {\n    name\n    tables { name kind }\n  }\n}",
		`query { table(schema: "public", name: "users") { columns { name dataType nullable primaryKey } } }`,
		`query { rows(schema: "public" table: "users" limit: 20 offset: 0) { rows { fields { name value isNull } } } }`,
	} {
		if err := readOnlyDocument(q); err != nil {
			t.Errorf("%s: %v", q, err)
		}
	}
}

func TestDBGraphQLGetsTokensWithClientCredentials(t *testing.T) {
	// Test fixture: the token endpoint hands out tok-1, then tok-2; the
	// service accepts only tok-2, as after Keycloak revoked tok-1.
	var issued int
	kc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.PostForm.Get("client_id") != "minig-svc" || r.PostForm.Get("client_secret") != "test-secret" || r.PostForm.Get("grant_type") != "client_credentials" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		issued++
		fmt.Fprintf(w, `{"access_token":"tok-%d","token_type":"Bearer","expires_in":300}`, issued)
	}))
	defer kc.Close()
	srv, _ := dbServer(t, "Bearer tok-2")

	t.Setenv("MINIG_DB_GRAPHQL_URL", srv.URL)
	t.Setenv("MINIG_DB_GRAPHQL_AUTH", "")
	t.Setenv("MINIG_DB_GRAPHQL_TOKEN_URL", kc.URL+"/realms/test/protocol/openid-connect/token")
	t.Setenv("MINIG_DB_GRAPHQL_CLIENT_ID", "minig-svc")
	t.Setenv("MINIG_DB_GRAPHQL_CLIENT_SECRET", "test-secret")
	db := newDBGraphQLTool()
	if db.tokens == nil || db.configErr != nil {
		t.Fatalf("token source %v %v", db.tokens, db.configErr)
	}
	out, err := db.Execute(context.Background(), nil)
	if err != nil || !strings.Contains(out, "users") || issued != 2 {
		t.Fatalf("a refused token is replaced once: %q %v (%d tokens)", out, err, issued)
	}
	// A rebuilt tool (each prompt builds its tools) reuses the kept token.
	if _, err := newDBGraphQLTool().Execute(context.Background(), nil); err != nil || issued != 2 {
		t.Fatalf("token reused: %v (%d tokens)", err, issued)
	}
	_, err = db.Execute(context.Background(), json.RawMessage(`{"action":"query","query":"{ leak }"}`))
	if err == nil || strings.Contains(err.Error(), "tok-2") || strings.Contains(err.Error(), "test-secret") {
		t.Fatalf("the token must be redacted: %v", err)
	}

	t.Setenv("MINIG_DB_GRAPHQL_CLIENT_SECRET", "")
	if broken := newDBGraphQLTool(); broken.configErr == nil {
		t.Fatal("a client ID without a secret must be reported")
	} else if _, err := broken.Execute(context.Background(), nil); err == nil || !strings.Contains(err.Error(), "MINIG_DB_GRAPHQL_CLIENT_SECRET") {
		t.Fatalf("missing secret: %v", err)
	}
}

func TestDBGraphQLTLSSettings(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "graphql") {
			fmt.Fprintf(w, `{"data":{"__schema":%s}}`, dbTestSchema)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	t.Setenv("MINIG_DB_GRAPHQL_URL", srv.URL)
	t.Setenv("MINIG_DB_GRAPHQL_AUTH", "")
	t.Setenv("MINIG_DB_GRAPHQL_TOKEN_URL", "")
	t.Setenv("MINIG_DB_GRAPHQL_CLIENT_ID", "")
	t.Setenv("MINIG_DB_GRAPHQL_CLIENT_SECRET", "")
	t.Setenv("MINIG_TLS_INSECURE_SKIP_VERIFY", "")
	t.Setenv("MINIG_DB_GRAPHQL_TLS_INSECURE_SKIP_VERIFY", "")

	if _, err := newDBGraphQLTool().Execute(context.Background(), json.RawMessage(`{"action":"introspect"}`)); err == nil || !strings.Contains(err.Error(), "certificate") {
		t.Fatalf("a self-signed certificate is refused by default: %v", err)
	}
	t.Setenv("MINIG_DB_GRAPHQL_TLS_INSECURE_SKIP_VERIFY", "true")
	if _, err := newDBGraphQLTool().Execute(context.Background(), json.RawMessage(`{"action":"introspect"}`)); err != nil {
		t.Fatalf("verification off: %v", err)
	}
}
