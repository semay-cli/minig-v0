package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/semay-cli/minig-v0/internal/tool"
)

func clearSources(t *testing.T) {
	t.Helper()
	for n := 1; n <= 9; n++ {
		suffix := ""
		if n > 1 {
			suffix = fmt.Sprintf("_%d", n)
		}
		for _, name := range []string{"URL", "TOKEN", "PROJECTS"} {
			t.Setenv("MINIG_GITLAB_"+name+suffix, "")
		}
	}
	for _, kind := range []string{"LOKI", "TEMPO", "MIMIR"} {
		for _, name := range []string{"URL", "AUTH", "TENANT"} {
			t.Setenv("MINIG_"+kind+"_"+name, "")
		}
		t.Setenv("MINIG_GRAFANA_"+kind+"_UID", "")
	}
	t.Setenv("MINIG_GRAFANA_URL", "")
	t.Setenv("MINIG_GRAFANA_TOKEN", "")
}

// sourceServer answers by escaped path and records every request. Any method
// but GET fails the test.
func sourceServer(t *testing.T, answers map[string]string) (*httptest.Server, *[]*http.Request) {
	t.Helper()
	var asked []*http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("%s %s: only GET is allowed", r.Method, r.URL)
		}
		asked = append(asked, r)
		body, ok := answers[r.URL.EscapedPath()]
		if !ok {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv, &asked
}

func ask(t *testing.T, tl tool.Tool, args string) string {
	t.Helper()
	out, err := tl.Execute(context.Background(), json.RawMessage(args))
	if err != nil {
		t.Fatalf("%s: %v", args, err)
	}
	return out
}

func TestSourcesExistOnlyWhenConfigured(t *testing.T) {
	clearSources(t)
	if newGitLabTool() != nil || newLGTMTool() != nil {
		t.Fatal("nothing is configured")
	}
	reg, err := tool.NewRegistry(8192, 1e9)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("MINIG_GITLAB_PROJECTS", "group/auth")
	t.Setenv("MINIG_LOKI_URL", "http://127.0.0.1:1")
	if err := RegisterHeadless(reg); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"gitlab", "lgtm"} {
		tl, ok := reg.Lookup(name)
		if !ok || !tl.ReadOnly() {
			t.Fatalf("%s: registered=%t", name, ok)
		}
		// The model must not choose where a credential goes.
		for _, field := range []string{`"url"`, `"headers"`, `"token"`, `"endpoint"`, `"method"`} {
			if strings.Contains(string(tl.Parameters()), field) {
				t.Errorf("%s lets the model set %s", name, field)
			}
		}
	}
}

