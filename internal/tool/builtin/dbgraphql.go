package builtin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/semay-cli/minig-v0/internal/auth"
	"github.com/semay-cli/minig-v0/internal/tlsconf"
)

// dbGraphQLTool reads the live database service over GraphQL. The endpoint
// and the Authorization header come from the environment, never from the
// model, so a prompt cannot point the credential at another host and the
// credential never appears in a prompt, a trace, or a log. Queries are
// generated from the service's own introspected schema. It only reads.

const (
	defaultDBEndpoint = "http://localhost:9500"
	// defaultDBAuth is sent until MINIG_DB_GRAPHQL_AUTH holds the real value.
	defaultDBAuth = "{PlaceHolder}"
	maxDBRows     = 50
	defaultDBRows = 10
)

type dbGraphQLTool struct {
	endpoint string
	auth     string
	client   *http.Client
	// tokens, when set, gets the bearer token from Keycloak with the client
	// credentials grant instead of the fixed auth header.
	tokens    tokenSource
	configErr error

	mu     sync.Mutex
	url    string // the URL that answered GraphQL
	schema *gqlSchema
}

// newDBGraphQLTool reads the configuration. It returns nil when
// MINIG_DB_GRAPHQL_URL=off.
func newDBGraphQLTool() *dbGraphQLTool {
	endpoint := strings.TrimSpace(os.Getenv("MINIG_DB_GRAPHQL_URL"))
	if strings.EqualFold(endpoint, "off") {
		return nil
	}
	if endpoint == "" {
		endpoint = defaultDBEndpoint
	}
	auth := strings.TrimSpace(os.Getenv("MINIG_DB_GRAPHQL_AUTH"))
	if auth == "" {
		auth = defaultDBAuth
	}
	t := &dbGraphQLTool{endpoint: endpoint, auth: auth}
	client, err := tlsconf.Client(tlsconf.DBGraphQL, 30*time.Second, true)
	if err != nil {
		t.configErr = fmt.Errorf("database service: %w", err)
		return t
	}
	t.client = client
	t.tokens, t.configErr = dbTokenSource()
	return t
}

// tokenSource is auth.ClientCredentials.
type tokenSource interface {
	Token(ctx context.Context) (string, error)
	Invalidate(token string)
	Current() string
}

var (
	tokenSourcesMu sync.Mutex
	tokenSources   = map[string]*auth.ClientCredentials{}
)

// dbTokenSource reads the client credentials settings. It is nil when none
// are set; the tool is rebuilt for each prompt, so one source per client is
// kept for the whole process and its token is reused until it expires.
func dbTokenSource() (tokenSource, error) {
	cc := &auth.ClientCredentials{
		TokenURL:          strings.TrimSpace(os.Getenv("MINIG_DB_GRAPHQL_TOKEN_URL")),
		ClientID:          strings.TrimSpace(os.Getenv("MINIG_DB_GRAPHQL_CLIENT_ID")),
		ClientSecret:      strings.TrimSpace(os.Getenv("MINIG_DB_GRAPHQL_CLIENT_SECRET")),
		Scope:             strings.TrimSpace(os.Getenv("MINIG_DB_GRAPHQL_SCOPE")),
		AllowInsecureHTTP: strings.EqualFold(strings.TrimSpace(os.Getenv("MINIG_DB_GRAPHQL_ALLOW_INSECURE_HTTP")), "true"),
	}
	if file := strings.TrimSpace(os.Getenv("MINIG_DB_GRAPHQL_CLIENT_SECRET_FILE")); file != "" && cc.ClientSecret == "" {
		raw, err := os.ReadFile(file)
		if err != nil {
			return nil, fmt.Errorf("read MINIG_DB_GRAPHQL_CLIENT_SECRET_FILE: %w", err)
		}
		cc.ClientSecret = strings.TrimSpace(string(raw))
	}
	if cc.TokenURL == "" && cc.ClientID == "" && cc.ClientSecret == "" {
		return nil, nil
	}
	// The token endpoint belongs to this connection, so it shares its TLS
	// settings (MINIG_DB_GRAPHQL_TLS_*).
	client, err := tlsconf.Client(tlsconf.DBGraphQL, 15*time.Second, true)
	if err != nil {
		return nil, fmt.Errorf("database service login: %w", err)
	}
	cc.HTTPClient = client
	if err := cc.Check(); err != nil {
		return nil, fmt.Errorf("database service login: %w (settings MINIG_DB_GRAPHQL_TOKEN_URL, MINIG_DB_GRAPHQL_CLIENT_ID, MINIG_DB_GRAPHQL_CLIENT_SECRET)", err)
	}
	skip, _ := tlsconf.SkipVerify(tlsconf.DBGraphQL)
	ca := os.Getenv("MINIG_DB_GRAPHQL_TLS_CA_FILE") + "|" + os.Getenv("MINIG_TLS_CA_FILE")
	key := strings.Join([]string{cc.TokenURL, cc.ClientID, cc.ClientSecret, cc.Scope, strconv.FormatBool(skip), ca}, "\x00")
	tokenSourcesMu.Lock()
	defer tokenSourcesMu.Unlock()
	if kept := tokenSources[key]; kept != nil {
		return kept, nil
	}
	tokenSources[key] = cc
	return cc, nil
}

