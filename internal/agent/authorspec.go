package agent

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode"
)

// apiSpec is the part of an OpenAPI 2/3 document the authoring loop needs.
type apiSpec struct {
	Services []apiService
	Defs     map[string]map[string]any
	Envelope string // rendered response envelope types
	Login    *apiOp
}

type apiService struct {
	Tag     string
	Slug    string // kebab-case folder name
	Name    string // PascalCase component prefix
	Kind    string // resource | relation | auth
	Parent  string // owning resource tag for a relation service
	IDParam string // path parameter that identifies one record (resource)
	Ops     []apiOp
}

type apiOp struct {
	Method    string
	Path      string
	Summary   string
	Path_     []apiParam
	Query     []apiParam
	Body      string // definition name of the request body
	Data      string // TS-ish type of response.data
	Paginated bool
}

type apiParam struct {
	Name     string
	Type     string
	Required bool
}

var defRefPattern = regexp.MustCompile(`#/(?:definitions|components/schemas)/([^"]+)`)

func loadAPISpec(root string) (*apiSpec, error) {
	raw, err := os.ReadFile(filepath.Join(root, "spec", "doc.json"))
	if err != nil {
		return nil, err
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	spec := &apiSpec{Defs: map[string]map[string]any{}}
	defs, _ := doc["definitions"].(map[string]any)
	if comps, _ := doc["components"].(map[string]any); comps != nil {
		if schemas, _ := comps["schemas"].(map[string]any); schemas != nil {
			defs = schemas
		}
	}
	for name, d := range defs {
		if m, ok := d.(map[string]any); ok {
			spec.Defs[name] = m
		}
	}

	byTag := map[string]*apiService{}
	var tags []string
	paths, _ := doc["paths"].(map[string]any)
	pathNames := make([]string, 0, len(paths))
	for p := range paths {
		pathNames = append(pathNames, p)
	}
	sort.Strings(pathNames)
	for _, p := range pathNames {
		methods, _ := paths[p].(map[string]any)
		for _, method := range []string{"get", "post", "put", "patch", "delete"} {
			raw, _ := methods[method].(map[string]any)
			if raw == nil {
				continue
			}
			tag := "Other"
			if ts, _ := raw["tags"].([]any); len(ts) > 0 {
				if s, _ := ts[0].(string); s != "" {
					tag = s
				}
			}
			op := parseOp(strings.ToUpper(method), p, raw)
			svc := byTag[tag]
			if svc == nil {
				svc = &apiService{Tag: tag, Slug: kebab(tag), Name: pascal(tag)}
				byTag[tag] = svc
				tags = append(tags, tag)
			}
			svc.Ops = append(svc.Ops, op)
			if spec.Login == nil && op.Method == "POST" && strings.HasSuffix(strings.TrimRight(p, "/"), "/login") {
				o := op
				spec.Login = &o
			}
		}
	}
	sort.Strings(tags)

	// Resource services own a list endpoint without path parameters.
	idOwner := map[string]string{}
	for _, tag := range tags {
		svc := byTag[tag]
		switch {
		case isAuthTag(svc):
			svc.Kind = "auth"
		case hasPlainList(svc):
			svc.Kind = "resource"
			for _, op := range svc.Ops {
				if op.Method == "GET" && len(op.Path_) == 1 {
					svc.IDParam = op.Path_[0].Name
					idOwner[svc.IDParam] = tag
					break
				}
			}
		default:
			svc.Kind = "relation"
		}
	}
	for _, tag := range tags {
		svc := byTag[tag]
		if svc.Kind != "relation" {
			continue
		}
		// The parent is the resource whose id is the last path parameter of the
		// relation's list call, e.g. /appclient/{app_id} belongs to Apps.
		for _, op := range svc.Ops {
			if op.Method == "GET" && len(op.Path_) > 0 {
				svc.Parent = idOwner[op.Path_[len(op.Path_)-1].Name]
				break
			}
		}
	}
	for _, tag := range tags {
		spec.Services = append(spec.Services, *byTag[tag])
	}
	spec.Envelope = renderEnvelope(spec.Defs)
	return spec, nil
}

func parseOp(method, path string, raw map[string]any) apiOp {
	op := apiOp{Method: method, Path: path}
	op.Summary, _ = raw["summary"].(string)
	params, _ := raw["parameters"].([]any)
	for _, item := range params {
		p, _ := item.(map[string]any)
		name, _ := p["name"].(string)
		in, _ := p["in"].(string)
		req, _ := p["required"].(bool)
		typ, _ := p["type"].(string)
		if typ == "" {
			if s, _ := p["schema"].(map[string]any); s != nil {
				typ, _ = s["type"].(string)
			}
		}
		switch in {
		case "path":
			op.Path_ = append(op.Path_, apiParam{name, tsType(typ), true})
		case "query":
			op.Query = append(op.Query, apiParam{name, tsType(typ), req})
		case "body":
			if s, _ := p["schema"].(map[string]any); s != nil {
				op.Body = refName(s)
			}
		}
	}
	if rb, _ := raw["requestBody"].(map[string]any); rb != nil {
		b, _ := json.Marshal(rb)
		if m := defRefPattern.FindSubmatch(b); m != nil {
			op.Body = string(m[1])
		}
	}
	resp, _ := raw["responses"].(map[string]any)
	ok, _ := resp["200"].(map[string]any)
	if ok == nil {
		ok, _ = resp["201"].(map[string]any)
	}
	if schema, _ := ok["schema"].(map[string]any); schema != nil {
		b, _ := json.Marshal(schema)
		op.Paginated = strings.Contains(string(b), "ResponsePagination") || strings.Contains(string(b), "\"total\"")
		op.Data = dataType(schema)
	}
	return op
}

func dataType(schema map[string]any) string {
	var data map[string]any
	if all, _ := schema["allOf"].([]any); len(all) > 0 {
		for _, part := range all {
			pm, _ := part.(map[string]any)
			if props, _ := pm["properties"].(map[string]any); props != nil {
				data, _ = props["data"].(map[string]any)
			}
		}
	}
	if data == nil {
		return "unknown"
	}
	if ref := refName(data); ref != "" {
		return typeName(ref)
	}
	if t, _ := data["type"].(string); t == "array" {
		items, _ := data["items"].(map[string]any)
		if ref := refName(items); ref != "" {
			return typeName(ref) + "[]"
		}
		return "unknown[]"
	}
	if t, _ := data["type"].(string); t == "object" {
		return "Record<string, unknown>"
	}
	return "unknown"
}

func refName(s map[string]any) string {
	ref, _ := s["$ref"].(string)
	if m := defRefPattern.FindStringSubmatch(ref); m != nil {
		return m[1]
	}
	return ""
}

// typeName turns models.AppGet into AppGet.
func typeName(def string) string {
	if i := strings.LastIndex(def, "."); i >= 0 {
		def = def[i+1:]
	}
	return pascal(def)
}

func tsType(swagger string) string {
	switch swagger {
	case "integer", "number":
		return "number"
	case "boolean":
		return "boolean"
	case "array":
		return "unknown[]"
	case "object":
		return "Record<string, unknown>"
	case "":
		return "string"
	default:
		return "string"
	}
}

// renderModel prints a definition as a TypeScript type the model can copy.
func (s *apiSpec) renderModel(def string) string {
	d := s.Defs[def]
	if d == nil {
		return ""
	}
	required := map[string]bool{}
	if req, _ := d["required"].([]any); req != nil {
		for _, r := range req {
			if name, _ := r.(string); name != "" {
				required[name] = true
			}
		}
	}
	props, _ := d["properties"].(map[string]any)
	names := make([]string, 0, len(props))
	for n := range props {
		names = append(names, n)
	}
	sort.Strings(names)
	var buf strings.Builder
	fmt.Fprintf(&buf, "export type %s = {\n", typeName(def))
	for _, n := range names {
		p, _ := props[n].(map[string]any)
		t := propType(p)
		opt := "?"
		if required[n] {
			opt = ""
		}
		note := ""
		if f, _ := p["format"].(string); f != "" {
			note = " // format " + f
		}
		if ex, ok := p["example"]; ok {
			note += fmt.Sprintf(" // example %v", ex)
		}
		fmt.Fprintf(&buf, "  %s%s: %s%s\n", tsKey(n), opt, t, note)
	}
	buf.WriteString("}")
	return buf.String()
}

func propType(p map[string]any) string {
	if ref := refName(p); ref != "" {
		return typeName(ref)
	}
	t, _ := p["type"].(string)
	if t == "array" {
		items, _ := p["items"].(map[string]any)
		if items != nil {
			return propType(items) + "[]"
		}
		return "unknown[]"
	}
	if enum, _ := p["enum"].([]any); len(enum) > 0 && t == "string" {
		var vals []string
		for _, v := range enum {
			vals = append(vals, fmt.Sprintf("%q", fmt.Sprint(v)))
		}
		return strings.Join(vals, " | ")
	}
	return tsType(t)
}

func tsKey(n string) string {
	for _, r := range n {
		if !(unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '$') {
			return fmt.Sprintf("%q", n)
		}
	}
	return n
}

// renderEnvelope prints the shared response wrappers once, from the spec.
func renderEnvelope(defs map[string]map[string]any) string {
	var out []string
	pick := func(prefix string) string {
		var names []string
		for n := range defs {
			if strings.Contains(n, prefix) {
				names = append(names, n)
			}
		}
		sort.Strings(names)
		for _, n := range names {
			if strings.HasSuffix(n, "-any") {
				return n
			}
		}
		if len(names) > 0 {
			return names[0]
		}
		return ""
	}
	for _, prefix := range []string{"ResponseHTTP", "ResponsePagination"} {
		n := pick(prefix)
		if n == "" {
			continue
		}
		props, _ := defs[n]["properties"].(map[string]any)
		var keys []string
		for k := range props {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var fields []string
		for _, k := range keys {
			p, _ := props[k].(map[string]any)
			t := propType(p)
			if k == "data" {
				t = "T"
				if prefix == "ResponsePagination" {
					t = "T[]"
				}
			}
			fields = append(fields, fmt.Sprintf("  %s?: %s", tsKey(k), t))
		}
		name := "ApiResponse"
		if prefix == "ResponsePagination" {
			name = "PaginatedResponse"
		}
		out = append(out, fmt.Sprintf("export type %s<T> = {\n%s\n}", name, strings.Join(fields, "\n")))
	}
	return strings.Join(out, "\n")
}

// contract is the exact API surface of one service: every operation and every
// model it reads or writes. It is all the model needs to write that service.
func (s *apiSpec) contract(svc apiService) string {
	var buf strings.Builder
	models := map[string]bool{}
	fmt.Fprintf(&buf, "Service %s (%s). Operations:\n", svc.Tag, svc.Kind)
	for _, op := range svc.Ops {
		fmt.Fprintf(&buf, "- %s %s", op.Method, op.Path)
		if op.Summary != "" {
			fmt.Fprintf(&buf, "  (%s)", op.Summary)
		}
		buf.WriteString("\n")
		for _, p := range op.Path_ {
			fmt.Fprintf(&buf, "    path %s: %s\n", p.Name, p.Type)
		}
		for _, p := range op.Query {
			req := "optional"
			if p.Required {
				req = "required"
			}
			fmt.Fprintf(&buf, "    query %s: %s (%s)\n", p.Name, p.Type, req)
		}
		if op.Body != "" {
			fmt.Fprintf(&buf, "    body: %s\n", typeName(op.Body))
			models[op.Body] = true
		}
		if op.Data != "" && op.Data != "unknown" {
			wrap := "ApiResponse"
			if op.Paginated {
				wrap = "PaginatedResponse"
				fmt.Fprintf(&buf, "    returns: %s<%s>\n", wrap, strings.TrimSuffix(op.Data, "[]"))
			} else {
				fmt.Fprintf(&buf, "    returns: %s<%s>\n", wrap, op.Data)
			}
		} else {
			buf.WriteString("    returns: ApiResponse<unknown>\n")
		}
		for _, m := range defRefPattern.FindAllStringSubmatch(op.Data, -1) {
			models[m[1]] = true
		}
	}
	// Response models are named by type; find their definitions.
	for _, op := range svc.Ops {
		name := strings.TrimSuffix(op.Data, "[]")
		for def := range s.Defs {
			if typeName(def) == name && !strings.HasPrefix(def, "common.") {
				models[def] = true
			}
		}
	}
	var names []string
	for m := range models {
		names = append(names, m)
	}
	sort.Strings(names)
	if len(names) > 0 {
		buf.WriteString("Models:\n")
		for _, m := range names {
			buf.WriteString(s.renderModel(m))
			buf.WriteString("\n")
		}
	}
	return strings.TrimSpace(buf.String())
}

func hasPlainList(svc *apiService) bool {
	for _, op := range svc.Ops {
		if op.Method == "GET" && len(op.Path_) == 0 && op.Paginated {
			return true
		}
	}
	return false
}

func isAuthTag(svc *apiService) bool {
	lower := strings.ToLower(svc.Tag)
	if strings.Contains(lower, "auth") || strings.Contains(lower, "login") {
		return true
	}
	return false
}

func kebab(s string) string {
	var b strings.Builder
	for i, r := range s {
		if unicode.IsUpper(r) && i > 0 {
			b.WriteByte('-')
		}
		if r == ' ' || r == '_' {
			b.WriteByte('-')
			continue
		}
		b.WriteRune(unicode.ToLower(r))
	}
	return strings.Trim(b.String(), "-")
}

func pascal(s string) string {
	var b strings.Builder
	up := true
	for _, r := range s {
		if !(unicode.IsLetter(r) || unicode.IsDigit(r)) {
			up = true
			continue
		}
		if up {
			b.WriteRune(unicode.ToUpper(r))
			up = false
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}
