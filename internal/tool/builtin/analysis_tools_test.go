package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/semay-cli/minig-v0/internal/safety"
)

func call(t *testing.T, tl interface {
	Execute(context.Context, json.RawMessage) (string, error)
}, args string) (string, error) {
	t.Helper()
	return tl.Execute(context.Background(), json.RawMessage(args))
}

func TestWebSearchParsesResultsAndSanitizes(t *testing.T) {
	var gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.Query().Get("q")
		fmt.Fprint(w, `<a rel="nofollow" class="result__a" href="//duckduckgo.com/l/?uddg=https%3A%2F%2Fvite.dev%2Fconfig&amp;rut=x">Preview <b>Options</b></a>
<a class="result__snippet" href="x">Set <b>strictPort</b> to true</a>`)
	}))
	defer srv.Close()
	tl := &webSearchTool{baseURL: srv.URL + "/"}
	out, err := call(t, tl, `{"query":"error in /home/someone/projects/app/src/main.ts mail me@example.com"}`)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "https://vite.dev/config") || !strings.Contains(out, "Preview Options") || !strings.Contains(out, "strictPort") {
		t.Fatalf("results not parsed:\n%s", out)
	}
	if strings.Contains(gotQuery, "/home/") || strings.Contains(gotQuery, "someone") || strings.Contains(gotQuery, "example.com") || !strings.Contains(gotQuery, "main.ts") {
		t.Fatalf("query was not sanitized: %q", gotQuery)
	}
}

func TestBrowserCheckSeesRenderedDOMAndErrors(t *testing.T) {
	if ChromePath() == "" {
		t.Skip("no chrome")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/blank":
			fmt.Fprint(w, `<html><body><div id="root"></div><script>throw new Error("mount failed")</script></body></html>`)
		default:
			fmt.Fprint(w, `<html><head><title>App</title></head><body><div id="root"></div><script>document.getElementById("root").innerHTML="<h1>Service dashboard</h1><p>Welcome back to the console</p>"</script></body></html>`)
		}
	}))
	defer srv.Close()
	tl := &browserCheckTool{}
	out, err := call(t, tl, `{"url":"`+srv.URL+`/","expect_text":["Service dashboard"],"wait_ms":2000}`)
	if err != nil || !strings.HasPrefix(out, "RESULT: PASS") || !strings.Contains(out, "title: App") {
		t.Fatalf("a rendered page must pass: %v\n%s", err, out)
	}
	// A failing page is a finding (output), not a tool error to retry.
	out, err = call(t, tl, `{"url":"`+srv.URL+`/blank","wait_ms":2000}`)
	if err != nil || !strings.HasPrefix(out, "RESULT: FAIL") || !strings.Contains(out, "no visible content") || !strings.Contains(out, "mount failed") {
		t.Fatalf("a blank page that throws must be reported as FAIL: %v\n%s", err, out)
	}
	if out, err := call(t, tl, `{"url":"`+srv.URL+`/","expect_text":["Login"],"wait_ms":1500}`); err != nil || !strings.Contains(out, "expected text not rendered: Login") {
		t.Fatalf("missing expected text must be reported: %v %s", err, out)
	}
	if _, err := call(t, tl, `{"url":"ftp://x"}`); err == nil {
		t.Fatal("a check that cannot run is an error")
	}
}

