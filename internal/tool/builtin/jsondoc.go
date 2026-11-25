package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
)

// docPageBytes is the largest complete slice handed to the model in one turn.
// Records are never cut in the middle to fit this limit; a record that is
// larger than the limit becomes its own page.
const docPageBytes = 6000

type jsonDoc struct {
	ID         string
	Source     string
	Kind       string
	Bytes      int
	Operations int
	Schemas    int
	Tags       []string
	Pages      []string
	ByTag      map[string]string
	BySchema   map[string]string
	ByOp       map[string]string
	Extracts   []string
	Tries      []int
	NextPage   int
	Pending    bool
	Remainder  bool
	Done       bool
}

var (
	jsonDocMu sync.Mutex
	jsonDocs  = map[string]map[string]*jsonDoc{}
	jsonSeq   = map[string]int{}
)

// CleanupDocs drops ingested documents for a session.
func CleanupDocs(sessionID string) {
	if sessionID == "" {
		return
	}
	jsonDocMu.Lock()
	delete(jsonDocs, sessionID)
	delete(jsonSeq, sessionID)
	jsonDocMu.Unlock()
}

// AbsorbJSON stores a JSON document as complete pages when it is an API spec
// or does not fit in one page. Small non-spec JSON is left for the caller.
// The returned text is either the single complete page or a manifest that
// lists every tag, schema count, and page. It never ends in a cut-off record.
func AbsorbJSON(ctx context.Context, source string, raw []byte) (string, bool) {
	doc, ok := buildJSONDoc(source, raw)
	if !ok {
		return "", false
	}
	if doc.Kind == "json" && len(doc.Pages) <= 1 && len(raw) <= docPageBytes {
		return "", false
	}
	session := docSession(ctx)
	jsonDocMu.Lock()
	defer jsonDocMu.Unlock()
	seq := jsonSeq[session] + 1
	jsonSeq[session] = seq
	doc.ID = fmt.Sprintf("d%d", seq)
	if jsonDocs[session] == nil {
		jsonDocs[session] = map[string]*jsonDoc{}
	}
	if len(doc.Pages) > 1 {
		doc.Pending = true
		doc.NextPage = 1
	} else {
		doc.Done = true
	}
	jsonDocs[session][doc.ID] = doc
	if len(doc.Pages) == 1 {
		return doc.Pages[0], true
	}
	return doc.manifest(), true
}

// PageThreshold is the size above which a tool response is stored as pages
// instead of being handed to the model whole.
const PageThreshold = docPageBytes

// AbsorbOutput stores a large tool response in the page cache. JSON is paged
// by record; other text is paged on line boundaries. Output at or below
// PageThreshold is left for the caller.
func AbsorbOutput(ctx context.Context, source, output string) (string, bool) {
	if len(output) <= PageThreshold {
		return "", false
	}
	if text, ok := AbsorbJSON(ctx, source, []byte(output)); ok {
		return text, true
	}
	pages := packRecords(strings.Split(output, "\n"))
	if len(pages) <= 1 {
		return "", false
	}
	doc := &jsonDoc{Source: source, Kind: "text", Bytes: len(output), Pages: pages, Pending: true, NextPage: 1}
	session := docSession(ctx)
	jsonDocMu.Lock()
	defer jsonDocMu.Unlock()
	seq := jsonSeq[session] + 1
	jsonSeq[session] = seq
	doc.ID = fmt.Sprintf("d%d", seq)
	if jsonDocs[session] == nil {
		jsonDocs[session] = map[string]*jsonDoc{}
	}
	jsonDocs[session][doc.ID] = doc
	return doc.manifest(), true
}

// TakePendingDoc claims the document that was just ingested and still needs
// to be walked page by page.
func TakePendingDoc(ctx context.Context) (string, bool) {
	session := docSession(ctx)
	jsonDocMu.Lock()
	defer jsonDocMu.Unlock()
	for _, doc := range jsonDocs[session] {
		if doc.Pending {
			doc.Pending = false
			return doc.ID, true
		}
	}
	return "", false
}

// DocRemainder reports a document whose later pages still need a step.
func DocRemainder(ctx context.Context) (string, int, bool) {
	session := docSession(ctx)
	jsonDocMu.Lock()
	defer jsonDocMu.Unlock()
	var ids []string
	for id := range jsonDocs[session] {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		doc := jsonDocs[session][id]
		if doc.Remainder && !doc.Done && doc.NextPage >= 1 && doc.NextPage <= len(doc.Pages) {
			return doc.ID, doc.NextPage, true
		}
	}
	return "", 0, false
}

