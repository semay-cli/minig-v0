package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/semay-cli/minig-v0/internal/llm"
	"github.com/semay-cli/minig-v0/internal/tool/builtin"
)

// memoryDB is a small database that applies the filters it is given and
// records every request.
type memoryDB struct {
	fakeDB
	catalog *builtin.DBCatalog
	rows    map[string][]map[string]any
	asked   []builtin.DBQuery
}

func (m *memoryDB) Serves(string) bool { return false }

func (m *memoryDB) Catalog(context.Context) (*builtin.DBCatalog, error) { return m.catalog, nil }

func (m *memoryDB) ReadRows(_ context.Context, q builtin.DBQuery) (builtin.DBRows, error) {
	m.asked = append(m.asked, q)
	var match []map[string]any
	for _, row := range m.rows[q.Schema+"."+q.Table] {
		ok := true
		for _, f := range q.Filters {
			have := fmt.Sprint(row[f.Column])
			switch f.Operator {
			case "ILIKE":
				ok = ok && strings.Contains(strings.ToLower(have), strings.ToLower(strings.Trim(fmt.Sprint(f.Value), "%")))
			case "IN":
				ok = ok && slices.ContainsFunc(f.Value.([]any), func(v any) bool { return fmt.Sprint(v) == have })
			default:
				ok = ok && fmt.Sprint(f.Value) == have
			}
		}
		if ok {
			view := map[string]any{}
			for _, c := range q.Columns {
				view[c] = row[c]
			}
			match = append(match, view)
		}
	}
	from := min(q.Offset, len(match))
	to := min(from+q.Limit, len(match))
	return builtin.DBRows{Rows: match[from:to], HasMore: to < len(match), Query: "query { rows }", Variables: map[string]any{"table": q.Table}}, nil
}

func dbTable(name string, columns string, keys ...string) *builtin.DBTable {
	t := &builtin.DBTable{Schema: "iam", Name: name, Kind: "BASE TABLE"}
	for _, c := range strings.Fields(columns) {
		kind := "text"
		if c == "id" || strings.HasSuffix(c, "_id") {
			kind = "integer"
		}
		if c == "amount" {
			kind = "numeric"
		}
		t.Columns = append(t.Columns, builtin.DBColumn{Name: c, DataType: kind, PrimaryKey: c == "id"})
	}
	for _, k := range keys {
		column, target, _ := strings.Cut(k, ">")
		t.ForeignKeys = append(t.ForeignKeys, builtin.DBForeignKey{Column: column, RefSchema: "iam", RefTable: target, RefColumn: "id"})
	}
	return t
}

func accessDB() *memoryDB {
	n := func(v int) json.Number { return json.Number(fmt.Sprint(v)) }
	return &memoryDB{
		catalog: &builtin.DBCatalog{
			Operators: []string{"EQ", "ILIKE", "IN"},
			Tables: []*builtin.DBTable{
				dbTable("apps", "id name"),
				dbTable("users", "id username password app_id", "app_id>apps"),
				dbTable("roles", "id name app_id", "app_id>apps"),
				dbTable("groups", "id name"),
				dbTable("scopes", "id name"),
				dbTable("user_roles", "user_id role_id", "user_id>users", "role_id>roles"),
				dbTable("user_groups", "user_id group_id", "user_id>users", "group_id>groups"),
				dbTable("user_scopes", "user_id scope_id", "user_id>users", "scope_id>scopes"),
				dbTable("group_scopes", "group_id scope_id", "group_id>groups", "scope_id>scopes"),
				dbTable("jwt_salts", "id name value"),
				dbTable("payments", "id status amount"),
			},
		},
		rows: map[string][]map[string]any{
			"iam.users":        {{"id": n(1), "username": "superuser", "password": "hash-1", "app_id": n(1)}, {"id": n(2), "username": "clerk", "password": "hash-2", "app_id": n(1)}},
			"iam.roles":        {{"id": n(5), "name": "auditor", "app_id": n(1)}},
			"iam.groups":       {{"id": n(1), "name": "admins"}, {"id": n(2), "name": "superuser-like"}},
			"iam.scopes":       {{"id": n(1), "name": "read"}, {"id": n(2), "name": "write"}},
			"iam.user_groups":  {{"user_id": n(1), "group_id": n(1)}},
			"iam.user_scopes":  {{"user_id": n(1), "scope_id": n(1)}},
			"iam.group_scopes": {{"group_id": n(1), "scope_id": n(2)}, {"group_id": n(2), "scope_id": n(1)}},
			"iam.payments":     {{"id": n(1), "status": "paid", "amount": "0.10"}, {"id": n(2), "status": "paid", "amount": "0.20"}, {"id": n(3), "status": "open", "amount": "5"}},
		},
	}
}

