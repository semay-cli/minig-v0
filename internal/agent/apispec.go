package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// An API spec in a request, pasted or at a local URL, can be hundreds of
// kilobytes. Every prompt clips the request from its start, so the model saw
// only the first part of the spec and never the instruction after it. Go
// takes the spec out, keeps the user's own words as the request, and gives
// the planner a compact summary instead.

const (
	specNote       = "summarized under API SPEC"
	apiSpecFile    = "api-spec.json"
	maxSpecSummary = 16000 // bytes of summary in a design or file prompt
)

// apiSpecKey carries the summary from the start of the run to planning.
type apiSpecKey struct{}

func apiSpecFrom(ctx context.Context) string {
	s, _ := ctx.Value(apiSpecKey{}).(string)
	return s
}

// specDoc is the part of a Swagger 2.0 or OpenAPI 3 document a plan needs.
type specDoc struct {
	Swagger  string                                `json:"swagger"`
	OpenAPI  string                                `json:"openapi"`
	Info     struct{ Title, Version string }       `json:"info"`
	BasePath string                                `json:"basePath"`
	Servers  []struct{ URL string }                `json:"servers"`
	Paths    map[string]map[string]json.RawMessage `json:"paths"`
	Defs     map[string]specSchema                 `json:"definitions"`
	Comps    struct {
		Schemas  map[string]specSchema   `json:"schemas"`
		Security map[string]specSecurity `json:"securitySchemes"`
	} `json:"components"`
	Security map[string]specSecurity `json:"securityDefinitions"`
}

type specSecurity struct {
	Type   string `json:"type"`
	Name   string `json:"name"`
	In     string `json:"in"`
	Scheme string `json:"scheme"`
}

type specSchema struct {
	Ref        string                `json:"$ref"`
	Type       string                `json:"type"`
	Format     string                `json:"format"`
	Items      *specSchema           `json:"items"`
	Properties map[string]specSchema `json:"properties"`
	Required   []string              `json:"required"`
	AllOf      []specSchema          `json:"allOf"`
	Enum       []any                 `json:"enum"`
}

type specOperation struct {
	Summary    string   `json:"summary"`
	Tags       []string `json:"tags"`
	Security   []map[string]any
	Parameters []struct {
		Name     string      `json:"name"`
		In       string      `json:"in"`
		Required bool        `json:"required"`
		Type     string      `json:"type"`
		Schema   *specSchema `json:"schema"`
	} `json:"parameters"`
	RequestBody struct {
		Content map[string]struct {
			Schema specSchema `json:"schema"`
		} `json:"content"`
	} `json:"requestBody"`
	Responses map[string]struct {
		Schema  *specSchema `json:"schema"`
		Content map[string]struct {
			Schema specSchema `json:"schema"`
		} `json:"content"`
	} `json:"responses"`
}

func (s *specDoc) valid() bool {
	return (s.Swagger != "" || s.OpenAPI != "") && len(s.Paths) > 0
}

// pastedSpec finds a JSON API spec pasted into a request. It returns the
// request with the spec replaced by a note, and the spec's text.
func pastedSpec(request string) (rest, raw string, spec *specDoc) {
	tries := 0
	for at := 0; at < len(request) && tries < 20; {
		i := strings.IndexByte(request[at:], '{')
		if i < 0 {
			break
		}
		i += at
		tries++
		dec := json.NewDecoder(strings.NewReader(request[i:]))
		var doc json.RawMessage
		if dec.Decode(&doc) == nil {
			var s specDoc
			if json.Unmarshal(doc, &s) == nil && s.valid() {
				end := i + int(dec.InputOffset())
				rest = strings.TrimSpace(request[:i]) + "\n\n[the API spec the user pasted here is " + specNote + "]\n\n" + strings.TrimSpace(request[end:])
				return strings.TrimSpace(rest), string(doc), &s
			}
			at = i + int(dec.InputOffset())
			continue
		}
		at = i + 1
	}
	return request, "", nil
}

