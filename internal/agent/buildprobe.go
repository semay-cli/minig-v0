package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/semay-cli/minig-v0/internal/tlsconf"
)

// apiBasePrefixes are path prefixes tried when the spec does not say where the
// API is mounted. Many backends serve docs at the origin and the API under one
// of these.
var apiBasePrefixes = []string{"", "/api/v1", "/api", "/v1"}

type specProbe struct {
	host, scheme, basePath string
	path                   string
	query                  url.Values
}

// readSpecProbe picks the first GET operation without path parameters and
// fills required page/size style query parameters.
func readSpecProbe(root string) (specProbe, error) {
	raw, err := os.ReadFile(filepath.Join(root, "spec", "doc.json"))
	if err != nil {
		return specProbe{}, fmt.Errorf("spec/doc.json is missing")
	}
	var doc struct {
		Host     string                                `json:"host"`
		Schemes  []string                              `json:"schemes"`
		BasePath string                                `json:"basePath"`
		Paths    map[string]map[string]json.RawMessage `json:"paths"`
	}
	if json.Unmarshal(raw, &doc) != nil {
		return specProbe{}, fmt.Errorf("spec/doc.json is not readable")
	}
	paths := make([]string, 0, len(doc.Paths))
	for p := range doc.Paths {
		if !strings.Contains(p, "{") && doc.Paths[p]["get"] != nil {
			paths = append(paths, p)
		}
	}
	sort.Strings(paths)
	if len(paths) == 0 {
		return specProbe{}, fmt.Errorf("no GET operation without path parameters")
	}
	var op struct {
		Parameters []struct {
			Name     string `json:"name"`
			In       string `json:"in"`
			Required bool   `json:"required"`
		} `json:"parameters"`
	}
	_ = json.Unmarshal(doc.Paths[paths[0]]["get"], &op)
	q := url.Values{}
	for _, p := range op.Parameters {
		if p.In == "query" && p.Required {
			switch strings.ToLower(p.Name) {
			case "page":
				q.Set(p.Name, "1")
			case "size", "limit", "page_size", "per_page":
				q.Set(p.Name, "10")
			}
		}
	}
	sp := specProbe{host: doc.Host, basePath: strings.TrimRight(doc.BasePath, "/"), path: paths[0], query: q}
	if len(doc.Schemes) > 0 {
		sp.scheme = doc.Schemes[0]
	}
	return sp, nil
}

func probeGET(ctx context.Context, target string) (int, string, string, error) {
	cctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodGet, target, nil)
	if err != nil {
		return 0, "", "", err
	}
	client, err := tlsconf.Client(tlsconf.Local, 0, false)
	if err != nil {
		return 0, "", "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, "", "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
	return resp.StatusCode, resp.Header.Get("Content-Type"), strings.Join(strings.Fields(string(body)), " "), nil
}

func (sp specProbe) url(base string) string {
	target := base + sp.path
	if len(sp.query) > 0 {
		target += "?" + sp.query.Encode()
	}
	return target
}

// discoverAPIBase finds where the documented paths are actually served. It
// tries the spec host and basePath, then the spec origin with common prefixes,
// and accepts the first JSON answer that is not 404 or 5xx. A 401 or 403
// counts: the route exists and only needs a token.
func discoverAPIBase(ctx context.Context, root, specURL string) (string, string) {
	sp, err := readSpecProbe(root)
	if err != nil {
		return "", "not probed: " + err.Error()
	}
	var candidates []string
	if sp.host != "" {
		scheme := sp.scheme
		if scheme == "" {
			scheme = "http"
		}
		candidates = append(candidates, scheme+"://"+sp.host+sp.basePath)
	}
	if u, err := url.Parse(specURL); err == nil && u.Host != "" {
		origin := u.Scheme + "://" + u.Host
		if sp.basePath != "" {
			candidates = append(candidates, origin+sp.basePath)
		}
		for _, prefix := range apiBasePrefixes {
			candidates = append(candidates, origin+prefix)
		}
	}
	var tried []string
	seen := map[string]bool{}
	for _, base := range candidates {
		if seen[base] {
			continue
		}
		seen[base] = true
		status, ctype, _, err := probeGET(ctx, sp.url(base))
		if err != nil {
			tried = append(tried, base+" unreachable")
			continue
		}
		tried = append(tried, fmt.Sprintf("%s HTTP %d", base, status))
		if status != http.StatusNotFound && status < 500 && strings.Contains(ctype, "json") {
			return base, fmt.Sprintf("GET %s answered HTTP %d. Tried: %s", sp.path, status, strings.Join(tried, "; "))
		}
	}
	return "", "no candidate base served " + sp.path + ". Tried: " + strings.Join(tried, "; ")
}

func apiBasePath(root string) string { return filepath.Join(root, ".minig", "api-base") }

// ensureAPIBase discovers the API base once per workspace and caches it.
func (e *Engine) ensureAPIBase(ctx context.Context, root, specURL string) string {
	if raw, err := os.ReadFile(apiBasePath(root)); err == nil {
		if base := strings.TrimSpace(string(raw)); base != "" {
			return base
		}
	}
	base, note := discoverAPIBase(ctx, root, specURL)
	e.emit(Event{Kind: EventToolResult, TaskID: "api_base", Message: "api base: " + firstNonEmpty(base, "(not found)") + " — " + note})
	if base == "" {
		return ""
	}
	_ = os.MkdirAll(filepath.Join(root, ".minig"), 0o755)
	_ = os.WriteFile(apiBasePath(root), []byte(base+"\n"), 0o644)
	return base
}

// envBase reads VITE_API_BASE_URL from .env.example.
func envBase(root string) string {
	env, err := os.ReadFile(filepath.Join(root, ".env.example"))
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(env), "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok && k == "VITE_API_BASE_URL" {
			return strings.TrimRight(strings.TrimSpace(v), "/")
		}
	}
	return ""
}

// probeBackend sends one real GET through the configured base and reports the
// result. It proves connectivity, not correctness, and the report says so.
func probeBackend(ctx context.Context, root string) string {
	base := envBase(root)
	if base == "" {
		return "not run: VITE_API_BASE_URL is not set in .env.example"
	}
	sp, err := readSpecProbe(root)
	if err != nil {
		return "not run: " + err.Error()
	}
	target := sp.url(base)
	status, _, body, err := probeGET(ctx, target)
	if err != nil {
		return fmt.Sprintf("GET %s (no token): unreachable: %v", target, err)
	}
	return fmt.Sprintf("GET %s (no token): HTTP %d %s", target, status, body)
}

// writeVerification records what was actually checked, so the README's claims
// can be compared with real results.
func writeVerification(root string, results []TaskResult, finished bool, probe string) {
	if strings.TrimSpace(root) == "" {
		return
	}
	var buf strings.Builder
	buf.WriteString("# Verification results\n\nWritten by minig after the build checklist. Each line is a command that ran, with its result.\n\n")
	for _, r := range results {
		fmt.Fprintf(&buf, "- [%s] %s: %s\n", r.Status, r.Task.Goal, clip(r.Output, 200))
	}
	fmt.Fprintf(&buf, "\nChecklist finished: %t\n\n## Live backend probe\n\n%s\n\n", finished, probe)
	buf.WriteString("This probe shows only that the backend answered. Login, CRUD, and per-screen behavior need a real account and were not exercised by minig.\n")
	_ = os.WriteFile(filepath.Join(root, "VERIFICATION.md"), []byte(buf.String()), 0o644)
}