func (t *dbGraphQLTool) Name() string               { return "db_graphql" }
func (t *dbGraphQLTool) ReadOnly() bool             { return true }
func (t *dbGraphQLTool) MaxDuration() time.Duration { return 60 * time.Second }
func (t *dbGraphQLTool) Description() string {
	return "Read the live database through its GraphQL service (endpoint and credentials are preconfigured). action=schemas lists database schemas and tables; describe shows one table's columns, keys and foreign keys; rows reads a few rows with filters; introspect lists the service's GraphQL operations; call generates a query for any operation (field + args); query runs your own read-only query."
}

func (t *dbGraphQLTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"action": {"type": "string", "enum": ["schemas","describe","rows","introspect","call","query"], "description": "Default schemas"},
			"refresh": {"type": "boolean", "description": "For schemas: reread the database instead of the service's cached list, for example after a migration"},
			"schema": {"type": "string", "description": "Database schema, for describe and rows; filters the list for schemas"},
			"table": {"type": "string", "description": "Table name, for describe and rows"},
			"columns": {"type": "array", "items": {"type": "string"}, "description": "Columns for rows (default all)"},
			"filters": {"type": "array", "items": {"type": "object"}, "description": "For rows: [{\"column\":\"id\",\"operator\":\"EQ\",\"value\":1}]"},
			"order_by": {"type": "array", "items": {"type": "object"}, "description": "For rows: [{\"column\":\"id\",\"direction\":\"DESC\"}]"},
			"limit": {"type": "integer", "description": "Rows to return (default 10, max 50)"},
			"offset": {"type": "integer"},
			"field": {"type": "string", "description": "For call: the operation name from introspect"},
			"args": {"type": "object", "description": "For call: the operation's arguments"},
			"query": {"type": "string", "description": "For query: a read-only GraphQL document"},
			"variables": {"type": "object", "description": "For query: its variables"}
		}
	}`)
}

func (t *dbGraphQLTool) Execute(ctx context.Context, rawArgs json.RawMessage) (string, error) {
	out, err := t.run(ctx, rawArgs)
	if err != nil {
		return "", errors.New(t.redact(err.Error()))
	}
	return t.redact(out), nil
}

func (t *dbGraphQLTool) run(ctx context.Context, rawArgs json.RawMessage) (string, error) {
	var a struct {
		Action    string           `json:"action"`
		Refresh   bool             `json:"refresh"`
		Schema    string           `json:"schema"`
		Table     string           `json:"table"`
		Columns   []string         `json:"columns"`
		Filters   []map[string]any `json:"filters"`
		OrderBy   []map[string]any `json:"order_by"`
		Limit     int              `json:"limit"`
		Offset    int              `json:"offset"`
		Field     string           `json:"field"`
		Args      map[string]any   `json:"args"`
		Query     string           `json:"query"`
		Variables map[string]any   `json:"variables"`
	}
	if len(rawArgs) > 0 {
		if err := json.Unmarshal(rawArgs, &a); err != nil {
			return "", fmt.Errorf("parse db_graphql arguments: %w", err)
		}
	}
	if s, tbl, ok := strings.Cut(a.Table, "."); ok && (a.Schema == "" || a.Schema == s) {
		a.Schema, a.Table = s, tbl
	}
	action := strings.ToLower(strings.TrimSpace(a.Action))
	if action == "" {
		action = "schemas"
	}
	if action == "query" {
		if err := readOnlyDocument(a.Query); err != nil {
			return "", err
		}
		data, err := t.post(ctx, a.Query, a.Variables)
		if err != nil {
			return "", err
		}
		return string(data), nil
	}

	sch, err := t.loadSchema(ctx)
	if err != nil {
		return "", err
	}
	switch action {
	case "introspect":
		return strings.TrimSpace(strings.TrimSuffix(summarizeSchema(sch, ""), "Use type=<Name> to see one type in full.\n")), nil
	case "schemas":
		var args map[string]any
		if a.Refresh {
			args = map[string]any{"refresh": true}
		}
		data, err := t.call(ctx, sch, "schemas", args, 2)
		if err != nil {
			return "", err
		}
		return formatDBSchemas(data, a.Schema), nil
	case "describe":
		if a.Schema == "" || a.Table == "" {
			return "", errors.New("schema and table are required for describe; action=schemas lists them")
		}
		data, err := t.call(ctx, sch, "table", map[string]any{"schema": a.Schema, "name": a.Table}, 2)
		if err != nil {
			return "", err
		}
		if string(bytes.TrimSpace(data)) == "null" {
			return "", fmt.Errorf("no table %s.%s; action=schemas lists the tables that exist", a.Schema, a.Table)
		}
		return formatDBTable(data), nil
	case "rows":
		if a.Schema == "" || a.Table == "" {
			return "", errors.New("schema and table are required for rows; action=schemas lists them")
		}
		if a.Limit <= 0 {
			a.Limit = defaultDBRows
		}
		args := map[string]any{"schema": a.Schema, "table": a.Table, "limit": min(a.Limit, maxDBRows)}
		if a.Offset > 0 {
			args["offset"] = a.Offset
		}
		if len(a.Columns) > 0 {
			args["columns"] = a.Columns
		}
		if len(a.Filters) > 0 {
			args["filters"] = upperKey(a.Filters, "operator")
		}
		if len(a.OrderBy) > 0 {
			args["orderBy"] = upperKey(a.OrderBy, "direction")
		}
		data, err := t.call(ctx, sch, "rows", args, 3)
		if err != nil {
			return "", err
		}
		return formatDBRows(data), nil
	case "call":
		if strings.TrimSpace(a.Field) == "" {
			return "", errors.New("field is required for call; action=introspect lists the operations")
		}
		data, err := t.call(ctx, sch, strings.TrimSpace(a.Field), a.Args, 3)
		return string(data), err
	}
	return "", fmt.Errorf("unknown action %q (schemas, describe, rows, introspect, call, query)", a.Action)
}

// upperKey upper-cases one enum value (EQ, DESC) in each item.
func upperKey(items []map[string]any, key string) []map[string]any {
	for _, it := range items {
		if s, ok := it[key].(string); ok {
			it[key] = strings.ToUpper(strings.TrimSpace(s))
		}
	}
	return items
}

func (t *dbGraphQLTool) redact(s string) string {
	if t.tokens != nil {
		if tok := t.tokens.Current(); len(tok) >= 4 {
			s = strings.ReplaceAll(s, tok, "[redacted]")
		}
	}
	if t.auth == defaultDBAuth || len(t.auth) < 4 {
		return s
	}
	s = strings.ReplaceAll(s, t.auth, "[redacted]")
	// A service may echo only the token after "Bearer ".
	if _, token, ok := strings.Cut(t.auth, " "); ok && len(token) >= 4 {
		s = strings.ReplaceAll(s, token, "[redacted]")
	}
	return s
}

// call generates the query for one root operation and returns its value.
func (t *dbGraphQLTool) call(ctx context.Context, sch *gqlSchema, field string, args map[string]any, depth int) (json.RawMessage, error) {
	query, err := generateQuery(sch, field, args, depth)
	if err != nil {
		return nil, err
	}
	data, err := t.post(ctx, query, args)
	if err != nil {
		return nil, err
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("unexpected response: %w", err)
	}
	return doc[field], nil
}

func (t *dbGraphQLTool) loadSchema(ctx context.Context) (*gqlSchema, error) {
	t.mu.Lock()
	cached := t.schema
	t.mu.Unlock()
	if cached != nil {
		return cached, nil
	}
	data, err := t.post(ctx, introspectionQuery, nil)
	if err != nil {
		return nil, err
	}
	var doc struct {
		Schema *gqlSchema `json:"__schema"`
	}
	if err := json.Unmarshal(data, &doc); err != nil || doc.Schema == nil {
		return nil, errors.New("the database service returned no GraphQL schema")
	}
	t.mu.Lock()
	t.schema = doc.Schema
	t.mu.Unlock()
	return doc.Schema, nil
}

// candidates are the URLs to try. A configured origin without a path may
// serve GraphQL at /graphql.
func (t *dbGraphQLTool) candidates() ([]string, error) {
	t.mu.Lock()
	known := t.url
	t.mu.Unlock()
	if known != "" {
		return []string{known}, nil
	}
	u, err := url.Parse(t.endpoint)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, errors.New("MINIG_DB_GRAPHQL_URL must be an http(s) URL")
	}
	out := []string{u.String()}
	if strings.Trim(u.Path, "/") == "" {
		withPath := *u
		withPath.Path = "/graphql"
		out = append(out, withPath.String())
	}
	return out, nil
}

// post sends one request and returns its "data".
func (t *dbGraphQLTool) post(ctx context.Context, query string, vars map[string]any) (json.RawMessage, error) {
	urls, err := t.candidates()
	if err != nil {
		return nil, err
	}
	payload := map[string]any{"query": query}
	if len(vars) > 0 {
		payload["variables"] = vars
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	var lastErr error
	for _, target := range urls {
		status, raw, err := t.send(ctx, target, body)
		if err != nil {
			return nil, err
		}
		if status == http.StatusUnauthorized && t.tokens != nil {
			// The token may have been revoked or signed with a rotated key:
			// get a new one and try once more.
			if status, raw, err = t.send(ctx, target, body, true); err != nil {
				return nil, err
			}
		}
		switch {
		case (status == http.StatusUnauthorized || status == http.StatusForbidden) && t.tokens != nil:
			return nil, fmt.Errorf("the database service refused the access token from MINIG_DB_GRAPHQL_TOKEN_URL (HTTP %d); check that client %q has the roles and audience the service requires", status, os.Getenv("MINIG_DB_GRAPHQL_CLIENT_ID"))
		case status == http.StatusUnauthorized || status == http.StatusForbidden:
			return nil, fmt.Errorf("the database service refused the Authorization header (HTTP %d); set MINIG_DB_GRAPHQL_AUTH to the full header value, or MINIG_DB_GRAPHQL_TOKEN_URL, MINIG_DB_GRAPHQL_CLIENT_ID and MINIG_DB_GRAPHQL_CLIENT_SECRET to get tokens from Keycloak", status)
		case status == http.StatusNotFound || status == http.StatusMethodNotAllowed:
			lastErr = fmt.Errorf("no GraphQL endpoint at %s (HTTP %d)", target, status)
			continue
		case status >= 300 && status < 400:
			return nil, fmt.Errorf("the database service redirected (HTTP %d); redirects are not followed so the credential stays on the configured host", status)
		}
		var doc struct {
			Data   json.RawMessage            `json:"data"`
			Errors []struct{ Message string } `json:"errors"`
		}
		if err := json.Unmarshal(raw, &doc); err != nil {
			lastErr = fmt.Errorf("%s did not answer with GraphQL JSON (HTTP %d): %s", target, status, clipText(string(raw), 200))
			continue
		}
		if len(doc.Errors) > 0 {
			var msgs []string
			for _, e := range doc.Errors {
				msgs = append(msgs, e.Message)
			}
			return nil, errors.New("graphql error: " + clipText(strings.Join(msgs, "; "), 500))
		}
		if status >= 400 {
			return nil, fmt.Errorf("the database service returned HTTP %d: %s", status, clipText(string(raw), 200))
		}
		if len(doc.Data) == 0 {
			lastErr = fmt.Errorf("%s answered without GraphQL data", target)
			continue
		}
		t.mu.Lock()
		t.url = target
		t.mu.Unlock()
		return doc.Data, nil
	}
	return nil, lastErr
}

// send posts one request. With fresh set, the kept access token is dropped
// first, so a new one is fetched.
func (t *dbGraphQLTool) send(ctx context.Context, target string, body []byte, fresh ...bool) (int, []byte, error) {
	if t.configErr != nil {
		return 0, nil, t.configErr
	}
	header := t.auth
	if t.tokens != nil {
		if len(fresh) > 0 && fresh[0] {
			t.tokens.Invalidate(t.tokens.Current())
		}
		token, err := t.tokens.Token(ctx)
		if err != nil {
			return 0, nil, fmt.Errorf("database service login: %w", err)
		}
		header = "Bearer " + token
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", header)
	client := t.client
	if client == nil {
		c, err := tlsconf.Client(tlsconf.DBGraphQL, 30*time.Second, true)
		if err != nil {
			return 0, nil, err
		}
		client = c
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("the database service is not reachable: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	return resp.StatusCode, raw, err
}

// generateQuery writes a query for one root field from the introspected
// schema: typed variables for its arguments and a selection of every scalar
// down to depth. A field or argument the service does not have is an error
// that names the ones it does have.
func generateQuery(sch *gqlSchema, field string, args map[string]any, depth int) (string, error) {
	byName := map[string]*gqlType{}
	for i := range sch.Types {
		byName[sch.Types[i].Name] = &sch.Types[i]
	}
	var root *gqlType
	if sch.QueryType != nil {
		root = byName[sch.QueryType.Name]
	}
	if root == nil {
		return "", errors.New("the service has no query type")
	}
	var f *gqlField
	var names []string
	for i := range root.Fields {
		names = append(names, root.Fields[i].Name)
		if root.Fields[i].Name == field {
			f = &root.Fields[i]
		}
	}
	if f == nil {
		return "", fmt.Errorf("the service has no query %q; it has: %s", field, strings.Join(names, ", "))
	}
	known := map[string]bool{}
	var decl, pass, argNames []string
	for _, arg := range f.Args {
		known[arg.Name] = true
		argNames = append(argNames, arg.Name+": "+arg.Type.String())
		if _, given := args[arg.Name]; given {
			decl = append(decl, "$"+arg.Name+": "+arg.Type.String())
			pass = append(pass, arg.Name+": $"+arg.Name)
		} else if arg.Type != nil && arg.Type.Kind == "NON_NULL" {
			return "", fmt.Errorf("%s needs argument %s: %s", field, arg.Name, arg.Type.String())
		}
	}
	var unknown []string
	for name := range args {
		if !known[name] {
			unknown = append(unknown, name)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return "", fmt.Errorf("%s has no argument %s; it takes: %s", field, strings.Join(unknown, ", "), strings.Join(argNames, ", "))
	}
	var b strings.Builder
	b.WriteString("query")
	if len(decl) > 0 {
		b.WriteString("(" + strings.Join(decl, ", ") + ")")
	}
	b.WriteString(" { " + field)
	if len(pass) > 0 {
		b.WriteString("(" + strings.Join(pass, ", ") + ")")
	}
	if sel := selection(byName, f.Type.base(), depth); sel != "" {
		b.WriteString(" " + sel)
	} else if base := f.Type.base(); base != nil && base.Kind != "SCALAR" && base.Kind != "ENUM" {
		return "", fmt.Errorf("cannot select fields of %s automatically; use action=query", field)
	}
	b.WriteString(" }")
	return b.String(), nil
}

func selection(byName map[string]*gqlType, ref *gqlTypeRef, depth int) string {
	if ref == nil || depth <= 0 {
		return ""
	}
	t := byName[ref.Name]
	if t == nil || len(t.Fields) == 0 {
		return ""
	}
	var parts []string
	for _, f := range t.Fields {
		required := false
		for _, a := range f.Args {
			required = required || (a.Type != nil && a.Type.Kind == "NON_NULL")
		}
		base := f.Type.base()
		if required || base == nil {
			continue
		}
		if base.Kind == "SCALAR" || base.Kind == "ENUM" {
			parts = append(parts, f.Name)
		} else if sub := selection(byName, base, depth-1); sub != "" {
			parts = append(parts, f.Name+" "+sub)
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return "{ " + strings.Join(parts, " ") + " }"
}

var (
	gqlNoise     = regexp.MustCompile(`(?s)""".*?"""|"(?:\\.|[^"\\])*"|#[^\n]*`)
	gqlOperation = regexp.MustCompile(`^(?:mutation|subscription)\b`)
)

