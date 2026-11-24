package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/semay-cli/minig-v0/internal/textutil"
)

var (
	scriptTagRegex  = regexp.MustCompile(`(?is)<script.*?</script>`)
	styleTagRegex   = regexp.MustCompile(`(?is)<style.*?</style>`)
	htmlTagRegex    = regexp.MustCompile(`<[^>]+>`)
	blankLinesRegex = regexp.MustCompile(`\n{3,}`)
)

type webFetchTool struct{}

func (t *webFetchTool) Name() string   { return "web_fetch" }
func (t *webFetchTool) ReadOnly() bool { return true }
func (t *webFetchTool) Description() string {
	return "Fetch an external web page, runbook, or OpenAPI/API doc over HTTP and strip HTML into clean Markdown/text for context grounding."
}

func (t *webFetchTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"required": ["url"],
		"properties": {
			"url": {"type": "string", "description": "Target HTTP/HTTPS URL"},
			"max_bytes": {"type": "integer", "description": "Maximum bytes to fetch (default 32768, max 131072)"}
		}
	}`)
}

func (t *webFetchTool) Execute(ctx context.Context, rawArgs json.RawMessage) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}

	var args struct {
		URL      string `json:"url"`
		MaxBytes int    `json:"max_bytes"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return "", fmt.Errorf("parse web_fetch arguments: %w", err)
	}

	rawURL := strings.TrimSpace(args.URL)
	if rawURL == "" {
		return "", errors.New("url is required")
	}
	if !strings.HasPrefix(rawURL, "http://") && !strings.HasPrefix(rawURL, "https://") {
		return "", errors.New("url must begin with http:// or https://")
	}

	maxBytes := args.MaxBytes
	if maxBytes <= 0 {
		maxBytes = 32 * 1024
	}
	if maxBytes > 128*1024 {
		maxBytes = 128 * 1024
	}
	readLimit := maxBytes
	if strings.HasSuffix(strings.ToLower(rawURL), ".json") {
		readLimit = specReadLimit
	}

	reqCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("User-Agent", "minig/0.1.0 (web_fetch)")
	req.Header.Set("Accept", "text/html,application/xhtml+xml,text/plain,application/json;q=0.9")

	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("fetch %q: %w", rawURL, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("web_fetch %q returned HTTP %d %s", rawURL, resp.StatusCode, http.StatusText(resp.StatusCode))
	}

	contentType := strings.ToLower(resp.Header.Get("Content-Type"))
	if strings.Contains(contentType, "json") && readLimit < specReadLimit {
		readLimit = specReadLimit
	}

	rawContent, err := io.ReadAll(io.LimitReader(resp.Body, int64(readLimit)+1))
	if err != nil {
		return "", fmt.Errorf("read response from %q: %w", rawURL, err)
	}
	clipped := len(rawContent) > readLimit
	if clipped {
		rawContent = rawContent[:readLimit]
	}

	if index, ok := summarizeAPISpec(rawContent); ok {
		RememberScratch(ctx, "api_index", index)
		note := "Full index is stored in session_scratchpad key \"api_index\". Read it with session_scratchpad operation=get when a later step needs a path that is not in this preview.\n"
		preview := index
		if len(preview) > 6000 {
			preview = preview[:6000] + "\n...[index preview truncated]"
		}
		return note + preview, nil
	}

	truncated := clipped || len(rawContent) > maxBytes
	if len(rawContent) > maxBytes {
		rawContent = rawContent[:maxBytes]
	}

	isHTML := strings.Contains(contentType, "html") || strings.Contains(string(rawContent[:min(len(rawContent), 256)]), "<html")

	var result string
	if isHTML {
		result = cleanHTML(string(rawContent))
	} else {
		result = string(rawContent)
	}

	result = textutil.CompactWhitespace(result)
	if truncated {
		result += "\n...[truncated]"
	}
	return result, nil
}

const specReadLimit = 2 << 20