func dataEngine(t *testing.T, db *memoryDB, replies ...string) (*Engine, *llm.MockProvider) {
	t.Helper()
	cfg, reg := setupTestEnv(t)
	if err := reg.Register(db); err != nil {
		t.Fatal(err)
	}
	mock := &llm.MockProvider{}
	for _, r := range replies {
		mock.Responses = append(mock.Responses, llm.ChatResponse{Content: r})
	}
	eng, err := NewEngine(cfg, mock, reg, nil)
	if err != nil {
		t.Fatal(err)
	}
	return eng, mock
}

// The request names no tool, table, or database. It took the postgres tool
// and a web search before.
func TestAQuestionAboutRecordsIsAnsweredFromTheDatabase(t *testing.T) {
	searches := noWeb(t)
	db := accessDB()
	eng, mock := dataEngine(t, db,
		`{"source":"records","tables":["iam.users","iam.roles","iam.groups","iam.scopes"]}`,
		`{"next":"find","text":"superuser"}`,
		`{"next":"related","from":"L1","tables":["iam.user_roles","iam.roles","iam.groups","iam.scopes"]}`,
		`{"next":"answer"}`,
		`{"summary":"The superuser is in one group.","tables":[{"columns":["L1.username"]}],"not_found":""}`,
	)
	res, err := eng.Run(context.Background(), "can you give me the superuser details, like roles, groups and scopes")
	if err != nil || res.Status != "completed" {
		t.Fatalf("%v %+v", err, res)
	}
	for _, want := range []string{
		"### Roles of users (through user roles)\n\nNone.",
		"### Groups of users (through user groups)\n\n| name |\n| --- |\n| admins |\n\n",
		"### Scopes of users (through user scopes)\n\n| name |\n| --- |\n| read |\n\n",
		"### Scopes of users (through user groups, groups, group scopes)\n\n| name |\n| --- |\n| write |\n\n",
		"users -(user_scopes)-> scopes -(group_scopes)-> groups",
		"Protected columns, not read: iam.users.password",
		"Source: the live database",
	} {
		if !strings.Contains(res.Answer, want) {
			t.Errorf("missing %q in:\n%s", want, res.Answer)
		}
	}
	if strings.Contains(res.Answer, "superuser-like") {
		t.Errorf("a group that only matches the word was shown as the user's:\n%s", res.Answer)
	}
	for _, q := range db.asked {
		for _, c := range q.Columns {
			if secretColumn.MatchString(c) {
				t.Errorf("a secret column was requested: %+v", q)
			}
		}
	}
	for _, r := range mock.Requests {
		if strings.Contains(r.Messages[1].Content, "hash-1") || strings.Contains(r.Messages[1].Content, "password") {
			t.Error("the model saw a protected column")
		}
	}
	for _, task := range res.Tasks {
		if len(task.ToolTrace) != 1 || strings.Contains(task.ToolTrace[0].Output, "admins") {
			t.Errorf("rows must stay out of the trace: %+v", task.ToolTrace)
		}
	}
	if len(*searches) != 0 {
		t.Errorf("nothing about the user's data may be searched on the web: %v", *searches)
	}
}

func TestOtherRequestsKeepTheirNormalPath(t *testing.T) {
	db := accessDB()
	eng, _ := dataEngine(t, db, `{"source":"other","tables":[]}`)
	ledger, err := eng.newLedger()
	if err != nil {
		t.Fatal(err)
	}
	if _, handled, err := eng.answerFromDatabase(context.Background(), ledger, "how does the users handler work", ""); handled || err != nil {
		t.Fatalf("handled=%t err=%v", handled, err)
	}
	// These never reach the model: no reply is queued.
	for _, request := range []string{"fix the users query", "Fetch https://example.test/users", "use read_range on version.txt"} {
		if _, handled, err := eng.answerFromDatabase(context.Background(), ledger, request, ""); handled || err != nil {
			t.Errorf("%q: handled=%t err=%v", request, handled, err)
		}
	}
	if len(db.asked) != 0 {
		t.Fatalf("rows were read: %+v", db.asked)
	}
}