// readOnlyDocument rejects a document that holds a mutation or subscription
// anywhere, not only at its start.
func readOnlyDocument(q string) error {
	if strings.TrimSpace(q) == "" {
		return errors.New("query must not be empty")
	}
	clean := gqlNoise.ReplaceAllString(q, " ")
	depth, wordStart := 0, true
	for i := 0; i < len(clean); i++ {
		ch := clean[i]
		switch ch {
		case '{', '(':
			depth++
		case '}', ')':
			depth--
		default:
			if depth == 0 && wordStart && gqlOperation.MatchString(clean[i:]) {
				// "query mutation {...}" only names a query.
				before := strings.Fields(clean[:i])
				if len(before) == 0 || before[len(before)-1] != "query" {
					return errors.New("db_graphql only reads: mutations and subscriptions are not allowed")
				}
			}
		}
		wordStart = !(ch == '_' || ch == '$' || ch == '@' || ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9')
	}
	return nil
}

// --- compact output ---
// Each formatter falls back to the raw JSON when the service's shape differs.

func formatDBSchemas(data json.RawMessage, only string) string {
	var schemas []struct {
		Name   string `json:"name"`
		Tables []struct {
			Name string `json:"name"`
			Kind string `json:"kind"`
		} `json:"tables"`
	}
	if json.Unmarshal(data, &schemas) != nil || (len(schemas) > 0 && schemas[0].Name == "") {
		return string(data)
	}
	var b strings.Builder
	for _, s := range schemas {
		if only != "" && s.Name != only {
			continue
		}
		var names []string
		for _, t := range s.Tables {
			n := t.Name
			if t.Kind != "" && t.Kind != "BASE TABLE" {
				n += " (" + strings.ToLower(t.Kind) + ")"
			}
			names = append(names, n)
		}
		fmt.Fprintf(&b, "%s (%d tables): %s\n", s.Name, len(s.Tables), strings.Join(names, ", "))
	}
	if b.Len() == 0 {
		if only != "" {
			return "no schema named " + only
		}
		return "the database has no schemas"
	}
	return b.String()
}

func formatDBTable(data json.RawMessage) string {
	var t struct {
		Schema, Name, Kind string
		Columns            []struct {
			Name       string
			DataType   string
			Nullable   bool
			PrimaryKey bool
		}
		ForeignKeys []struct {
			ColumnName, ReferencedSchema, ReferencedTable, ReferencedColumn string
		}
	}
	if json.Unmarshal(data, &t) != nil || len(t.Columns) == 0 {
		return string(data)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s.%s (%s)\n", t.Schema, t.Name, t.Kind)
	for _, c := range t.Columns {
		line := "  " + c.Name + " " + c.DataType
		if c.PrimaryKey {
			line += " primary_key"
		}
		if !c.Nullable {
			line += " not_null"
		}
		b.WriteString(line + "\n")
	}
	seen := map[string]bool{}
	for _, fk := range t.ForeignKeys {
		line := fmt.Sprintf("  foreign_key %s -> %s.%s.%s\n", fk.ColumnName, fk.ReferencedSchema, fk.ReferencedTable, fk.ReferencedColumn)
		if !seen[line] {
			seen[line] = true
			b.WriteString(line)
		}
	}
	return b.String()
}

func formatDBRows(data json.RawMessage) string {
	var r struct {
		Returned int
		HasMore  bool
		Rows     []struct {
			Fields []struct {
				Name   string
				Value  any
				IsNull bool
			}
		}
	}
	if json.Unmarshal(data, &r) != nil || (len(r.Rows) > 0 && len(r.Rows[0].Fields) == 0) {
		return string(data)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d row(s), more available: %t\n", r.Returned, r.HasMore)
	for _, row := range r.Rows {
		obj := make(map[string]any, len(row.Fields))
		for _, f := range row.Fields {
			if f.IsNull {
				f.Value = nil
			}
			obj[f.Name] = f.Value
		}
		if line, err := json.Marshal(obj); err == nil {
			b.Write(line)
			b.WriteByte('\n')
		}
	}
	return b.String()
}