func TestGitLabReadsOnlyListedProjects(t *testing.T) {
	clearSources(t)
	const base = "/api/v4/projects/group%2Fauth"
	sha := strings.Repeat("ab12", 10)
	srv, asked := sourceServer(t, map[string]string{
		base + "/search": `[{"path":"auth/login.go","startline":10,"data":"func login() {\n\treturn errLocked\n}"},{"path":".env","startline":1,"data":"PASSWORD=S3CRET"}]`,
		base + "/repository/files/auth%2Flogin.go/raw": "package auth\n\nconst key = `\n-----BEGIN PRIVATE KEY-----\nS3CRET\n-----END PRIVATE KEY-----`\nvar after = 1 // TOKEN-IN-FILE\n",
		base + "/repository/commits":                   `[{"id":"` + sha + `","title":"Tighten login check","committed_date":"2026-01-30T10:00:00Z","author_email":"dev@example.test"}]`,
		base + "/repository/commits/" + sha:            `{"title":"Tighten login check","committed_date":"2026-01-30T10:00:00Z"}`,
		base + "/repository/commits/" + sha + "/diff":  `[{"new_path":"auth/login.go","diff":"@@ -1 +1 @@\n-old\n+if u.Locked {\n same"},{"new_path":"config/secrets.yaml","diff":"+key: S3CRET"}]`,
		base + "/merge_requests":                       `[{"iid":7,"title":"Login rules","state":"merged","merged_at":"2026-01-30T10:00:00Z"}]`,
		base + "/merge_requests/7":                     `{"title":"Login rules","state":"merged","merged_at":"2026-01-30T10:00:00Z"}`,
		base + "/merge_requests/7/diffs":               `[{"new_path":"auth/login.go","diff":"@@ -1 +1 @@\n+x"}]`,
		"/api/v4/projects/42/repository/tree":          `[{"path":"src","type":"tree"},{"path":"go.mod","type":"blob"}]`,
	})
	t.Setenv("MINIG_GITLAB_URL", srv.URL+"/api/v4/")
	t.Setenv("MINIG_GITLAB_TOKEN", "TOKEN-IN-FILE")
	t.Setenv("MINIG_GITLAB_PROJECTS", "group/auth, not-a-path")
	t.Setenv("MINIG_GITLAB_URL_2", srv.URL)
	t.Setenv("MINIG_GITLAB_TOKEN_2", "second-token")
	t.Setenv("MINIG_GITLAB_PROJECTS_2", "42")
	gl := newGitLabTool()
	if got := strings.Join(gl.Projects(), " "); got != "group/auth 42" || len(gl.problems) != 1 {
		t.Fatalf("projects = %q, problems = %v", got, gl.problems)
	}

	out := ask(t, gl, `{"action":"search","project":"group/auth","text":"locked"}`)
	if !strings.Contains(out, "auth/login.go:11: \treturn errLocked") && !strings.Contains(out, "auth/login.go:11:") || strings.Contains(out, "S3CRET") || !strings.Contains(out, "1 match(es) in secret files are not shown") {
		t.Fatalf("search:\n%s", out)
	}
	out = ask(t, gl, `{"action":"file","project":"group/auth","path":"auth/login.go"}`)
	if strings.Contains(out, "S3CRET") || strings.Contains(out, "TOKEN-IN-FILE") || !strings.Contains(out, "auth/login.go:7: var after = 1") {
		t.Fatalf("file, with its line numbers:\n%s", out)
	}
	out = ask(t, gl, `{"action":"commits","project":"group/auth","since":"2026-01-17T00:00:00Z"}`)
	if !strings.Contains(out, "commit "+sha) || strings.Contains(out, "example.test") {
		t.Fatalf("commits:\n%s", out)
	}
	out = ask(t, gl, `{"action":"commit","project":"group/auth","sha":"`+sha+`"}`)
	if !strings.Contains(out, "+if u.Locked {") || strings.Contains(out, " same") || strings.Contains(out, "S3CRET") {
		t.Fatalf("commit:\n%s", out)
	}
	if out = ask(t, gl, `{"action":"merge_requests","project":"group/auth"}`); !strings.Contains(out, "!7 merged, merged 2026-01-30T10:00:00Z: Login rules") {
		t.Fatalf("merge requests:\n%s", out)
	}
	if out = ask(t, gl, `{"action":"merge_request","project":"group/auth","iid":7}`); !strings.Contains(out, "auth/login.go: +x") {
		t.Fatalf("merge request:\n%s", out)
	}
	if out = ask(t, gl, `{"action":"tree","project":"42"}`); !strings.Contains(out, "src/\n") {
		t.Fatalf("tree:\n%s", out)
	}
	for _, r := range *asked {
		want := "TOKEN-IN-FILE"
		if strings.Contains(r.URL.Path, "/42/") {
			want = "second-token"
		}
		if got := r.Header.Get("PRIVATE-TOKEN"); got != want {
			t.Errorf("%s got token %q", r.URL, got)
		}
	}

	before := len(*asked)
	for _, args := range []string{
		`{"action":"search","project":"other/private","text":"login"}`,
		`{"action":"search","text":"login"}`,
		`{"action":"file","project":"group/auth","path":"../other/file"}`,
		`{"action":"file","project":"group/auth","path":"deploy/.env.production"}`,
		`{"action":"file","project":"group/auth","path":"tls/server.key"}`,
		`{"action":"commit","project":"group/auth","sha":"../../users"}`,
		`{"action":"tree","project":"group/auth","ref":"a..b"}`,
		`{"action":"commits","project":"group/auth","since":"yesterday"}`,
		`{"action":"delete","project":"group/auth"}`,
	} {
		if _, err := gl.Execute(context.Background(), json.RawMessage(args)); err == nil {
			t.Errorf("allowed: %s", args)
		}
	}
	if len(*asked) != before {
		t.Errorf("%d refused calls reached the server", len(*asked)-before)
	}
}