func TestAskingWhichTablesExistListsThem(t *testing.T) {
	// The model may still pick a table; the list must not become its columns.
	eng, _ := dataEngine(t, accessDB(), `{"source":"overview","tables":["iam.apps"]}`)
	ledger, err := eng.newLedger()
	if err != nil {
		t.Fatal(err)
	}
	res, handled, err := eng.answerFromDatabase(context.Background(), ledger, "which tables are in iam?", "")
	if err != nil || !handled || !strings.Contains(res.Answer, "| iam | payments | base table | 3 |") || strings.Contains(res.Answer, "References") {
		t.Fatalf("handled=%t err=%v\n%s", handled, err, res.Answer)
	}
}

// Seen in a live run: the count was right, the model asked for it again, and
// the answer was marked unfinished. A chosen table that was never read still
// keeps the lookups going.
func TestARepeatedLookupEndsTheSearch(t *testing.T) {
	count := `{"next":"lookup","table":"iam.payments","columns":[],"filters":[],"group_by":["status"],"measures":[{"op":"count","column":""}],"order_by":[],"limit":100}`
	eng, _ := dataEngine(t, accessDB(), `{"source":"records","tables":["iam.payments"]}`, count, count,
		`{"summary":"Two are paid.","tables":[{"columns":["L1.status","L1.count"]}],"not_found":""}`)
	res, err := eng.Run(context.Background(), "how many payments for each status?")
	if err != nil || res.Status != "completed" || !strings.Contains(res.Answer, "### Payments by status\n\n| status | count |\n| --- | --- |\n| paid | 2 |\n| open | 1 |") {
		t.Fatalf("%v %s\n%s", err, res.Status, res.Answer)
	}

	eng, mock := dataEngine(t, accessDB(), `{"source":"records","tables":["iam.payments","iam.users"]}`, count, count,
		`{"next":"lookup","table":"iam.users","columns":["username"]}`, `{"next":"answer"}`, `{"summary":"Done.","tables":[],"not_found":""}`)
	if res, err = eng.Run(context.Background(), "how many payments and users?"); err != nil || len(res.Tasks) != 2 {
		t.Fatalf("%v %+v", err, res.Tasks)
	}
	if !strings.Contains(mock.Requests[3].Messages[1].Content, "You chose iam.users as needed") {
		t.Fatal("the unread table was not named")
	}
}

func testSession(t *testing.T, db *memoryDB, tables ...string) *dataSession {
	t.Helper()
	eng, _ := dataEngine(t, db)
	ledger, err := eng.newLedger()
	if err != nil {
		t.Fatal(err)
	}
	s := &dataSession{e: eng, db: db, ledger: ledger, catalog: db.catalog, seen: map[string]bool{}, hops: map[string]*lookup{}}
	s.describe(tables)
	return s
}

func runStep(t *testing.T, s *dataSession, raw string) (*lookup, error) {
	t.Helper()
	var step dataStep
	if err := json.Unmarshal([]byte(raw), &step); err != nil {
		t.Fatal(err)
	}
	l, err := s.run(context.Background(), step, false)
	if err == nil {
		s.lookups = append(s.lookups, l)
	}
	return l, err
}

func TestSecretsCannotBeReadFilteredOrSorted(t *testing.T) {
	db := accessDB()
	s := testSession(t, db, "iam.users", "iam.jwt_salts")
	if text := s.structureText(); strings.Contains(text, "password") || strings.Contains(text, "jwt_salts") {
		t.Fatalf("structure shows a secret:\n%s", text)
	}
	for _, raw := range []string{
		`{"table":"iam.users","columns":["password"]}`,
		`{"table":"iam.users","columns":["id"],"filters":[{"column":"password","operator":"ILIKE","values":["h%"]}]}`,
		`{"table":"iam.users","columns":["id"],"order_by":[{"column":"password","direction":"ASC"}]}`,
		`{"table":"iam.users","group_by":["password"],"measures":[{"op":"count"}]}`,
		`{"table":"iam.users","measures":[{"op":"min","column":"password"}]}`,
		`{"table":"iam.jwt_salts","columns":["value"]}`,
	} {
		if _, err := runStep(t, s, raw); err == nil {
			t.Errorf("allowed: %s", raw)
		}
	}
	if len(db.asked) != 0 {
		t.Fatalf("a refused lookup reached the database: %+v", db.asked)
	}
	for _, name := range []string{"password", "passwordHash", "access_token", "api_key", "salt", "otp"} {
		if !secretColumn.MatchString(name) {
			t.Errorf("%s is not protected", name)
		}
	}
	for _, name := range []string{"username", "passport_no", "description", "shipping_id", "hashtag"} {
		if secretColumn.MatchString(name) {
			t.Errorf("%s is wrongly protected", name)
		}
	}
}