var specWords = regexp.MustCompile(`(?i)swagger|openapi|open api|api spec|\bspec\b|doc\.json|docs?/|\.json\b|\.ya?ml\b`)

// liftSpec takes an API spec out of the request: a pasted one, or one at a
// local URL the request names. The full spec is saved in .minig, and the
// summary goes into ctx for the planner.
func (e *Engine) liftSpec(ctx context.Context, request string) (string, context.Context) {
	rest, raw, spec := pastedSpec(request)
	from := "pasted by the user"
	if spec == nil && specWords.MatchString(request) {
		for _, u := range localURLs(request) {
			status, _, body, err := fetchLocal(ctx, u)
			if err != nil || status != 200 {
				continue
			}
			doc, at := readSpec(body), u
			for _, link := range specLinks(u, body) {
				// A docs page (Swagger UI, ReDoc) names the spec it shows.
				if doc != nil {
					break
				}
				if st, _, linked, err := fetchLocal(ctx, link); err == nil && st == 200 {
					doc, at, body = readSpec(linked), link, linked
				}
			}
			if doc == nil {
				continue
			}
			spec, raw, from = doc, body, "read from "+at
			rest = request
			if !strings.Contains(request, specNote) {
				what := u + " is the API spec"
				if at != u {
					what = u + " is the documentation page of the API spec at " + at + ", which is the spec"
				}
				rest += "\n\n[" + what + " of the service to build, " + specNote + ". It is not a file to serve, and that address belongs to a running program; the new service runs on a free port.]"
			}
			break
		}
	}
	if spec == nil && strings.Contains(request, specNote) && e.cfg.WorkspaceRoot != "" {
		// A request carried over from an earlier run, whose spec was
		// taken out then.
		body, err := os.ReadFile(filepath.Join(e.cfg.WorkspaceRoot, ".minig", apiSpecFile))
		var s specDoc
		if err == nil && json.Unmarshal(body, &s) == nil && s.valid() {
			spec, raw, from, rest = &s, string(body), "given with the earlier request", request
		}
	}
	if spec == nil {
		return request, ctx
	}
	// The whole spec is kept for the user to see what was read. The prompt
	// does not name where: a model that read ".minig" in it planned every
	// file in that folder.
	if root := e.cfg.WorkspaceRoot; root != "" {
		dir := filepath.Join(root, ".minig")
		if os.MkdirAll(dir, 0o755) == nil {
			_ = os.WriteFile(filepath.Join(dir, apiSpecFile), []byte(raw), 0o644)
		}
	}
	summary := spec.summary(from, maxSpecSummary)
	e.emit(Event{Kind: EventPlanReady, Message: fmt.Sprintf("API spec %s: %q, %d path(s), %d schema(s); the planner gets a summary", from, spec.Info.Title, len(spec.Paths), len(spec.schemas()))})
	return rest, context.WithValue(ctx, apiSpecKey{}, summary)
}

// readSpec is the spec in a body, or nil.
func readSpec(body string) *specDoc {
	var s specDoc
	if json.Unmarshal([]byte(body), &s) != nil || !s.valid() {
		return nil
	}
	return &s
}

// specLink finds the spec a docs page loads: Swagger UI's url: "...", and
// ReDoc's spec-url="..." or specUrl.
var specLink = regexp.MustCompile(`(?:\burl\s*:|\bspec-?[uU]rl\s*[:=])\s*["']([^"'\s]+)["']`)

// specLinks are the addresses a docs page names for its spec, resolved
// against the page. Only local ones are fetched (fetchLocal).
func specLinks(page, body string) []string {
	if !strings.Contains(strings.ToLower(body[:min(len(body), 2000)]), "<html") && !strings.Contains(strings.ToLower(body[:min(len(body), 200)]), "<!doctype") {
		return nil
	}
	base, err := url.Parse(page)
	if err != nil {
		return nil
	}
	var out []string
	for _, m := range specLink.FindAllStringSubmatch(body, 4) {
		ref, err := url.Parse(m[1])
		if err != nil {
			continue
		}
		if link := base.ResolveReference(ref).String(); link != page && !contains(out, link) {
			out = append(out, link)
		}
	}
	return out
}

