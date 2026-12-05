package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/user"
	"regexp"
	"strings"
	"time"

	"github.com/semay-cli/minig-v0/internal/tlsconf"
)

// webSearchTool searches the web so an unfamiliar error, library API, or
// configuration problem is looked up instead of guessed. It uses a SearXNG
// instance when MINIG_SEARCH_URL is set, otherwise DuckDuckGo's HTML page.
// MINIG_WEB_SEARCH=off disables it.
type webSearchTool struct {
	client  *http.Client
	baseURL string // tests point this at a local server
}

func (t *webSearchTool) Name() string               { return "web_search" }
func (t *webSearchTool) ReadOnly() bool             { return true }
func (t *webSearchTool) MaxDuration() time.Duration { return 30 * time.Second }
func (t *webSearchTool) Description() string {
	return "Search the web for an error message, library or framework API, or configuration problem. Returns titles, URLs, and snippets; read a result with web_fetch. Local paths and user names are removed from the query."
}
func (t *webSearchTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"required": ["query"],
		"properties": {
			"query": {"type": "string", "description": "Search terms, e.g. the exact error message plus the library name"},
			"limit": {"type": "integer", "description": "Results to return (default 6, max 10)"}
		}
	}`)
}

type searchResult struct {
	Title, URL, Snippet string
}

func (t *webSearchTool) Execute(ctx context.Context, rawArgs json.RawMessage) (string, error) {
	if strings.EqualFold(strings.TrimSpace(os.Getenv("MINIG_WEB_SEARCH")), "off") {
		return "", errors.New("web_search is disabled (MINIG_WEB_SEARCH=off)")
	}
	var args struct {
		Query string `json:"query"`
		Limit int    `json:"limit"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return "", fmt.Errorf("parse web_search arguments: %w", err)
	}
	q := SanitizeQuery(args.Query)
	if q == "" {
		return "", errors.New("query must not be empty")
	}
	if args.Limit <= 0 {
		args.Limit = 6
	}
	if args.Limit > 10 {
		args.Limit = 10
	}
	results, err := t.search(ctx, q)
	if err != nil {
		return "", err
	}
	if len(results) == 0 {
		return "no results for: " + q, nil
	}
	if len(results) > args.Limit {
		results = results[:args.Limit]
	}
	var b strings.Builder
	fmt.Fprintf(&b, "query: %s\n", q)
	for i, r := range results {
		fmt.Fprintf(&b, "%d. %s\n   %s\n   %s\n", i+1, r.Title, r.URL, r.Snippet)
	}
	return b.String(), nil
}

// WebSearch runs one search for callers outside the tool loop (the build
// diagnosis looks an error up before asking the model for a fix).
func WebSearch(ctx context.Context, query string, limit int) ([]string, error) {
	if strings.EqualFold(strings.TrimSpace(os.Getenv("MINIG_WEB_SEARCH")), "off") {
		return nil, errors.New("web search disabled")
	}
	t := &webSearchTool{}
	results, err := t.search(ctx, SanitizeQuery(query))
	if err != nil {
		return nil, err
	}
	var out []string
	for i, r := range results {
		if i >= limit {
			break
		}
		out = append(out, r.Title+" — "+r.URL+"\n  "+r.Snippet)
	}
	return out, nil
}

func (t *webSearchTool) search(ctx context.Context, q string) ([]searchResult, error) {
	client := t.client
	if client == nil {
		c, err := tlsconf.Client(tlsconf.Web, 15*time.Second, false)
		if err != nil {
			return nil, err
		}
		client = c
	}
	if searx := strings.TrimSpace(os.Getenv("MINIG_SEARCH_URL")); searx != "" && t.baseURL == "" {
		return searxSearch(ctx, client, searx, q)
	}
	base := t.baseURL
	if base == "" {
		base = "https://html.duckduckgo.com/html/"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"?q="+url.QueryEscape(q), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64) minig")
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("search request failed: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("search returned HTTP %d", resp.StatusCode)
	}
	return parseDDG(string(body)), nil
}

