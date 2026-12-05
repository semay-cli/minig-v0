package builtin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"github.com/semay-cli/minig-v0/internal/tlsconf"
)

// browserCheckTool loads a page in headless Chrome and reports what actually
// rendered after JavaScript ran: the title, the visible text, and console
// errors. It fails when the page is blank, throws, or lacks expected text, so
// "build passed and the server answered 200" is never taken as a working UI.
type browserCheckTool struct{}

func (t *browserCheckTool) Name() string               { return "browser_check" }
func (t *browserCheckTool) ReadOnly() bool             { return true }
func (t *browserCheckTool) MaxDuration() time.Duration { return 90 * time.Second }
func (t *browserCheckTool) Description() string {
	return "Open a URL in headless Chrome and verify what rendered after JavaScript ran: title, visible text, element count, console errors, uncaught exceptions, failed resource loads. The first line is RESULT: PASS, or RESULT: FAIL with the problems (blank page, uncaught exception, failed resource, missing expect_text). Use it as the end-to-end check for a web UI."
}
func (t *browserCheckTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"required": ["url"],
		"properties": {
			"url": {"type": "string", "description": "http(s) URL, e.g. http://127.0.0.1:5173/login"},
			"expect_text": {"type": "array", "items": {"type": "string"}, "description": "Texts that must appear in the rendered page"},
			"wait_ms": {"type": "integer", "description": "Time for scripts and requests to settle (default 6000, max 30000)"},
			"viewport": {"type": "string", "description": "desktop (default) or mobile"}
		}
	}`)
}

// ChromePath finds a Chrome or Chromium binary; MINIG_CHROME overrides.
func ChromePath() string {
	if p := strings.TrimSpace(os.Getenv("MINIG_CHROME")); p != "" {
		return p
	}
	for _, name := range []string{"google-chrome", "google-chrome-stable", "chromium", "chromium-browser", "chrome"} {
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
	}
	return ""
}

// PageReport is what a headless render showed.
type PageReport struct {
	Title       string
	Text        string
	Elements    int
	Console     []string // console errors and warnings
	Uncaught    []string
	FailedLoads []string
	Missing     []string
	// EmptyRoot is true when the app's mount node (#root, #app, #__next) is
	// still empty after scripts ran.
	EmptyRoot bool
}

// Problems lists why the page does not count as working.
func (p PageReport) Problems() []string {
	var out []string
	if strings.TrimSpace(p.Text) == "" || p.EmptyRoot {
		out = append(out, "the page rendered no visible content (blank page or app did not mount)")
	}
	for _, u := range p.Uncaught {
		out = append(out, "uncaught exception: "+u)
	}
	for _, f := range p.FailedLoads {
		out = append(out, "failed resource: "+f)
	}
	for _, m := range p.Missing {
		out = append(out, "expected text not rendered: "+m)
	}
	return out
}

func (t *browserCheckTool) Execute(ctx context.Context, rawArgs json.RawMessage) (string, error) {
	var args struct {
		URL        string   `json:"url"`
		ExpectText []string `json:"expect_text"`
		WaitMS     int      `json:"wait_ms"`
		Viewport   string   `json:"viewport"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return "", fmt.Errorf("parse browser_check arguments: %w", err)
	}
	rep, err := RenderPage(ctx, args.URL, args.WaitMS, args.Viewport, args.ExpectText)
	if err != nil {
		return "", err
	}
	// A check that ran is a finding either way; only a check that could not
	// run is a tool error. A failing page is reported, not retried.
	if problems := rep.Problems(); len(problems) > 0 {
		return "RESULT: FAIL: " + strings.Join(problems, "; ") + "\n" + rep.String(), nil
	}
	return "RESULT: PASS: the page rendered content with no uncaught errors\n" + rep.String(), nil
}

func (p PageReport) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "title: %s\nelements: %d\n", p.Title, p.Elements)
	if len(p.Console) > 0 {
		b.WriteString("console:\n- " + strings.Join(p.Console, "\n- ") + "\n")
	}
	if len(p.Uncaught) > 0 {
		b.WriteString("uncaught:\n- " + strings.Join(p.Uncaught, "\n- ") + "\n")
	}
	if len(p.FailedLoads) > 0 {
		b.WriteString("failed loads:\n- " + strings.Join(p.FailedLoads, "\n- ") + "\n")
	}
	if len(p.Missing) > 0 {
		b.WriteString("missing text: " + strings.Join(p.Missing, ", ") + "\n")
	}
	text := p.Text
	if len(text) > 2500 {
		text = text[:2500] + " …"
	}
	b.WriteString("visible text:\n" + text + "\n")
	return b.String()
}