// DocCatalog is a short list of ingested documents for later steps.
func DocCatalog(ctx context.Context) string {
	session := docSession(ctx)
	jsonDocMu.Lock()
	defer jsonDocMu.Unlock()
	var ids []string
	for id := range jsonDocs[session] {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var buf strings.Builder
	for _, id := range ids {
		doc := jsonDocs[session][id]
		fmt.Fprintf(&buf, "%s %s pages=%d operations=%d schemas=%d. Read with json_doc.\n",
			doc.ID, doc.Kind, len(doc.Pages), doc.Operations, doc.Schemas)
	}
	return strings.TrimRight(buf.String(), "\n")
}

// DocPageCount returns how many complete pages a stored document has.
func DocPageCount(ctx context.Context, id string) int {
	doc := lookupDoc(ctx, id)
	if doc == nil {
		return 0
	}
	return len(doc.Pages)
}

// DocPage returns one complete stored page. page is 1-based.
func DocPage(ctx context.Context, id string, page int) string {
	doc := lookupDoc(ctx, id)
	if doc == nil || page < 1 || page > len(doc.Pages) {
		return ""
	}
	return doc.Pages[page-1]
}

// NoteDocPage records the model's extract for one page.
// It returns "next", "retry", or "done".
func NoteDocPage(ctx context.Context, id string, page int, extract string, failed bool) string {
	jsonDocMu.Lock()
	defer jsonDocMu.Unlock()
	doc := jsonDocs[docSession(ctx)][id]
	if doc == nil {
		return "done"
	}
	if len(doc.Tries) < len(doc.Pages) {
		doc.Tries = make([]int, len(doc.Pages))
		doc.Extracts = make([]string, len(doc.Pages))
	}
	idx := page - 1
	if failed {
		doc.Tries[idx]++
		if doc.Tries[idx] < 2 {
			doc.Remainder = true
			doc.NextPage = page
			doc.Done = false
			return "retry"
		}
		extract = "summary failed; the full page is still stored and can be read with json_doc"
	}
	doc.Extracts[idx] = extract
	if page >= len(doc.Pages) {
		doc.Done = true
		doc.Remainder = false
		doc.NextPage = len(doc.Pages) + 1
		return "done"
	}
	doc.NextPage = page + 1
	doc.Remainder = false
	return "next"
}

// MarkDocRemainder leaves the unread page for a follow-up step.
func MarkDocRemainder(ctx context.Context, id string, page int) {
	jsonDocMu.Lock()
	defer jsonDocMu.Unlock()
	doc := jsonDocs[docSession(ctx)][id]
	if doc == nil {
		return
	}
	doc.Remainder = true
	doc.Done = false
	doc.NextPage = page
}

func lookupDoc(ctx context.Context, id string) *jsonDoc {
	jsonDocMu.Lock()
	defer jsonDocMu.Unlock()
	doc := jsonDocs[docSession(ctx)][id]
	if doc == nil {
		return nil
	}
	copyDoc := *doc
	return &copyDoc
}

func docSession(ctx context.Context) string {
	sessionID, _ := ctx.Value(ScratchpadSessionKey).(string)
	if strings.TrimSpace(sessionID) == "" {
		return "default"
	}
	return sessionID
}

func (d *jsonDoc) manifest() string {
	var buf strings.Builder
	fmt.Fprintf(&buf, "Ingested document %s (%s, %d bytes) into %d complete pages.\n", d.ID, d.Kind, d.Bytes, len(d.Pages))
	if d.Kind != "text" {
		fmt.Fprintf(&buf, "operations=%d schemas=%d. Every record is stored whole.\n", d.Operations, d.Schemas)
	}
	if len(d.Tags) > 0 {
		fmt.Fprintf(&buf, "tags: %s\n", strings.Join(d.Tags, ", "))
	}
	fmt.Fprintf(&buf, "Pages are processed in order. Read any slice with json_doc, for example {\"operation\":\"read\",\"doc_id\":%q,\"page\":1} or {\"operation\":\"read\",\"doc_id\":%q,\"tag\":%q}.\n",
		d.ID, d.ID, firstTag(d.Tags))
	return strings.TrimRight(buf.String(), "\n")
}

func firstTag(tags []string) string {
	if len(tags) == 0 {
		return ""
	}
	return tags[0]
}

func buildJSONDoc(source string, raw []byte) (*jsonDoc, bool) {
	if !json.Valid(raw) {
		return nil, false
	}
	var payload any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, false
	}
	doc := &jsonDoc{
		Source:   source,
		Bytes:    len(raw),
		ByTag:    map[string]string{},
		BySchema: map[string]string{},
		ByOp:     map[string]string{},
	}
	if obj, ok := payload.(map[string]any); ok && isAPISpec(obj) {
		fillAPIDoc(doc, obj)
	} else {
		doc.Kind = "json"
		doc.Pages = packRecords(jsonRecords(payload, "$"))
	}
	if len(doc.Pages) == 0 {
		return nil, false
	}
	return doc, true
}

