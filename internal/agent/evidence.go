package agent

import (
	"bufio"
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/semay-cli/minig-v0/internal/textutil"
	"github.com/semay-cli/minig-v0/internal/tool/builtin"
)

// Stage 1: gather ground truth before planning. The planner gets an
// EVIDENCE_SUMMARY of related earlier work (COMPACT_CONTEXT), the repository's
// own rules (AGENTS.md, else README), the files and symbols the request is
// about with their tests, the entry points, and a web search for an error
// message quoted in the request. Go collects all of it; nothing is guessed.

// webLookup is the web search used outside the tool loop; tests replace it.
var webLookup = builtin.WebSearch

const maxEvidenceBytes = 4200

type evidence struct {
	prior       string
	conventions string
	convSource  string
	terms       []string
	hits        []fileHit
	tests       []string
	entries     []string
	webQuery    string
	web         []string
}

type fileHit struct {
	path  string
	score int
	lines []string
}

func (e *Engine) gatherEvidence(ctx context.Context, request, prior string) evidence {
	root := e.cfg.WorkspaceRoot
	ev := evidence{prior: prior}
	if strings.TrimSpace(root) == "" {
		return ev
	}
	ev.convSource, ev.conventions = repoConventions(root)
	ev.terms = searchTerms(request, 6)
	ev.hits = searchCodebase(root, ev.terms, 8)
	ev.tests = relatedTests(root, ev.hits)
	ev.entries = entryPoints(root)
	if q := quotedError(request); q != "" {
		sctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		hits, err := webLookup(sctx, q, 3)
		cancel()
		if err == nil && len(hits) > 0 {
			ev.webQuery, ev.web = builtin.SanitizeQuery(q), hits
		}
	}
	return ev
}

// Summary is the EVIDENCE_SUMMARY block the planner reads.
func (ev evidence) Summary() string {
	var b strings.Builder
	b.WriteString("EVIDENCE_SUMMARY\n")
	if ev.prior != "" {
		b.WriteString("Prior context (earlier tasks this request builds on):\n" + textutil.TruncateBytes(ev.prior, 1400) + "\n")
	}
	if ev.conventions != "" {
		fmt.Fprintf(&b, "Repo rules (%s):\n%s\n", ev.convSource, ev.conventions)
	}
	if len(ev.hits) > 0 {
		fmt.Fprintf(&b, "Relevant files (searched for: %s):\n", strings.Join(ev.terms, ", "))
		for _, h := range ev.hits {
			fmt.Fprintf(&b, "- %s\n", h.path)
			for _, l := range h.lines {
				fmt.Fprintf(&b, "    %s\n", l)
			}
		}
	} else if len(ev.terms) > 0 {
		fmt.Fprintf(&b, "No file matches: %s\n", strings.Join(ev.terms, ", "))
	}
	if len(ev.tests) > 0 {
		fmt.Fprintf(&b, "Tests for those files: %s\n", strings.Join(ev.tests, ", "))
	}
	if len(ev.entries) > 0 {
		fmt.Fprintf(&b, "Entry points: %s\n", strings.Join(ev.entries, ", "))
	}
	if len(ev.web) > 0 {
		fmt.Fprintf(&b, "Web search for %q:\n%s\n", ev.webQuery, strings.Join(ev.web, "\n"))
	}
	out := b.String()
	if len(out) > maxEvidenceBytes {
		out = out[:maxEvidenceBytes] + "\n…"
	}
	return out
}

// Files is the short list of relevant files a worker step is told about.
func (ev evidence) Files() []string {
	var out []string
	for _, h := range ev.hits {
		out = append(out, h.path)
	}
	return out
}

// repoConventions reads the repository's instructions for agents: AGENTS.md
// first, then the head of README.md.
func repoConventions(root string) (string, string) {
	for _, name := range []string{"AGENTS.md", "agents.md", "AGENT.md"} {
		if raw, err := os.ReadFile(filepath.Join(root, name)); err == nil && len(strings.TrimSpace(string(raw))) > 0 {
			return name, headText(string(raw), 2000)
		}
	}
	for _, name := range []string{"README.md", "readme.md", "README"} {
		if raw, err := os.ReadFile(filepath.Join(root, name)); err == nil && len(strings.TrimSpace(string(raw))) > 0 {
			return name + " (no AGENTS.md)", headText(string(raw), 1200)
		}
	}
	return "", ""
}

// headText keeps the first n bytes of non-empty lines.
func headText(s string, n int) string {
	var b strings.Builder
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimRight(line, " \t\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		if b.Len()+len(line)+1 > n {
			b.WriteString("…")
			break
		}
		b.WriteString(line + "\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

var (
	termPattern = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_./-]*[A-Za-z0-9_]`)
	stopwords   = map[string]bool{}
)

func init() {
	for _, w := range strings.Fields(`the and for with that this from into onto when what which where while there their them they then than have has had are was were will would should could can cannot must make makes made use used using add adds added fix fixes fixed run runs build builds check checks change changes update updates create creates write writes read reads file files code project repo repository please want need needs also just like only some any all each every more most other such very your our you not but out get got set new old now its it's does did done doing work works working thing things way all show shows list lists find found see look help able about after before again same into over under because make sure error errors issue issues problem problems function functions method value values page app application agent task tasks step steps test tests`) {
		stopwords[w] = true
	}
}