var (
	consoleLine = regexp.MustCompile(`CONSOLE(?:\(\d+\)|:\d+)\]\s*"(.*)",\s*source:\s*(\S*)`)
	titleTag    = regexp.MustCompile(`(?is)<title[^>]*>(.*?)</title>`)
	dropBlocks  = regexp.MustCompile(`(?is)<(script|style|noscript|template)[^>]*>.*?</(script|style|noscript|template)>`)
	openTag     = regexp.MustCompile(`<[a-zA-Z][^>]*>`)
	emptyMount  = regexp.MustCompile(`<div[^>]*\bid="(?:root|app|__next)"[^>]*>\s*</div>`)
)

// RenderPage loads url in headless Chrome and parses the rendered DOM and the
// console log.
func RenderPage(ctx context.Context, rawURL string, waitMS int, viewport string, expect []string) (PageReport, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return PageReport{}, errors.New("url must be an http(s) URL")
	}
	chrome := ChromePath()
	if chrome == "" {
		return PageReport{}, errors.New("no Chrome or Chromium found; install one or set MINIG_CHROME")
	}
	if waitMS <= 0 {
		waitMS = 6000
	}
	if waitMS > 30000 {
		waitMS = 30000
	}
	size := "1280,900"
	if strings.EqualFold(viewport, "mobile") {
		size = "390,844"
	}
	profile, err := os.MkdirTemp("", "minig-chrome-")
	if err != nil {
		return PageReport{}, err
	}
	defer os.RemoveAll(profile)
	runCtx, cancel := context.WithTimeout(ctx, time.Duration(waitMS)*time.Millisecond+45*time.Second)
	defer cancel()
	tlsArgs, err := tlsconf.BrowserArgs()
	if err != nil {
		return PageReport{}, err
	}
	args := append([]string{
		"--headless=new", "--disable-gpu", "--no-first-run", "--no-default-browser-check",
		"--disable-extensions", "--disable-background-networking", "--user-data-dir=" + profile,
		"--window-size=" + size, "--enable-logging=stderr", "--v=0"}, tlsArgs...)
	args = append(args, fmt.Sprintf("--virtual-time-budget=%d", waitMS), "--dump-dom", u.String())
	cmd := exec.CommandContext(runCtx, chrome, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil && stdout.Len() == 0 {
		return PageReport{}, fmt.Errorf("chrome could not load %s: %v %s", u, err, clipText(stderr.String(), 300))
	}
	rep := parseRender(stdout.String(), stderr.String())
	lower := strings.ToLower(rep.Text)
	for _, want := range expect {
		if w := strings.TrimSpace(want); w != "" && !strings.Contains(lower, strings.ToLower(w)) {
			rep.Missing = append(rep.Missing, w)
		}
	}
	return rep, nil
}

func parseRender(dom, log string) PageReport {
	var rep PageReport
	if m := titleTag.FindStringSubmatch(dom); m != nil {
		rep.Title = flatText(m[1])
	}
	body := dom
	if i := strings.Index(strings.ToLower(body), "<body"); i >= 0 {
		body = body[i:]
	}
	body = dropBlocks.ReplaceAllString(body, " ")
	rep.Elements = len(openTag.FindAllString(body, -1))
	rep.EmptyRoot = emptyMount.MatchString(body)
	rep.Text = flatText(body)
	seen := map[string]bool{}
	for _, line := range strings.Split(log, "\n") {
		m := consoleLine.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		msg := strings.TrimSpace(m[1])
		if msg == "" || seen[msg] {
			continue
		}
		seen[msg] = true
		switch {
		case strings.HasPrefix(msg, "Uncaught"):
			rep.Uncaught = append(rep.Uncaught, clipText(msg, 300))
		case strings.Contains(msg, "Failed to load resource"):
			rep.FailedLoads = append(rep.FailedLoads, clipText(msg+" "+m[2], 300))
		default:
			rep.Console = append(rep.Console, clipText(msg, 300))
		}
		if len(seen) > 40 {
			break
		}
	}
	return rep
}