func isAPISpec(obj map[string]any) bool {
	if _, ok := obj["swagger"]; ok {
		return true
	}
	if _, ok := obj["openapi"]; ok {
		return true
	}
	return false
}

func fillAPIDoc(doc *jsonDoc, obj map[string]any) {
	doc.Kind = "openapi"
	type opRec struct {
		tag, line, key, raw string
	}
	var ops []opRec
	paths, _ := obj["paths"].(map[string]any)
	pathNames := make([]string, 0, len(paths))
	for path := range paths {
		pathNames = append(pathNames, path)
	}
	sort.Strings(pathNames)
	for _, path := range pathNames {
		methods, _ := paths[path].(map[string]any)
		for _, method := range []string{"get", "post", "put", "patch", "delete"} {
			op, _ := methods[method].(map[string]any)
			if op == nil {
				continue
			}
			tag := "Other"
			if tags, _ := op["tags"].([]any); len(tags) > 0 {
				if name, _ := tags[0].(string); strings.TrimSpace(name) != "" {
					tag = name
				}
			}
			rawBytes, _ := json.Marshal(op)
			ops = append(ops, opRec{
				tag:  tag,
				line: formatOperation(method, path, op),
				key:  strings.ToUpper(method) + " " + path,
				raw:  string(rawBytes),
			})
		}
	}
	tagOrder := []string{}
	seenTag := map[string]struct{}{}
	grouped := map[string][]string{}
	for _, op := range ops {
		if _, ok := seenTag[op.tag]; !ok {
			seenTag[op.tag] = struct{}{}
			tagOrder = append(tagOrder, op.tag)
		}
		grouped[op.tag] = append(grouped[op.tag], op.line)
		doc.ByOp[op.key] = op.raw
	}
	sort.Strings(tagOrder)
	var sections []string
	for _, tag := range tagOrder {
		body := "[tag " + tag + "]\n" + strings.Join(grouped[tag], "\n")
		doc.ByTag[tag] = body
		sections = append(sections, body)
	}
	doc.Tags = tagOrder
	doc.Operations = len(ops)

	schemaBody, schemaMap := formatSchemas(obj)
	doc.BySchema = schemaMap
	doc.Schemas = len(schemaMap)
	if schemaBody != "" {
		sections = append(sections, schemaBody)
	}
	doc.Pages = packRecords(sections)
}

func formatOperation(method, path string, op map[string]any) string {
	summary, _ := op["summary"].(string)
	if summary == "" {
		summary, _ = op["operationId"].(string)
	}
	desc, _ := op["description"].(string)
	if desc == summary {
		desc = ""
	}
	var buf strings.Builder
	fmt.Fprintf(&buf, "%s %s", strings.ToUpper(method), path)
	if s := oneLine(summary); s != "" {
		fmt.Fprintf(&buf, " | %s", s)
	}
	if s := oneLine(desc); s != "" {
		fmt.Fprintf(&buf, " | %s", s)
	}
	if params := formatParams(op["parameters"]); params != "" {
		fmt.Fprintf(&buf, " | params: %s", params)
	}
	if body := requestBody(op); body != "" {
		fmt.Fprintf(&buf, " | body: %s", body)
	}
	if resp := formatResponses(op["responses"]); resp != "" {
		fmt.Fprintf(&buf, " | responses: %s", resp)
	}
	if auth := formatSecurity(op["security"]); auth != "" {
		fmt.Fprintf(&buf, " | auth: %s", auth)
	}
	return buf.String()
}