// searchTerms picks the words of a request worth searching the code for:
// identifiers and file names first, then rarer long words.
func searchTerms(text string, n int) []string {
	type term struct {
		w     string
		score int
		pos   int
	}
	seen := map[string]bool{}
	var terms []term
	for i, w := range termPattern.FindAllString(text, -1) {
		lw := strings.ToLower(w)
		if len(w) < 4 || stopwords[lw] || seen[lw] || strings.HasPrefix(lw, "http") {
			continue
		}
		seen[lw] = true
		score := 1
		if strings.ContainsAny(w, "_./") || hasInnerUpper(w) || strings.ContainsAny(w, "0123456789") {
			score = 3
		} else if len(w) >= 7 {
			score = 2
		}
		terms = append(terms, term{w, score, i})
	}
	sort.SliceStable(terms, func(i, j int) bool {
		if terms[i].score != terms[j].score {
			return terms[i].score > terms[j].score
		}
		return terms[i].pos < terms[j].pos
	})
	var out []string
	for _, t := range terms {
		if len(out) == n {
			break
		}
		out = append(out, strings.Trim(t.w, "./-"))
	}
	return out
}

func hasInnerUpper(w string) bool {
	for i, r := range w {
		if i > 0 && unicode.IsUpper(r) {
			return true
		}
	}
	return false
}

var (
	evidenceSkipDirs = map[string]bool{"node_modules": true, ".git": true, "vendor": true, "dist": true, "build": true, ".next": true, "target": true, ".venv": true, "venv": true, "__pycache__": true, ".minig": true, "coverage": true, ".cache": true, "bin": true}
	textExts         = map[string]bool{".go": true, ".ts": true, ".tsx": true, ".js": true, ".jsx": true, ".mjs": true, ".cjs": true, ".py": true, ".rb": true, ".rs": true, ".java": true, ".kt": true, ".cs": true, ".php": true, ".vue": true, ".svelte": true, ".css": true, ".scss": true, ".html": true, ".sql": true, ".prisma": true, ".graphql": true, ".gql": true, ".json": true, ".yaml": true, ".yml": true, ".toml": true, ".md": true, ".sh": true, ".env": true, ".proto": true, ".c": true, ".h": true, ".cpp": true, ".swift": true}
	definition       = regexp.MustCompile(`^\s*(?:export\s+)?(?:default\s+)?(?:async\s+)?(?:func|function|class|def|type|interface|const|let|var|struct|enum|fn|pub fn|public|private|CREATE TABLE)\b`)
)

const (
	maxSearchFiles = 6000
	maxSearchBytes = 40 << 20
	maxFileBytes   = 512 << 10
)

// searchCodebase ranks files by how strongly they match the terms: a file
// name hit beats a definition, which beats a plain mention.
func searchCodebase(root string, terms []string, n int) []fileHit {
	if len(terms) == 0 {
		return nil
	}
	lower := make([]string, len(terms))
	for i, t := range terms {
		lower[i] = strings.ToLower(t)
	}
	var hits []fileHit
	files, readBytes := 0, 0
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if p != root && (evidenceSkipDirs[d.Name()] || strings.HasPrefix(d.Name(), ".")) {
				return filepath.SkipDir
			}
			return nil
		}
		if files >= maxSearchFiles || readBytes >= maxSearchBytes {
			return filepath.SkipAll
		}
		if !textExts[strings.ToLower(filepath.Ext(p))] || strings.HasSuffix(p, ".min.js") || strings.HasSuffix(d.Name(), "lock.json") {
			return nil
		}
		info, err := d.Info()
		if err != nil || info.Size() > maxFileBytes {
			return nil
		}
		files++
		rel, _ := filepath.Rel(root, p)
		h := fileHit{path: filepath.ToSlash(rel)}
		lowRel := strings.ToLower(h.path)
		for _, t := range lower {
			if strings.Contains(strings.ToLower(filepath.Base(lowRel)), t) || strings.Contains(lowRel, t) && strings.Contains(t, "/") {
				h.score += 6
			}
		}
		f, err := os.Open(p)
		if err != nil {
			return nil
		}
		defer f.Close()
		readBytes += int(info.Size())
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 64<<10), 1<<20)
		lineNo := 0
		var defs, mentions []string
		for sc.Scan() {
			lineNo++
			line := sc.Text()
			low := strings.ToLower(line)
			for _, t := range lower {
				if !strings.Contains(low, t) {
					continue
				}
				snippet := fmt.Sprintf("%d: %s", lineNo, clip(strings.TrimSpace(line), 140))
				if definition.MatchString(line) {
					h.score += 3
					if len(defs) < 2 {
						defs = append(defs, snippet)
					}
				} else {
					h.score++
					if len(mentions) < 2 {
						mentions = append(mentions, snippet)
					}
				}
				break
			}
			if h.score > 60 {
				break
			}
		}
		if h.score == 0 {
			return nil
		}
		h.lines = append(defs, mentions...)
		if len(h.lines) > 2 {
			h.lines = h.lines[:2]
		}
		hits = append(hits, h)
		return nil
	})
	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].score != hits[j].score {
			return hits[i].score > hits[j].score
		}
		return hits[i].path < hits[j].path
	})
	if len(hits) > n {
		hits = hits[:n]
	}
	return hits
}