var (
	ddgLink    = regexp.MustCompile(`(?s)class="result__a"[^>]*href="([^"]+)"[^>]*>(.*?)</a>`)
	ddgLinkAlt = regexp.MustCompile(`(?s)href="([^"]+)"[^>]*class="result__a"[^>]*>(.*?)</a>`)
	ddgSnippet = regexp.MustCompile(`(?s)class="result__snippet"[^>]*>(.*?)</a>`)
	tagPattern = regexp.MustCompile(`<[^>]+>`)
)

func parseDDG(page string) []searchResult {
	links := ddgLink.FindAllStringSubmatch(page, -1)
	if len(links) == 0 {
		links = ddgLinkAlt.FindAllStringSubmatch(page, -1)
	}
	snippets := ddgSnippet.FindAllStringSubmatch(page, -1)
	var out []searchResult
	for i, m := range links {
		r := searchResult{URL: ddgTarget(m[1]), Title: flatText(m[2])}
		if i < len(snippets) {
			r.Snippet = flatText(snippets[i][1])
		}
		if r.URL != "" && r.Title != "" && !strings.Contains(r.URL, "duckduckgo.com/y.js") {
			out = append(out, r)
		}
	}
	return out
}

// ddgTarget unwraps DuckDuckGo's redirect link to the real result URL.
func ddgTarget(href string) string {
	href = html.UnescapeString(href)
	if strings.HasPrefix(href, "//") {
		href = "https:" + href
	}
	u, err := url.Parse(href)
	if err != nil {
		return href
	}
	if target := u.Query().Get("uddg"); target != "" {
		return target
	}
	return href
}

func flatText(s string) string {
	return strings.Join(strings.Fields(html.UnescapeString(tagPattern.ReplaceAllString(s, ""))), " ")
}

func searxSearch(ctx context.Context, client *http.Client, base, q string) ([]searchResult, error) {
	u := strings.TrimRight(base, "/") + "/search?format=json&q=" + url.QueryEscape(q)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("search request failed: %w", err)
	}
	defer resp.Body.Close()
	var doc struct {
		Results []struct {
			Title   string `json:"title"`
			URL     string `json:"url"`
			Content string `json:"content"`
		} `json:"results"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&doc); err != nil {
		return nil, fmt.Errorf("decode search results: %w", err)
	}
	var out []searchResult
	for _, r := range doc.Results {
		out = append(out, searchResult{Title: r.Title, URL: r.URL, Snippet: strings.Join(strings.Fields(r.Content), " ")})
	}
	return out, nil
}

var (
	homePath  = regexp.MustCompile(`(?:/home|/Users)/[^/\s]+(?:/[^\s/'"]+)*/?`)
	absPathRe = regexp.MustCompile(`(?:/[^\s/'"]+){2,}`)
	emailRe   = regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}`)
)

// SanitizeQuery removes what identifies the user or their machine before a
// query leaves it: home paths and other absolute paths (only the file name is
// kept), e-mail addresses, and the OS user name.
func SanitizeQuery(q string) string {
	q = emailRe.ReplaceAllString(q, "")
	keepBase := func(p string) string {
		p = strings.TrimRight(p, "/")
		if i := strings.LastIndex(p, "/"); i >= 0 {
			return p[i+1:]
		}
		return p
	}
	q = homePath.ReplaceAllStringFunc(q, keepBase)
	q = absPathRe.ReplaceAllStringFunc(q, keepBase)
	if u, err := user.Current(); err == nil && len(u.Username) > 2 {
		q = regexp.MustCompile(`(?i)\b`+regexp.QuoteMeta(u.Username)+`\b`).ReplaceAllString(q, "")
	}
	q = strings.Join(strings.Fields(q), " ")
	if len(q) > 300 {
		q = q[:300]
	}
	return q
}