// A staging table can keep a whole user, password included, in one document.
func TestSecretsInsideDocumentsAreHidden(t *testing.T) {
	db := accessDB()
	staging := dbTable("user_staging", "id payload note raw")
	staging.Columns[1].DataType, staging.Columns[3].DataType = "jsonb", "jsonb"
	db.catalog.Tables = append(db.catalog.Tables, staging)
	db.rows["iam.user_staging"] = []map[string]any{{
		"id":      json.Number("1"),
		"payload": map[string]any{"email": "a@example.test", "password": "S3CRET", "more": []any{map[string]any{"apiKey": "S3CRET", "size": json.Number("12")}}},
		"note":    `{"user":{"name":"ann","passwordHash":"S3CRET","copy":"{\"token\":\"S3CRET\"}"}}`,
		"raw":     `"{\"secret\":\"S3CRET\",\"city\":\"Addis\"}"`,
	}, {
		"id": json.Number("2"), "payload": "eyJwYXNzd29yZCI6", "note": `{"password":"S3CRET`, "raw": nil,
	}, {
		"id": json.Number("3"), "payload": `"plain"`, "note": "[draft] call back", "raw": nil,
	}}
	s := testSession(t, db, "iam.user_staging")
	l, err := runStep(t, s, `{"table":"iam.user_staging"}`)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.find(context.Background(), "ann"); err != nil {
		t.Fatal(err)
	}
	text := s.lookupText() + s.table("", l.refs())
	if strings.Contains(text, "S3CRET") || strings.Contains(text, "eyJw") {
		t.Fatalf("a secret is visible:\n%s", text)
	}
	for _, want := range []string{"a@example.test", `"size":12`, "ann", "Addis", "plain", "[draft] call back", hiddenValue} {
		if !strings.Contains(text, want) {
			t.Errorf("%q is missing:\n%s", want, text)
		}
	}
	if _, err := runStep(t, s, `{"table":"iam.user_staging","filters":[{"column":"payload","operator":"EQ","values":["x"]}]}`); err == nil {
		t.Error("a document must not be used in a filter")
	}
}

func TestRoutesComeFromKeysAndLinkNames(t *testing.T) {
	db := accessDB()
	s := testSession(t, db)
	get := func(from, to string) string {
		routes, _ := s.routes(db.catalog.Table("iam."+from), db.catalog.Table("iam."+to))
		var out []string
		for _, r := range routes {
			out = append(out, fmt.Sprintf("%d %s", r.means, routeText(db.catalog.Table("iam."+from), r.hops)))
		}
		return strings.Join(out, "\n")
	}
	// Both are in the same app; that gives a user no role.
	if got := get("users", "roles"); got != fmt.Sprintf("%d users -(user_roles)-> roles", belongs) {
		t.Errorf("users to roles:\n%s", got)
	}
	if got := get("scopes", "users"); !strings.Contains(got, fmt.Sprintf("%d scopes -(group_scopes)-> groups -(user_groups)-> users", belongs)) {
		t.Errorf("who has a scope:\n%s", got)
	}
	if got := get("users", "groups"); !strings.Contains(got, fmt.Sprintf("%d users -(user_scopes)-> scopes", overlap)) {
		t.Errorf("a shared scope is not membership:\n%s", got)
	}
	db.catalog.Table("iam.group_scopes").Name = "grants"
	if got := get("users", "scopes"); !strings.Contains(got, fmt.Sprintf("%d users -(user_groups)-> groups -(grants)-> scopes", unclear)) {
		t.Errorf("a name that says nothing settles nothing:\n%s", got)
	}
}

func TestCountsAndTotalsAreExact(t *testing.T) {
	s := testSession(t, accessDB(), "iam.payments")
	l, err := runStep(t, s, `{"table":"iam.payments","group_by":["status"],"measures":[{"op":"count"},{"op":"sum","column":"amount"}],"order_by":[{"column":"sum_amount","direction":"DESC"}]}`)
	if err != nil {
		t.Fatal(err)
	}
	if got := s.table("", l.refs()); got != "| status | count | sum amount |\n| --- | --- | --- |\n| open | 1 | 5 |\n| paid | 2 | 0.3 |\n" {
		t.Fatalf("summary:\n%s", got)
	}
	l, err = runStep(t, s, `{"table":"iam.payments","filters":[{"column":"status","operator":"EQ","values":["none"]}],"measures":[{"op":"count"}]}`)
	if err != nil || fmt.Sprint(l.rows[0]["count"]) != "0" {
		t.Fatalf("no match is a count of 0: %+v %v", l, err)
	}
	// Seen in a live run: an order by a column the summary does not have
	// refused the count. It is ignored, and the limit must not cut groups.
	l, err = runStep(t, s, `{"table":"iam.payments","group_by":["status"],"measures":[{"op":"count"}],"order_by":[{"column":"id","direction":"ASC"}],"limit":1}`)
	if err != nil || len(l.rows) != 2 {
		t.Fatalf("groups = %+v, err = %v", l, err)
	}
	if _, err := runStep(t, s, `{"table":"iam.payments","measures":[{"op":"sum","column":"status"}]}`); err == nil {
		t.Fatal("text cannot be added up")
	}
}