// relatedTests finds the test files that sit next to the matched files.
func relatedTests(root string, hits []fileHit) []string {
	var out []string
	seen := map[string]bool{}
	for _, h := range hits {
		dir, base := filepath.Split(h.path)
		ext := filepath.Ext(base)
		stem := strings.TrimSuffix(base, ext)
		if strings.Contains(stem, "_test") || strings.Contains(stem, ".test") || strings.Contains(stem, ".spec") {
			if !seen[h.path] {
				seen[h.path] = true
				out = append(out, h.path)
			}
			continue
		}
		for _, cand := range []string{stem + "_test" + ext, stem + ".test" + ext, stem + ".spec" + ext, "test_" + stem + ext, "__tests__/" + stem + ".test" + ext} {
			p := filepath.ToSlash(filepath.Join(dir, cand))
			if seen[p] {
				continue
			}
			if _, err := os.Stat(filepath.Join(root, p)); err == nil {
				seen[p] = true
				out = append(out, p)
			}
		}
	}
	return firstN(out, 6)
}

// entryPoints lists the files a program starts from.
func entryPoints(root string) []string {
	var out []string
	for _, p := range []string{"main.go", "src/main.tsx", "src/main.ts", "src/main.jsx", "src/main.js", "src/index.tsx", "src/index.ts", "src/index.js", "src/App.tsx", "src/App.jsx", "src/app/page.tsx", "app/page.tsx", "pages/index.tsx", "index.js", "server.js", "src/server.ts", "app.py", "main.py", "manage.py", "src/main.rs", "src/lib.rs"} {
		if _, err := os.Stat(filepath.Join(root, p)); err == nil {
			out = append(out, p)
		}
	}
	if matches, _ := filepath.Glob(filepath.Join(root, "cmd", "*", "main.go")); len(matches) > 0 {
		for _, m := range firstN(matches, 4) {
			rel, _ := filepath.Rel(root, m)
			out = append(out, filepath.ToSlash(rel))
		}
	}
	return out
}

// codeError matches an error message as a program prints it, not the word
// "error" in a sentence.
var codeError = regexp.MustCompile(`(?m)(?:\b[A-Z][A-Za-z]*(?:Error|Exception)\b:?[^\n]{6,}|\berror TS\d+:[^\n]+|\bpanic: [^\n]+|Traceback \(most recent call last\)[^\n]*|\bERR_[A-Z_]{3,}[^\n]*|\bE(?:ADDRINUSE|ACCES|NOENT|CONNREFUSED|PERM)\b[^\n]*|Cannot find module [^\n]+|Module not found[^\n]*|is not defined\b[^\n]*|undefined: [^\n]+|cannot use [^\n]+|SyntaxError[^\n]*|failed to compile[^\n]*|command not found[^\n]*)`)

var sentenceEnd = regexp.MustCompile(`[.;]\s+[A-Z]|;\s`)

// quotedError is the error message a request quotes, worth a web search.
func quotedError(text string) string {
	m := codeError.FindString(text)
	if m == "" {
		return ""
	}
	if loc := sentenceEnd.FindStringIndex(m); loc != nil {
		m = m[:loc[0]] // the request's own words after the message
	}
	return clip(strings.TrimSpace(m), 160)
}

// describe is the one-line evidence report shown when planning starts.
func (ev evidence) describe() string {
	var parts []string
	if ev.prior != "" {
		parts = append(parts, "prior context attached")
	}
	if ev.convSource != "" {
		parts = append(parts, "rules from "+ev.convSource)
	}
	if len(ev.hits) > 0 {
		parts = append(parts, fmt.Sprintf("%d relevant file(s): %s", len(ev.hits), strings.Join(firstN(ev.Files(), 4), ", ")))
	} else if len(ev.terms) > 0 {
		parts = append(parts, "no file matches "+strings.Join(ev.terms, ", "))
	}
	if len(ev.web) > 0 {
		parts = append(parts, fmt.Sprintf("web search for %q", ev.webQuery))
	}
	if len(parts) == 0 {
		return "evidence: nothing found to ground the plan"
	}
	return "evidence: " + strings.Join(parts, "; ")
}
