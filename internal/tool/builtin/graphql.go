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
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/semay-cli/minig-v0/internal/tlsconf"
)

// graphqlTool sends GraphQL requests. action=introspect reads the schema and
// summarises root operations, entity types, relations, and which types look
// like database tables (Hasura, PostGraphile, or plain entities with an id).
type graphqlTool struct {
	allowWrite bool
	client     *http.Client
}

func (t *graphqlTool) Name() string               { return "graphql" }
func (t *graphqlTool) ReadOnly() bool             { return !t.allowWrite }
func (t *graphqlTool) MaxDuration() time.Duration { return 60 * time.Second }
func (t *graphqlTool) Description() string {
	return "Call a GraphQL endpoint. action=introspect summarises the schema: queries, mutations, entity types with fields, relations, and types that map to database tables (Hasura/PostGraphile detection); type=Name shows one type. action=query runs a query with variables and headers. Mutations need allow_mutation=true and enabled writes."
}
func (t *graphqlTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"required": ["endpoint"],
		"properties": {
			"endpoint": {"type": "string", "description": "GraphQL URL, e.g. http://localhost:8080/v1/graphql"},
			"action": {"type": "string", "description": "introspect (default) or query"},
			"query": {"type": "string", "description": "GraphQL document for action=query"},
			"variables": {"type": "object", "description": "Variables for the query"},
			"headers": {"type": "object", "description": "Extra headers, e.g. {\"Authorization\":\"Bearer ...\"}"},
			"type": {"type": "string", "description": "With introspect: show only this type"},
			"allow_mutation": {"type": "boolean", "description": "Required to run a mutation"}
		}
	}`)
}

const introspectionQuery = `query Introspect { __schema {
  queryType { name } mutationType { name } subscriptionType { name }
  types { kind name
    fields(includeDeprecated: true) { name args { name type { ...T } } type { ...T } }
    inputFields { name type { ...T } }
    interfaces { name }
    enumValues(includeDeprecated: true) { name }
  } } }