func TestGraphQLIntrospectionFindsTables(t *testing.T) {
	schema := `{"data":{"__schema":{"queryType":{"name":"query_root"},"mutationType":{"name":"mutation_root"},"subscriptionType":null,"types":[
{"kind":"OBJECT","name":"query_root","fields":[
 {"name":"users","args":[{"name":"limit","type":{"kind":"SCALAR","name":"Int"}}],"type":{"kind":"NON_NULL","ofType":{"kind":"LIST","ofType":{"kind":"OBJECT","name":"users"}}}},
 {"name":"users_by_pk","args":[{"name":"id","type":{"kind":"NON_NULL","ofType":{"kind":"SCALAR","name":"uuid"}}}],"type":{"kind":"OBJECT","name":"users"}},
 {"name":"orders_by_pk","args":[],"type":{"kind":"OBJECT","name":"orders"}}]},
{"kind":"OBJECT","name":"mutation_root","fields":[{"name":"insert_users","args":[],"type":{"kind":"OBJECT","name":"users_mutation_response"}}]},
{"kind":"OBJECT","name":"users","fields":[{"name":"id","args":[],"type":{"kind":"NON_NULL","ofType":{"kind":"SCALAR","name":"uuid"}}},{"name":"email","args":[],"type":{"kind":"SCALAR","name":"String"}},{"name":"orders","args":[],"type":{"kind":"LIST","ofType":{"kind":"OBJECT","name":"orders"}}}]},
{"kind":"OBJECT","name":"orders","fields":[{"name":"id","args":[],"type":{"kind":"SCALAR","name":"Int"}},{"name":"user_id","args":[],"type":{"kind":"SCALAR","name":"uuid"}}]},
{"kind":"OBJECT","name":"users_mutation_response","fields":[]},
{"kind":"ENUM","name":"order_status","enumValues":[{"name":"open"},{"name":"paid"}]}]}}}`
	var lastBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw := make([]byte, r.ContentLength)
		_, _ = r.Body.Read(raw)
		lastBody = string(raw)
		if strings.Contains(lastBody, "__schema") {
			fmt.Fprint(w, schema)
			return
		}
		fmt.Fprint(w, `{"data":{"users":[{"id":"1"}]}}`)
	}))
	defer srv.Close()
	tl := &graphqlTool{}
	out, err := call(t, tl, `{"endpoint":"`+srv.URL+`","action":"introspect"}`)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Hasura", "users: id uuid!, email String; → orders→orders", "orders: id Int, user_id uuid", "order_status{open|paid}", "users_by_pk(id: uuid!): users"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
	if out, err := call(t, tl, `{"endpoint":"`+srv.URL+`","query":"{ users { id } }"}`); err != nil || !strings.Contains(out, `"users"`) {
		t.Fatalf("query: %v %s", err, out)
	}
	if _, err := call(t, tl, `{"endpoint":"`+srv.URL+`","query":"mutation { insert_users { affected_rows } }","allow_mutation":true}`); err == nil {
		t.Fatal("mutations must be refused without enabled writes")
	}
}