func formatParams(raw any) string {
	params, _ := raw.([]any)
	var parts []string
	for _, item := range params {
		p, _ := item.(map[string]any)
		if p == nil {
			continue
		}
		name, _ := p["name"].(string)
		if name == "" {
			continue
		}
		where, _ := p["in"].(string)
		typ, _ := p["type"].(string)
		if typ == "" {
			if schema, _ := p["schema"].(map[string]any); schema != nil {
				typ = schemaRef(schema)
			}
		}
		req := ""
		if required, _ := p["required"].(bool); required {
			req = " required"
		}
		parts = append(parts, strings.TrimSpace(fmt.Sprintf("%s:%s %s%s", name, typ, where, req)))
	}
	return strings.Join(parts, "; ")
}

func requestBody(op map[string]any) string {
	body, _ := op["requestBody"].(map[string]any)
	if body == nil {
		return ""
	}
	return schemaRef(body)
}

func formatResponses(raw any) string {
	responses, _ := raw.(map[string]any)
	if len(responses) == 0 {
		return ""
	}
	codes := make([]string, 0, len(responses))
	for code := range responses {
		codes = append(codes, code)
	}
	sort.Strings(codes)
	var parts []string
	for _, code := range codes {
		item, _ := responses[code].(map[string]any)
		ref := ""
		if item != nil {
			ref = schemaRef(item["schema"])
			if ref == "" {
				ref = schemaRef(item)
			}
		}
		if ref == "" {
			ref = "ok"
		}
		parts = append(parts, code+"->"+ref)
	}
	return strings.Join(parts, ", ")
}