func TestLokiQueriesAreEscapedAndLinesMasked(t *testing.T) {
	clearSources(t)
	srv, asked := sourceServer(t, map[string]string{
		"/loki/api/v1/labels": `{"data":["app","level"]}`,
		"/loki/api/v1/query_range": `{"data":{"resultType":"streams","result":[{"stream":{"app":"auth","secret_label":"x"},"values":[
			["1769846401000000000","login failed\nstatus=401 password=S3CRET LOKI-TOKEN jane@example.test",{"trace_id":"4bf92f3577b34da6a3ce929d0e0e4736"}],
			["1769846400000000000","login started"]]}]}}`,
	})
	t.Setenv("MINIG_LOKI_URL", srv.URL+"/")
	t.Setenv("MINIG_LOKI_AUTH", "Bearer LOKI-TOKEN")
	t.Setenv("MINIG_LOKI_TENANT", "team-a")
	l := newLGTMTool()
	if out := ask(t, l, `{"action":"labels"}`); !strings.HasSuffix(out, "app\nlevel\n") {
		t.Fatalf("labels: %q", out)
	}
	out := ask(t, l, `{"action":"logs","selector":{"app":"auth|gate.way","env":"a\"} or {x=\"y"},"contains":["a\"b.c"],"any":["401","locked"],"start":"2026-01-31T07:00:00Z","end":"2026-01-31T09:00:00+00:00"}`)
	r := (*asked)[1]
	want := `{app=~"auth|gate\\.way", env="a\"} or {x=\"y"} |~ "(?i)a\"b\\.c" |~ "(?i)(?:401|locked)"`
	if got := r.URL.Query().Get("query"); got != want {
		t.Fatalf("query\n got %s\nwant %s", got, want)
	}
	if r.Header.Get("X-Scope-OrgID") != "team-a" || r.Header.Get("Authorization") != "Bearer LOKI-TOKEN" || r.URL.Query().Get("start") != "1769842800000000000" {
		t.Fatalf("request: %v %v", r.Header, r.URL)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 3 || !strings.Contains(lines[1], "login started") || !strings.Contains(lines[2], "[app=auth] trace_id=4bf92f3577b34da6a3ce929d0e0e4736 login failed status=401 password=[masked]") {
		t.Fatalf("one line per entry, oldest first:\n%s", out)
	}
	if strings.Contains(out, "S3CRET") || strings.Contains(out, "LOKI-TOKEN") || strings.Contains(out, "jane") {
		t.Fatalf("a secret or an address is visible:\n%s", out)
	}
	before := len(*asked)
	for _, args := range []string{
		`{"action":"logs","selector":{}}`,
		`{"action":"logs","selector":{"app=\"x\"} or {y":"z"}}`,
		`{"action":"values","label":"../push"}`,
		`{"action":"logs","selector":{"app":"auth"},"start":"2026-01-01T00:00:00Z","end":"2026-01-31T00:00:00Z"}`,
		`{"action":"logs","selector":{"app":"auth"},"start":"08:00"}`,
		`{"action":"traces"}`,
		`{"action":"push"}`,
	} {
		if _, err := l.Execute(context.Background(), json.RawMessage(args)); err == nil {
			t.Errorf("allowed: %s", args)
		}
	}
	if len(*asked) != before {
		t.Error("a refused call reached the server")
	}
}

func TestGrafanaProxyTracesAndMetrics(t *testing.T) {
	clearSources(t)
	id := "4bf92f3577b34da6a3ce929d0e0e4736"
	proxy := "/grafana/api/datasources/proxy/uid/"
	srv, asked := sourceServer(t, map[string]string{
		"/grafana/api/datasources":      `[{"uid":"T1","name":"Tempo","type":"tempo"},{"uid":"M1","name":"Mimir A","type":"prometheus"},{"uid":"M2","name":"Mimir B","type":"prometheus"}]`,
		proxy + "T1/api/search":         `{"traces":[{"traceID":"` + id + `","rootServiceName":"gateway","rootTraceName":"POST /login","startTimeUnixNano":"1769846400000000000","durationMs":12}]}`,
		proxy + "T1/api/traces/" + id:   `{"batches":[{"resource":{"attributes":[{"key":"service.name","value":{"stringValue":"auth"}}]},"scopeSpans":[{"spans":[{"name":"validate","startTimeUnixNano":"1769846400000000000","endTimeUnixNano":"1769846400012000000","status":{"code":2,"message":"token=S3CRET99aa88bb77 rejected"},"attributes":[{"key":"http.response.status_code","value":{"intValue":"401"}},{"key":"http.request.header.cookie","value":{"stringValue":"sid=S3CRET"}}],"events":[{"name":"exception","attributes":[{"key":"exception.type","value":{"stringValue":"ClockSkew"}}]}]}]}]}]}`,
		proxy + "M2/api/v1/query_range": `{"data":{"result":[{"metric":{"job":"auth"},"values":[[1769846400,"1"],[1769846460,"9"],[1769846520,"3"]]}]}}`,
	})
	t.Setenv("MINIG_GRAFANA_URL", srv.URL+"/grafana")
	t.Setenv("MINIG_GRAFANA_TOKEN", "grafana-token")
	l := newLGTMTool()
	kinds, missing := l.Available(context.Background())
	if strings.Join(kinds, " ") != "tempo" || !strings.Contains(missing["mimir"], "MINIG_GRAFANA_MIMIR_UID") || !strings.Contains(missing["loki"], "no Loki data source") {
		t.Fatalf("kinds=%v missing=%v", kinds, missing)
	}
	if out := ask(t, l, `{"action":"traces"}`); !strings.Contains(out, "trace_id="+id+" gateway: POST /login, 12 ms") {
		t.Fatalf("traces:\n%s", out)
	}
	out := ask(t, l, `{"action":"trace","trace_id":"`+id+`"}`)
	if !strings.Contains(out, "[service=auth] validate, 12 ms, status=ERROR") || !strings.Contains(out, "http.response.status_code=401") || !strings.Contains(out, "exception.type=ClockSkew") || strings.Contains(out, "S3CRET") {
		t.Fatalf("trace:\n%s", out)
	}
	t.Setenv("MINIG_GRAFANA_MIMIR_UID", "M2")
	l = newLGTMTool()
	if out = ask(t, l, `{"action":"metrics","query":"rate(login_failures_total[5m])"}`); !strings.Contains(out, "{job=auth} first 1") || !strings.Contains(out, "highest 9 at 2026-01-31T08:01:00Z") {
		t.Fatalf("metrics:\n%s", out)
	}
	for _, r := range *asked {
		if r.Header.Get("Authorization") != "Bearer grafana-token" {
			t.Errorf("%s: wrong token", r.URL)
		}
	}
}

// A credential is never sent on to another host, and errors do not show it.
func TestCredentialsStayOnTheirHost(t *testing.T) {
	clearSources(t)
	reached := false
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
	defer other.Close()
	hop := httptest.NewServer(http.RedirectHandler(other.URL, http.StatusTemporaryRedirect))
	defer hop.Close()
	t.Setenv("MINIG_LOKI_URL", hop.URL)
	t.Setenv("MINIG_LOKI_AUTH", "Bearer LOKI-TOKEN")
	if _, err := newLGTMTool().Execute(context.Background(), json.RawMessage(`{"action":"labels"}`)); err == nil || reached || !strings.Contains(err.Error(), "redirects are not followed") {
		t.Fatalf("reached=%t err=%v", reached, err)
	}
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprintf(w, "bad header %s", r.Header.Get("Authorization"))
	}))
	defer failing.Close()
	t.Setenv("MINIG_LOKI_URL", failing.URL)
	if _, err := newLGTMTool().Execute(context.Background(), json.RawMessage(`{"action":"labels"}`)); err == nil || strings.Contains(err.Error(), "LOKI-TOKEN") {
		t.Fatalf("err=%v", err)
	}
	t.Setenv("MINIG_LOKI_URL", "http://user:S3CRET@127.0.0.1:1")
	if _, err := newLGTMTool().Execute(context.Background(), json.RawMessage(`{"action":"labels"}`)); err == nil || strings.Contains(err.Error(), "S3CRET") {
		t.Fatalf("err=%v", err)
	}
}