func TestTablesJoinOnlyRelatedRows(t *testing.T) {
	s := testSession(t, accessDB(), "iam.users", "iam.groups", "iam.payments")
	for _, raw := range []string{
		`{"table":"iam.users","columns":["username"]}`,
		`{"table":"iam.payments","columns":["status"]}`,
	} {
		if _, err := runStep(t, s, raw); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.related(context.Background(), "L1", []string{"iam.groups"}); err != nil {
		t.Fatal(err)
	}
	groups := s.lookups[len(s.lookups)-1]
	got := s.table("", []string{"L1.username", groups.id + ".name", "L2.status"})
	if got != "| username | name |\n| --- | --- |\n| superuser | admins |\n| clerk | - |\n" {
		t.Fatalf("joined:\n%s", got)
	}
	if _, err := runStep(t, s, `{"table":"iam.users","columns":["username"]}`); !errors.Is(err, errRepeated) {
		t.Fatalf("repeat: %v", err)
	}
}

// Seen in a live run: the model picked unrelated tables, and "not found" was
// reported after searching only those.
func TestFindSearchesTheWholeDatabaseBeforeItGivesUp(t *testing.T) {
	db := accessDB()
	s := testSession(t, db, "iam.payments")
	if err := s.find(context.Background(), "SuperUser"); err != nil {
		t.Fatal(err)
	}
	if len(s.lookups) != 2 || s.lookups[0].table.Name != "users" || !slices.Contains(s.described, s.lookups[0].table) {
		t.Fatalf("lookups = %+v", s.lookups)
	}
	if err := s.find(context.Background(), "zzqqxx"); err != nil {
		t.Fatal(err)
	}
	if len(s.misses) != 1 || !strings.Contains(s.misses[0], `contains "zzqqxx"`) || strings.Contains(s.misses[0], "not searched") {
		t.Fatalf("misses = %v", s.misses)
	}
	for _, q := range db.asked {
		if q.Table == "jwt_salts" || slices.Contains(q.Columns, "password") || q.Filters[0].Column == "password" {
			t.Errorf("the search touched a secret: %+v", q)
		}
	}
}

// Long results are read page by page, and a result that was cut says so.
func TestPagingAndPartialResults(t *testing.T) {
	db := accessDB()
	db.rows["iam.payments"] = nil
	for i := 1; i <= 250; i++ {
		db.rows["iam.payments"] = append(db.rows["iam.payments"], map[string]any{"id": json.Number(fmt.Sprint(i)), "status": "paid", "amount": "1"})
	}
	s := testSession(t, db, "iam.payments")
	l, err := runStep(t, s, `{"table":"iam.payments","measures":[{"op":"count"}]}`)
	if err != nil || fmt.Sprint(l.rows[0]["count"]) != "250" || l.more || len(db.asked) != 3 {
		t.Fatalf("count=%v more=%t requests=%d err=%v", l.rows, l.more, len(db.asked), err)
	}
	if l, err = runStep(t, s, `{"table":"iam.payments","columns":["status"]}`); err != nil || !l.more {
		t.Fatalf("a cut result must be marked: more=%t %v", l.more, err)
	}
	if l, err = runStep(t, s, `{"table":"iam.payments","columns":["status"],"order_by":[{"column":"id","direction":"DESC"}],"limit":5}`); err != nil || l.more || len(l.rows) != 5 {
		t.Fatalf("the latest 5 is complete with 5: %d %t %v", len(l.rows), l.more, err)
	}
}

// llama.cpp writes keys in schema order. With sorted keys a lookup began with
// "columns", so a reply that began with "next" could never be a lookup.
func TestEveryStepBeginsWithNext(t *testing.T) {
	s := testSession(t, accessDB(), "iam.users")
	format := string(s.stepFormat())
	if n := strings.Count(format, `"properties":{"next":`); n != 5 {
		t.Fatalf("%d of 5 steps begin with next:\n%s", n, format)
	}
}