func formatSecurity(raw any) string {
	items, _ := raw.([]any)
	var names []string
	for _, item := range items {
		obj, _ := item.(map[string]any)
		for name := range obj {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return strings.Join(names, ",")
}

func formatSchemas(obj map[string]any) (string, map[string]string) {
	schemas := map[string]any{}
	if defs, _ := obj["definitions"].(map[string]any); len(defs) > 0 {
		for name, schema := range defs {
			schemas[name] = schema
		}
	}
	if comps, _ := obj["components"].(map[string]any); len(comps) > 0 {
		if nested, _ := comps["schemas"].(map[string]any); len(nested) > 0 {
			for name, schema := range nested {
				schemas[name] = schema
			}
		}
	}
	if len(schemas) == 0 {
		return "", map[string]string{}
	}
	names := make([]string, 0, len(schemas))
	for name := range schemas {
		names = append(names, name)
	}
	sort.Strings(names)
	stored := make(map[string]string, len(names))
	var buf strings.Builder
	buf.WriteString("[schemas]")
	for _, name := range names {
		rawBytes, _ := json.Marshal(schemas[name])
		stored[name] = string(rawBytes)
		fmt.Fprintf(&buf, "\n%s: %s", name, schemaFields(schemas[name]))
	}
	return buf.String(), stored
}

func schemaFields(raw any) string {
	obj, _ := raw.(map[string]any)
	if obj == nil {
		return "{}"
	}
	props, _ := obj["properties"].(map[string]any)
	if len(props) == 0 {
		if ref := schemaRef(obj); ref != "" {
			return ref
		}
		typ, _ := obj["type"].(string)
		if typ == "" {
			typ = "object"
		}
		return typ
	}
	names := make([]string, 0, len(props))
	for name := range props {
		names = append(names, name)
	}
	sort.Strings(names)
	var fields []string
	for _, name := range names {
		prop, _ := props[name].(map[string]any)
		typ := "any"
		if prop != nil {
			if t, _ := prop["type"].(string); t != "" {
				typ = t
			} else if ref := schemaRef(prop); ref != "" {
				typ = ref
			}
		}
		fields = append(fields, name+":"+typ)
	}
	return strings.Join(fields, ", ")
}

func schemaRef(raw any) string {
	switch v := raw.(type) {
	case map[string]any:
		if ref, _ := v["$ref"].(string); ref != "" {
			if i := strings.LastIndex(ref, "/"); i >= 0 {
				return ref[i+1:]
			}
			return ref
		}
		var refs []string
		if allOf, _ := v["allOf"].([]any); len(allOf) > 0 {
			for _, item := range allOf {
				if ref := schemaRef(item); ref != "" {
					refs = append(refs, ref)
				}
			}
		}
		if items := schemaRef(v["items"]); items != "" {
			refs = append(refs, items)
		}
		if props, _ := v["properties"].(map[string]any); len(props) > 0 {
			if data := schemaRef(props["data"]); data != "" {
				refs = append(refs, data)
			}
		}
		if content, _ := v["content"].(map[string]any); len(content) > 0 {
			for _, item := range content {
				if ref := schemaRef(item); ref != "" {
					refs = append(refs, ref)
				}
			}
		}
		return strings.Join(uniqueStrings(refs), " ")
	default:
		return ""
	}
}

func jsonRecords(v any, path string) []string {
	switch n := v.(type) {
	case map[string]any:
		raw, _ := json.Marshal(n)
		if len(raw) <= docPageBytes {
			return []string{path + " " + string(raw)}
		}
		keys := make([]string, 0, len(n))
		for key := range n {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		var out []string
		for _, key := range keys {
			out = append(out, jsonRecords(n[key], path+"."+key)...)
		}
		if len(out) == 0 {
			return []string{path + " {}"}
		}
		return out
	case []any:
		raw, _ := json.Marshal(n)
		if len(raw) <= docPageBytes {
			return []string{path + " " + string(raw)}
		}
		var out []string
		for i, item := range n {
			out = append(out, jsonRecords(item, fmt.Sprintf("%s[%d]", path, i))...)
		}
		if len(out) == 0 {
			return []string{path + " []"}
		}
		return out
	default:
		raw, _ := json.Marshal(n)
		return []string{path + " " + string(raw)}
	}
}

func packRecords(records []string) []string {
	var pages []string
	var buf strings.Builder
	flush := func() {
		if buf.Len() == 0 {
			return
		}
		pages = append(pages, buf.String())
		buf.Reset()
	}
	for _, rec := range records {
		rec = strings.TrimSpace(rec)
		if rec == "" {
			continue
		}
		if len(rec) > docPageBytes {
			flush()
			pages = append(pages, chunkRecord(rec)...)
			continue
		}
		if buf.Len() > 0 && buf.Len()+1+len(rec) > docPageBytes {
			flush()
		}
		if buf.Len() > 0 {
			buf.WriteByte('\n')
		}
		buf.WriteString(rec)
	}
	flush()
	return pages
}

func chunkRecord(rec string) []string {
	var pages []string
	for len(rec) > docPageBytes {
		cut := docPageBytes
		if i := strings.LastIndex(rec[:cut], "\n"); i > 0 {
			cut = i
		}
		pages = append(pages, rec[:cut])
		rec = strings.TrimSpace(rec[cut:])
	}
	if rec != "" {
		pages = append(pages, rec)
	}
	return pages
}

func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func uniqueStrings(in []string) []string {
	seen := map[string]struct{}{}
	var out []string
	for _, item := range in {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		if _, ok := seen[item]; ok {
			continue
		}
		seen[item] = struct{}{}
		out = append(out, item)
	}
	return out
}

type jsonDocTool struct{}

func (t *jsonDocTool) Name() string   { return "json_doc" }
func (t *jsonDocTool) ReadOnly() bool { return true }
func (t *jsonDocTool) Description() string {
	return "Read a large JSON or OpenAPI document that was ingested into complete pages. outline lists every page and tag. read returns one page, tag, schema, or operation without dropping the rest; use page or offset to continue."
}

func (t *jsonDocTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"required": ["operation"],
		"properties": {
			"operation": {"type": "string", "description": "outline, read, or extracts"},
			"doc_id": {"type": "string", "description": "Document id such as d1. Defaults to the latest document."},
			"page": {"type": "integer", "description": "1-based digest page"},
			"tag": {"type": "string", "description": "OpenAPI tag, for example Apps"},
			"schema": {"type": "string", "description": "Schema or definition name"},
			"path": {"type": "string", "description": "Request path such as /blue_admin/app"},
			"method": {"type": "string", "description": "HTTP method used with path"},
			"offset": {"type": "integer", "description": "Byte offset when a slice continues"}
		}
	}`)
}

func (t *jsonDocTool) Execute(ctx context.Context, rawArgs json.RawMessage) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	var args struct {
		Operation string `json:"operation"`
		DocID     string `json:"doc_id"`
		Page      int    `json:"page"`
		Tag       string `json:"tag"`
		Schema    string `json:"schema"`
		Path      string `json:"path"`
		Method    string `json:"method"`
		Offset    int    `json:"offset"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return "", fmt.Errorf("parse json_doc arguments: %w", err)
	}
	doc := resolveDoc(ctx, args.DocID)
	if doc == nil {
		return "", fmt.Errorf("no ingested JSON document %q", strings.TrimSpace(args.DocID))
	}
	switch strings.ToLower(strings.TrimSpace(args.Operation)) {
	case "outline", "list", "":
		return doc.manifest() + fmt.Sprintf("\nnext_page: %d", unreadPage(doc)), nil
	case "extracts":
		return sliceStored(fmt.Sprintf("extracts %s", doc.ID), strings.Join(doc.Extracts, "\n"), args.Offset), nil
	case "read":
		body := ""
		label := ""
		switch {
		case strings.TrimSpace(args.Path) != "":
			method := strings.ToUpper(strings.TrimSpace(args.Method))
			if method == "" {
				method = "GET"
			}
			key := method + " " + strings.TrimSpace(args.Path)
			body = doc.ByOp[key]
			label = key
			if body == "" {
				return "", fmt.Errorf("operation %s is not in document %s", key, doc.ID)
			}
		case strings.TrimSpace(args.Schema) != "":
			body = doc.BySchema[strings.TrimSpace(args.Schema)]
			label = args.Schema
			if body == "" {
				return "", fmt.Errorf("schema %q is not in document %s", args.Schema, doc.ID)
			}
		case strings.TrimSpace(args.Tag) != "":
			body = doc.ByTag[strings.TrimSpace(args.Tag)]
			label = "tag " + args.Tag
			if body == "" {
				return "", fmt.Errorf("tag %q is not in document %s", args.Tag, doc.ID)
			}
		case args.Page > 0:
			if args.Page > len(doc.Pages) {
				return "", fmt.Errorf("document %s has %d pages", doc.ID, len(doc.Pages))
			}
			body = doc.Pages[args.Page-1]
			label = fmt.Sprintf("page %d of %d", args.Page, len(doc.Pages))
		default:
			return doc.manifest(), nil
		}
		return sliceStored(doc.ID+" "+label, body, args.Offset), nil
	default:
		return "", fmt.Errorf("unknown json_doc operation %q", args.Operation)
	}
}

func resolveDoc(ctx context.Context, id string) *jsonDoc {
	session := docSession(ctx)
	jsonDocMu.Lock()
	defer jsonDocMu.Unlock()
	docs := jsonDocs[session]
	if len(docs) == 0 {
		return nil
	}
	id = strings.TrimSpace(id)
	if id == "" {
		best := 0
		for _, doc := range docs {
			n := 0
			fmt.Sscanf(doc.ID, "d%d", &n)
			if n >= best {
				best = n
				id = doc.ID
			}
		}
	}
	doc := docs[id]
	if doc == nil {
		return nil
	}
	copyDoc := *doc
	copyDoc.ByTag = doc.ByTag
	copyDoc.BySchema = doc.BySchema
	copyDoc.ByOp = doc.ByOp
	copyDoc.Pages = append([]string(nil), doc.Pages...)
	copyDoc.Extracts = append([]string(nil), doc.Extracts...)
	return &copyDoc
}

func unreadPage(doc *jsonDoc) int {
	if doc.Done {
		return 0
	}
	if doc.NextPage < 1 {
		return 1
	}
	return doc.NextPage
}

func sliceStored(label, body string, offset int) string {
	if offset < 0 {
		offset = 0
	}
	if offset > len(body) {
		offset = len(body)
	}
	rest := body[offset:]
	more := false
	if len(rest) > docPageBytes {
		cut := docPageBytes
		if i := strings.LastIndex(rest[:cut], "\n"); i > 0 {
			cut = i
		}
		rest = rest[:cut]
		more = true
	}
	var buf strings.Builder
	fmt.Fprintf(&buf, "%s\n%s", label, rest)
	if more {
		fmt.Fprintf(&buf, "\nnext_offset: %d", offset+len(rest))
	} else {
		buf.WriteString("\ncomplete: true")
	}
	return buf.String()
}