func summarizeAPISpec(raw []byte) (string, bool) {
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return "", false
	}
	if _, ok := doc["swagger"]; !ok {
		if _, ok := doc["openapi"]; !ok {
			return "", false
		}
	}
	paths, _ := doc["paths"].(map[string]any)
	if len(paths) == 0 {
		return "", false
	}

	type opLine struct {
		tag, method, path, summary, params string
	}
	var lines []opLine
	for path, item := range paths {
		methods, _ := item.(map[string]any)
		for _, method := range []string{"get", "post", "put", "patch", "delete"} {
			op, _ := methods[method].(map[string]any)
			if op == nil {
				continue
			}
			tag := "Other"
			if tags, _ := op["tags"].([]any); len(tags) > 0 {
				if name, _ := tags[0].(string); name != "" {
					tag = name
				}
			}
			summary, _ := op["summary"].(string)
			if summary == "" {
				summary, _ = op["operationId"].(string)
			}
			lines = append(lines, opLine{
				tag:     tag,
				method:  strings.ToUpper(method),
				path:    path,
				summary: textutil.CompactWhitespace(summary),
				params:  specParams(op["parameters"]),
			})
		}
	}
	if len(lines) == 0 {
		return "", false
	}
	sort.Slice(lines, func(i, j int) bool {
		if lines[i].tag != lines[j].tag {
			return lines[i].tag < lines[j].tag
		}
		if lines[i].path != lines[j].path {
			return lines[i].path < lines[j].path
		}
		return lines[i].method < lines[j].method
	})

	var buf strings.Builder
	fmt.Fprintf(&buf, "API index: %d operations, %d models.\n", len(lines), len(specModelNames(doc)))
	current := ""
	for _, line := range lines {
		if line.tag != current {
			if current != "" {
				buf.WriteString("\n")
			}
			current = line.tag
			fmt.Fprintf(&buf, "%s: ", current)
		} else {
			buf.WriteString("; ")
		}
		fmt.Fprintf(&buf, "%s %s", line.method, line.path)
		if line.summary != "" {
			fmt.Fprintf(&buf, " %s", line.summary)
		}
		if line.params != "" {
			fmt.Fprintf(&buf, " [%s]", line.params)
		}
	}
	if names := specModelNames(doc); len(names) > 0 {
		buf.WriteString("\nmodels: ")
		limit := len(names)
		if limit > 40 {
			limit = 40
		}
		buf.WriteString(strings.Join(names[:limit], ", "))
		if len(names) > limit {
			fmt.Fprintf(&buf, " (+%d more)", len(names)-limit)
		}
	}
	return buf.String(), true
}

func specParams(raw any) string {
	params, _ := raw.([]any)
	if len(params) == 0 {
		return ""
	}
	var parts []string
	for _, item := range params {
		p, _ := item.(map[string]any)
		if p == nil {
			continue
		}
		where, _ := p["in"].(string)
		if where != "query" && where != "path" {
			continue
		}
		name, _ := p["name"].(string)
		if name == "" {
			continue
		}
		if req, _ := p["required"].(bool); req {
			name += "*"
		}
		parts = append(parts, name)
		if len(parts) == 6 {
			break
		}
	}
	return strings.Join(parts, ",")
}

func specModelNames(doc map[string]any) []string {
	var names []string
	if defs, _ := doc["definitions"].(map[string]any); len(defs) > 0 {
		for name := range defs {
			names = append(names, name)
		}
	}
	if comps, _ := doc["components"].(map[string]any); len(comps) > 0 {
		if schemas, _ := comps["schemas"].(map[string]any); len(schemas) > 0 {
			for name := range schemas {
				names = append(names, name)
			}
		}
	}
	sort.Strings(names)
	return names
}

func cleanHTML(raw string) string {
	s := scriptTagRegex.ReplaceAllString(raw, "")
	s = styleTagRegex.ReplaceAllString(s, "")
	s = htmlTagRegex.ReplaceAllString(s, " ")
	s = html.UnescapeString(s)
	s = blankLinesRegex.ReplaceAllString(s, "\n\n")
	return strings.TrimSpace(s)
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