fragment T on __Type { kind name ofType { kind name ofType { kind name ofType { kind name ofType { kind name } } } } }`

type gqlTypeRef struct {
	Kind   string      `json:"kind"`
	Name   string      `json:"name"`
	OfType *gqlTypeRef `json:"ofType"`
}

func (r *gqlTypeRef) String() string {
	if r == nil {
		return "?"
	}
	switch r.Kind {
	case "NON_NULL":
		return r.OfType.String() + "!"
	case "LIST":
		return "[" + r.OfType.String() + "]"
	}
	return r.Name
}

// base is the named type under list and non-null wrappers.
func (r *gqlTypeRef) base() *gqlTypeRef {
	for r != nil && (r.Kind == "NON_NULL" || r.Kind == "LIST") {
		r = r.OfType
	}
	return r
}

type gqlField struct {
	Name string `json:"name"`
	Args []struct {
		Name string      `json:"name"`
		Type *gqlTypeRef `json:"type"`
	} `json:"args"`
	Type *gqlTypeRef `json:"type"`
}

type gqlType struct {
	Kind        string     `json:"kind"`
	Name        string     `json:"name"`
	Fields      []gqlField `json:"fields"`
	InputFields []gqlField `json:"inputFields"`
	Interfaces  []struct {
		Name string `json:"name"`
	} `json:"interfaces"`
	EnumValues []struct {
		Name string `json:"name"`
	} `json:"enumValues"`
}

type gqlSchema struct {
	QueryType        *struct{ Name string } `json:"queryType"`
	MutationType     *struct{ Name string } `json:"mutationType"`
	SubscriptionType *struct{ Name string } `json:"subscriptionType"`
	Types            []gqlType              `json:"types"`
}

var gqlMutation = regexp.MustCompile(`(?s)^\s*(?:#[^\n]*\n\s*)*mutation\b`)

func (t *graphqlTool) Execute(ctx context.Context, rawArgs json.RawMessage) (string, error) {
	var args struct {
		Endpoint      string            `json:"endpoint"`
		Action        string            `json:"action"`
		Query         string            `json:"query"`
		Variables     map[string]any    `json:"variables"`
		Headers       map[string]string `json:"headers"`
		Type          string            `json:"type"`
		AllowMutation bool              `json:"allow_mutation"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return "", fmt.Errorf("parse graphql arguments: %w", err)
	}
	u, err := url.Parse(strings.TrimSpace(args.Endpoint))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", errors.New("endpoint must be an http(s) URL")
	}
	action := strings.ToLower(strings.TrimSpace(args.Action))
	if action == "" {
		action = "introspect"
		if strings.TrimSpace(args.Query) != "" {
			action = "query"
		}
	}
	switch action {
	case "introspect":
		raw, err := t.post(ctx, u.String(), introspectionQuery, nil, args.Headers)
		if err != nil {
			return "", err
		}
		var doc struct {
			Data struct {
				Schema *gqlSchema `json:"__schema"`
			} `json:"data"`
			Errors []struct{ Message string } `json:"errors"`
		}
		if err := json.Unmarshal(raw, &doc); err != nil {
			return "", fmt.Errorf("introspection response is not JSON: %s", clipText(string(raw), 300))
		}
		if doc.Data.Schema == nil {
			msg := "no schema returned"
			if len(doc.Errors) > 0 {
				msg = doc.Errors[0].Message
			}
			return "", errors.New("introspection failed (it may be disabled on this server): " + msg)
		}
		return summarizeSchema(doc.Data.Schema, args.Type), nil
	case "query":
		q := strings.TrimSpace(args.Query)
		if q == "" {
			return "", errors.New("query must not be empty")
		}
		if gqlMutation.MatchString(q) && (!args.AllowMutation || !t.allowWrite) {
			return "", errors.New("mutations need allow_mutation=true and enabled writes")
		}
		raw, err := t.post(ctx, u.String(), q, args.Variables, args.Headers)
		if err != nil {
			return "", err
		}
		var pretty bytes.Buffer
		if json.Indent(&pretty, raw, "", "  ") == nil {
			raw = pretty.Bytes()
		}
		var errDoc struct {
			Data   json.RawMessage            `json:"data"`
			Errors []struct{ Message string } `json:"errors"`
		}
		_ = json.Unmarshal(raw, &errDoc)
		if len(errDoc.Errors) > 0 && (len(errDoc.Data) == 0 || string(errDoc.Data) == "null") {
			return string(raw), errors.New("graphql error: " + errDoc.Errors[0].Message)
		}
		return string(raw), nil
	}
	return "", fmt.Errorf("unknown action %q (introspect or query)", action)
}

func (t *graphqlTool) post(ctx context.Context, endpoint, query string, vars map[string]any, headers map[string]string) ([]byte, error) {
	body, _ := json.Marshal(map[string]any{"query": query, "variables": vars})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	client := t.client
	if client == nil {
		c, err := tlsconf.Client(tlsconf.GraphQL, 30*time.Second, false)
		if err != nil {
			return nil, err
		}
		client = c
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("graphql request failed: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode >= 400 {
		return raw, fmt.Errorf("graphql endpoint returned HTTP %d: %s", resp.StatusCode, clipText(string(raw), 300))
	}
	return raw, nil
}

// helper types that every GraphQL flavour generates around a table type
var gqlHelperSuffix = regexp.MustCompile(`(_aggregate|_aggregate_fields|_aggregate_order_by|_bool_exp|_order_by|_insert_input|_set_input|_inc_input|_mutation_response|_on_conflict|_stream_cursor_input|_stream_cursor_value_input|_pk_columns_input|_obj_rel_insert_input|_arr_rel_insert_input|_avg_fields|_max_fields|_min_fields|_sum_fields|_stddev_fields|_stddev_pop_fields|_stddev_samp_fields|_var_pop_fields|_var_samp_fields|_variance_fields|_updates|_select_column|_update_column|_constraint|Connection|Edge|Filter|OrderBy|Condition|Input|Payload|Patch)$`)

func summarizeSchema(s *gqlSchema, only string) string {
	byName := map[string]*gqlType{}
	for i := range s.Types {
		byName[s.Types[i].Name] = &s.Types[i]
	}
	if only != "" {
		t, ok := byName[only]
		if !ok {
			return "no type named " + only
		}
		return describeGQLType(t)
	}
	rootName := func(r *struct{ Name string }) string {
		if r == nil {
			return ""
		}
		return r.Name
	}
	qName, mName, sName := rootName(s.QueryType), rootName(s.MutationType), rootName(s.SubscriptionType)
	roots := map[string]bool{qName: true, mName: true, sName: true}

	var b strings.Builder
	flavor, tables := detectTables(s, byName, qName)
	fmt.Fprintf(&b, "schema flavour: %s\n", flavor)
	for _, root := range []struct{ label, name string }{{"queries", qName}, {"mutations", mName}, {"subscriptions", sName}} {
		t := byName[root.name]
		if t == nil {
			continue
		}
		fmt.Fprintf(&b, "\n%s (%d):\n", root.label, len(t.Fields))
		for i, f := range t.Fields {
			if i >= 60 {
				fmt.Fprintf(&b, "  … %d more\n", len(t.Fields)-i)
				break
			}
			var argNames []string
			for _, a := range f.Args {
				argNames = append(argNames, a.Name+": "+a.Type.String())
			}
			fmt.Fprintf(&b, "  %s(%s): %s\n", f.Name, strings.Join(argNames, ", "), f.Type.String())
		}
	}
	if len(tables) > 0 {
		b.WriteString("\nlikely database tables (columns; → relations):\n")
		for _, name := range tables {
			t := byName[name]
			var cols, rels []string
			for _, f := range t.Fields {
				bt := f.Type.base()
				if bt != nil && (bt.Kind == "OBJECT" || bt.Kind == "INTERFACE") {
					rels = append(rels, f.Name+"→"+bt.Name)
				} else {
					cols = append(cols, f.Name+" "+f.Type.String())
				}
			}
			fmt.Fprintf(&b, "  %s: %s", name, strings.Join(cols, ", "))
			if len(rels) > 0 {
				fmt.Fprintf(&b, "; → %s", strings.Join(rels, ", "))
			}
			b.WriteString("\n")
		}
	}
	var enums []string
	for _, t := range s.Types {
		if t.Kind == "ENUM" && !strings.HasPrefix(t.Name, "__") && !gqlHelperSuffix.MatchString(t.Name) {
			var vals []string
			for _, v := range t.EnumValues {
				vals = append(vals, v.Name)
			}
			enums = append(enums, t.Name+"{"+strings.Join(vals, "|")+"}")
		}
	}
	if len(enums) > 0 {
		b.WriteString("\nenums: " + strings.Join(enums, "; ") + "\n")
	}
	var others []string
	for _, t := range s.Types {
		if t.Kind == "OBJECT" && !roots[t.Name] && !strings.HasPrefix(t.Name, "__") && !gqlHelperSuffix.MatchString(t.Name) && !contains(tables, t.Name) {
			others = append(others, t.Name)
		}
	}
	if len(others) > 0 {
		sort.Strings(others)
		b.WriteString("other object types: " + strings.Join(others, ", ") + "\n")
	}
	b.WriteString("\nUse type=<Name> to see one type in full.\n")
	return b.String()
}

// detectTables names the GraphQL flavour and the object types that stand for
// database tables.
func detectTables(s *gqlSchema, byName map[string]*gqlType, queryRoot string) (string, []string) {
	q := byName[queryRoot]
	var queryFields []gqlField
	if q != nil {
		queryFields = q.Fields
	}
	has := func(name string) bool {
		for _, f := range queryFields {
			if f.Name == name {
				return true
			}
		}
		return false
	}
	var tables []string
	seen := map[string]bool{}
	add := func(n string) {
		if t := byName[n]; t != nil && t.Kind == "OBJECT" && !seen[n] {
			seen[n] = true
			tables = append(tables, n)
		}
	}
	flavor := "generic"
	for _, f := range queryFields {
		if strings.HasSuffix(f.Name, "_by_pk") {
			flavor = "Hasura (types map to Postgres tables/views)"
			add(strings.TrimSuffix(f.Name, "_by_pk"))
		}
	}
	if flavor == "generic" {
		for _, t := range s.Types {
			for _, i := range t.Interfaces {
				if i.Name == "Node" && has("nodeId") || i.Name == "Node" && has("node") {
					flavor = "Relay/PostGraphile (Node types usually map to tables)"
					add(t.Name)
				}
			}
		}
	}
	if len(tables) == 0 {
		// Entities returned by queries that carry an id are the closest a
		// generic schema gets to tables.
		for _, f := range queryFields {
			bt := f.Type.base()
			if bt == nil || bt.Kind != "OBJECT" || gqlHelperSuffix.MatchString(bt.Name) {
				continue
			}
			if t := byName[bt.Name]; t != nil {
				for _, fld := range t.Fields {
					if fld.Name == "id" || strings.HasSuffix(fld.Name, "_id") || fld.Name == "uuid" {
						add(bt.Name)
						break
					}
				}
			}
		}
	}
	sort.Strings(tables)
	return flavor, tables
}

func describeGQLType(t *gqlType) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s\n", strings.ToLower(t.Kind), t.Name)
	for _, i := range t.Interfaces {
		fmt.Fprintf(&b, "implements %s\n", i.Name)
	}
	for _, f := range append(t.Fields, t.InputFields...) {
		var argNames []string
		for _, a := range f.Args {
			argNames = append(argNames, a.Name+": "+a.Type.String())
		}
		if len(argNames) > 0 {
			fmt.Fprintf(&b, "  %s(%s): %s\n", f.Name, strings.Join(argNames, ", "), f.Type.String())
		} else {
			fmt.Fprintf(&b, "  %s: %s\n", f.Name, f.Type.String())
		}
	}
	for _, v := range t.EnumValues {
		fmt.Fprintf(&b, "  %s\n", v.Name)
	}
	return b.String()
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