func (s *specDoc) schemas() map[string]specSchema {
	if len(s.Defs) > 0 {
		return s.Defs
	}
	return s.Comps.Schemas
}

var httpMethods = []string{"get", "post", "put", "patch", "delete"}

// summary lists the schemas with their fields, then every endpoint on one
// line, within most bytes. Schemas come first so a clipped copy keeps them. What does not fit is named, not dropped silently.
func (s *specDoc) summary(from string, most int) string {
	var b strings.Builder
	kind := "Swagger " + s.Swagger
	if s.OpenAPI != "" {
		kind = "OpenAPI " + s.OpenAPI
	}
	base := s.BasePath
	if base == "" && len(s.Servers) > 0 {
		base = s.Servers[0].URL
	}
	fmt.Fprintf(&b, "API SPEC (%s, %s): %q version %s, base path %q. This is the API to build: each endpoint below is a route of the service, and each schema a request or response model. The spec is the user's; do not plan it as a file.\n", kind, from, s.Info.Title, s.Info.Version, base)
	security := s.Security
	if len(security) == 0 {
		security = s.Comps.Security
	}
	if len(security) > 0 {
		var names []string
		for n, sec := range security {
			names = append(names, fmt.Sprintf("%s (%s %s %s%s)", n, sec.Type, sec.In, sec.Name, sec.Scheme))
		}
		sort.Strings(names)
		b.WriteString("Security: " + strings.Join(names, "; ") + "\n")
	}

	// Schemas, as long as they fit.
	defs := s.schemas()
	var names []string
	for n := range defs {
		// "common.ResponseHTTP-models_AppGet" is the envelope filled in
		// with a model; the endpoints already say which.
		if !strings.Contains(n, "-") || strings.HasSuffix(n, "-any") {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	fmt.Fprintf(&b, "Schemas (%d):\n", len(names))
	for i, n := range names {
		line := "- " + n + ": " + fields(defs[n]) + "\n"
		if b.Len()+len(line) > most/3 {
			fmt.Fprintf(&b, "(%d more schemas are in the spec: %s)\n", len(names)-i, clip(strings.Join(names[i:], ", "), 600))
			break
		}
		b.WriteString(line)
	}
	// Endpoints, grouped by tag. The security most endpoints use is said
	// once.
	usual := s.usualSecurity()
	if usual != "" {
		b.WriteString("Every endpoint needs " + usual + " unless marked otherwise.\n")
	}
	groups := map[string][]string{}
	var paths []string
	for p := range s.Paths {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	count := 0
	for _, p := range paths {
		for _, m := range httpMethods {
			raw, ok := s.Paths[p][m]
			if !ok {
				continue
			}
			var op specOperation
			if json.Unmarshal(raw, &op) != nil {
				continue
			}
			count++
			tag := "other"
			if len(op.Tags) > 0 {
				tag = op.Tags[0]
			}
			groups[tag] = append(groups[tag], op.line(strings.ToUpper(m), p, usual))
		}
	}
	var tags []string
	for t := range groups {
		tags = append(tags, t)
	}
	sort.Strings(tags)
	fmt.Fprintf(&b, "Endpoints (%d; * = required, -> = 2xx response, ResponseX<Model> = the common.ResponseX-any schema with Model in data):\n", count)
	for ti, t := range tags {
		block := t + ":\n- " + strings.Join(groups[t], "\n- ") + "\n"
		if b.Len()+len(block) > most {
			fmt.Fprintf(&b, "(%d more groups are in the spec: %s)\n", len(tags)-ti, strings.Join(tags[ti:], ", "))
			break
		}
		b.WriteString(block)
	}

	return b.String()
}

func (op specOperation) line(method, path, usual string) string {
	var params []string
	for _, p := range op.Parameters {
		mark := ""
		if p.Required {
			mark = "*"
		}
		switch {
		case p.In == "body" && p.Schema != nil:
			params = append(params, "body "+schemaName(*p.Schema))
		case p.In == "query":
			params = append(params, "?"+p.Name+mark)
		case p.In != "path":
			params = append(params, p.In+":"+p.Name+mark)
		}
	}
	for _, c := range op.RequestBody.Content {
		params = append(params, "body "+schemaName(c.Schema))
		break
	}
	out := method + " " + path
	if len(params) > 0 {
		out += " (" + strings.Join(params, ", ") + ")"
	}
	codes := make([]string, 0, len(op.Responses))
	for code := range op.Responses {
		codes = append(codes, code)
	}
	sort.Strings(codes)
	for _, code := range codes {
		if !strings.HasPrefix(code, "2") {
			continue
		}
		r := op.Responses[code]
		if r.Schema != nil {
			out += " -> " + schemaName(*r.Schema)
		}
		for _, c := range r.Content {
			out += " -> " + schemaName(c.Schema)
			break
		}
		break
	}
	if len(op.Security) > 0 {
		var names []string
		for _, req := range op.Security {
			for n := range req {
				names = append(names, n)
			}
		}
		sort.Strings(names)
		if got := strings.Join(names, ", "); got != usual {
			out += " [" + got + "]"
		}
	} else if usual != "" {
		out += " [no auth]"
	}
	return out
}

// schemaName is a short name for a schema: its reference, a list of one, or
// a wrapper with the model it carries in data.
func schemaName(s specSchema) string {
	switch {
	case s.Ref != "":
		return s.Ref[strings.LastIndex(s.Ref, "/")+1:]
	case s.Type == "array" && s.Items != nil:
		return schemaName(*s.Items) + "[]"
	case len(s.AllOf) > 0:
		// A response envelope with the model in data: "Envelope<Model>".
		wrapper, inner := "", ""
		for _, a := range s.AllOf {
			if a.Ref != "" {
				wrapper = schemaName(a)
			}
			if d, ok := a.Properties["data"]; ok {
				inner = schemaName(d)
			}
		}
		if inner == "" {
			return firstNonEmpty(wrapper, "object")
		}
		return envelopeAlias(wrapper) + "<" + inner + ">"
	case s.Format != "":
		return s.Type + "(" + s.Format + ")"
	case s.Type != "":
		return s.Type
	}
	return "any"
}

func fields(s specSchema) string {
	if len(s.Properties) == 0 {
		return schemaName(s)
	}
	var names []string
	for n := range s.Properties {
		names = append(names, n)
	}
	sort.Strings(names)
	var out []string
	for _, n := range names {
		mark := ""
		if contains(s.Required, n) {
			mark = "*"
		}
		out = append(out, n+mark+" "+schemaName(s.Properties[n]))
	}
	return strings.Join(out, ", ")
}

// usualSecurity is the security that more than half of the operations name.
func (s *specDoc) usualSecurity() string {
	counts, total := map[string]int{}, 0
	for _, methods := range s.Paths {
		for _, m := range httpMethods {
			raw, ok := methods[m]
			if !ok {
				continue
			}
			var op specOperation
			if json.Unmarshal(raw, &op) != nil {
				continue
			}
			total++
			var names []string
			for _, req := range op.Security {
				for n := range req {
					names = append(names, n)
				}
			}
			sort.Strings(names)
			counts[strings.Join(names, ", ")]++
		}
	}
	for k, n := range counts {
		if k != "" && n*2 > total {
			return k
		}
	}
	return ""
}

// envelopeAlias shortens "common.ResponsePagination-any" to
// "ResponsePagination"; the schema list keeps the full name.
func envelopeAlias(name string) string {
	if name == "" {
		return "object"
	}
	name = name[strings.LastIndex(name, ".")+1:]
	if i := strings.Index(name, "-"); i > 0 {
		name = name[:i]
	}
	return name
}