func newWS(t *testing.T) *safety.Workspace {
	t.Helper()
	ws, err := safety.NewWorkspace(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return ws
}

func write(t *testing.T, ws *safety.Workspace, rel, content string) {
	t.Helper()
	p := filepath.Join(ws.Root(), rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestLogAnalyzeSummarizesAndFilters(t *testing.T) {
	ws := newWS(t)
	write(t, ws, "logs/app.log", `2026-11-27T10:00:00Z INFO server started on :8080
2026-11-27T10:00:05Z ERROR db query failed: connection refused to 10.0.0.5:5432 after 3001ms
2026-11-27T10:00:06Z ERROR db query failed: connection refused to 10.0.0.6:5432 after 12ms
2026-11-27T10:00:07Z WARN slow request id=8f3a2b
{"level":"error","msg":"panic: nil map","time":"2026-11-27T10:00:08Z"}
Traceback (most recent call last):
  File "app.py", line 3, in <module>
127.0.0.1 - - [27/Nov/2026:10:00:09 +0000] "GET /api HTTP/1.1" 500 12
`)
	tl := &logAnalyzeTool{ws: ws}
	out, err := call(t, tl, `{"path":"logs/*.log"}`)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"error=4", "warn=1", "2× [error] db query failed: connection refused to", "stack traces:", "File \"app.py\"", "http status: 5xx=1", "time range: 2026-11-27T10:00:00Z"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
	out, err = call(t, tl, `{"path":"logs/app.log","mode":"filter","level":"error","pattern":"refused"}`)
	if err != nil || !strings.Contains(out, "2 of 8 lines match") || !strings.Contains(out, "logs/app.log:2:") {
		t.Fatalf("filter: %v\n%s", err, out)
	}
	if out, err := call(t, tl, `{}`); err != nil || !strings.Contains(out, "error=4") {
		t.Fatalf("with no arguments the project's logs are analysed: %v\n%s", err, out)
	}
	if _, err := call(t, tl, `{"path":"/etc/passwd"}`); err == nil {
		t.Fatal("paths outside the workspace and /var/log must be refused")
	}
}

func TestGitInsights(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	ws := newWS(t)
	gitRun := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = ws.Root()
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@b.c", "GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@b.c")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	gitRun("init", "-q")
	write(t, ws, "big.go", strings.Repeat("x\n", 300))
	write(t, ws, "small.go", "a\nb\n")
	write(t, ws, "web/app.ts", "a\n")
	gitRun("add", ".")
	gitRun("commit", "-qm", "one")
	write(t, ws, "small.go", "a\nb\nc\n")
	gitRun("commit", "-qam", "two")
	tl := &gitInsightsTool{ws: ws}
	out, err := call(t, tl, `{"action":"largest","ext":"go"}`)
	if err != nil || !strings.Contains(out, "300  big.go") || strings.Index(out, "big.go") > strings.Index(out, "small.go") || strings.Contains(out, "app.ts") {
		t.Fatalf("largest: %v\n%s", err, out)
	}
	out, err = call(t, tl, `{"action":"hotspots"}`)
	if err != nil || !strings.Contains(out, "2  small.go") {
		t.Fatalf("hotspots: %v\n%s", err, out)
	}
	out, err = call(t, tl, `{"action":"overview"}`)
	if err != nil || !strings.Contains(out, "commits: 2") || !strings.Contains(out, "go") {
		t.Fatalf("overview: %v\n%s", err, out)
	}
	if out, err = call(t, tl, `{"action":"coupling","path":"big.go"}`); err != nil || !strings.Contains(out, "small.go") {
		t.Fatalf("coupling: %v\n%s", err, out)
	}
}

func TestSQLAnalyze(t *testing.T) {
	ws := newWS(t)
	write(t, ws, "migrations/001_init.sql", `-- users
CREATE TABLE IF NOT EXISTS public.users (
  id uuid PRIMARY KEY,
  email varchar(255) NOT NULL UNIQUE,
  balance numeric(10,2)
);
CREATE TABLE orders (
  id serial,
  user_id uuid REFERENCES users(id),
  total numeric(10, 2)
);
CREATE TABLE audit (id bigserial PRIMARY KEY, note text);
DROP TABLE audit;
ALTER TABLE users ADD COLUMN created_at timestamptz NOT NULL;
`)
	write(t, ws, "migrations/001_init.down.sql", "DROP TABLE users;")
	write(t, ws, "internal/store/users.go", `package store
func find(id string) string { return "SELECT * FROM users WHERE id = '" + id + "'" }
func all() string { return "SELECT id, email FROM users WHERE email = $1" }
func wipe() string { return "DELETE FROM orders" }
func ghost() string { return "SELECT id FROM payments WHERE id = $1" }
`)
	write(t, ws, "node_modules/x/y.js", `const q = "SELECT * FROM nope"`)
	tl := &sqlAnalyzeTool{ws: ws}
	out, err := call(t, tl, `{"action":"schema"}`)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"2 tables", "table users", "primary key: id", "email varchar(255) not null", "created_at timestamptz not null", "user_id uuid → users(id)", "total numeric(10,"} {
		if !strings.Contains(out, want) {
			t.Fatalf("schema missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "audit") {
		t.Fatal("a dropped table must not be in the schema")
	}
	out, err = call(t, tl, `{"action":"issues"}`)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"users.go:2: SQL built from strings", "users.go:2: SELECT *", "users.go:4: DELETE without WHERE", "table orders has no primary key", "foreign key orders.user_id → users(id) has no index", "table payments is queried but not defined"} {
		if !strings.Contains(out, want) {
			t.Fatalf("issues missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "nope") {
		t.Fatal("node_modules must be skipped")
	}
	if out, err = call(t, tl, `{"action":"issues","path":"migrations/001_init.sql"}`); err != nil || !strings.Contains(out, "payments is queried but not defined") {
		t.Fatalf("a file path must still read the code: %v\n%s", err, out)
	}
	if out, err = call(t, tl, `{"action":"table","table":"users"}`); err != nil || !strings.Contains(out, "used in code (2)") {
		t.Fatalf("table: %v\n%s", err, out)
	}
}

func TestSysInspect(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
	defer srv.Close()
	u, _ := url.Parse(srv.URL)
	tl := &sysInspectTool{root: t.TempDir()}
	out, err := call(t, tl, `{"action":"port","port":`+u.Port()+`}`)
	if err != nil || !strings.Contains(out, "http GET /: 204") {
		t.Fatalf("port: %v\n%s", err, out)
	}
	if out, err = call(t, tl, `{"action":"resources"}`); err != nil || !strings.Contains(out, "memory:") || !strings.Contains(out, "disk") {
		t.Fatalf("resources: %v\n%s", err, out)
	}
}

func TestPathsMissingLeadingDirsResolve(t *testing.T) {
	root := t.TempDir()
	_ = os.MkdirAll(filepath.Join(root, "internal", "cart"), 0o755)
	_ = os.WriteFile(filepath.Join(root, "internal", "cart", "cart.go"), []byte("package cart\n// v1\n"), 0o644)
	if got, ok := uniqueSuffixFile(root, "cart/cart.go"); !ok || got != "internal/cart/cart.go" {
		t.Fatalf("got %q %v", got, ok)
	}
	if _, ok := uniqueSuffixFile(root, "other/cart.go"); ok {
		t.Fatal("a different directory must not match")
	}
	ws, _ := safety.NewWorkspace(root)
	out, err := (&editFileTool{ws: ws}).Execute(context.Background(), json.RawMessage(`{"path":"cart/cart.go","old_text":"// v1","new_text":"// v2"}`))
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(filepath.Join(root, "internal", "cart", "cart.go"))
	if !strings.Contains(string(raw), "// v2") || !strings.Contains(out, "internal/cart/cart.go") {
		t.Fatalf("the edit must land in the one matching file and say so: %q %q", out, raw)
	}
}
