package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/semay-cli/minig-v0/internal/budget"
	"github.com/semay-cli/minig-v0/internal/llm"
	"github.com/semay-cli/minig-v0/internal/textutil"
)

// /agentmd: Go inspects the repository (layout, manifests, scripts, configs,
// CI steps, tests, conventions) and the model writes AGENTS.md from those
// facts only. Every command and path in the result is checked against the
// repository; what the facts do not support is sent back once for repair and
// then removed, so the file never tells an agent to run something that does
// not exist.

const agentMDSystemPrompt = `You write AGENTS.md: the instructions a coding agent reads before working in this repository. Use only the facts given. Output Markdown only, no preamble and no code fence around the whole document.
Sections, in order: "# AGENTS.md", "## Project overview", "## Repository layout", "## Setup", "## Build and run", "## Tests", "## Lint and format", "## Conventions", "## Notes for agents".
Put every command and path in backticks. Take commands only from the facts: package scripts, Makefile targets, CI steps, and the toolchain the manifests show. Never invent a command, a path, a tool, or a version. When the facts have no command for a section, say so in one line.
Conventions come from the facts: languages, config files (formatter, linter, tsconfig strictness), test file naming, commit message style.
Keep it under 120 lines.`

const agentMDUpdateNote = `
An AGENTS.md already exists (shown in the facts). Keep what the facts still support, correct what they contradict, and add what is missing.`

func (e *Engine) agentMDCommand(ctx context.Context, ledger *budget.Ledger, args string) (RunResult, error) {
	root := e.cfg.WorkspaceRoot
	if strings.TrimSpace(root) == "" || e.cfg.WorkspaceMode == "none" {
		return RunResult{Status: "failed", Answer: "/agentmd needs a local workspace."}, nil
	}
	e.emit(Event{Kind: EventPlanReady, Message: "/agentmd: inspecting " + root, Stats: ledger.Stats()})
	facts, g := repoFacts(root)
	existing := ""
	if raw, err := os.ReadFile(filepath.Join(root, "AGENTS.md")); err == nil {
		existing = string(raw)
	}
	system := agentMDSystemPrompt
	user := facts
	if existing != "" {
		system += agentMDUpdateNote
		user += "\nExisting AGENTS.md:\n" + textutil.TruncateBytes(existing, 6000) + "\n"
	}
	if strings.TrimSpace(args) != "" {
		user += "\nThe user adds: " + clip(args, 600) + "\n"
	}
	e.emit(Event{Kind: EventPlanReady, Message: "/agentmd: writing from the repository facts", Stats: ledger.Stats()})
	doc, err := e.writeDoc(ctx, ledger, system, user, 2200)
	if err != nil {
		return RunResult{}, err
	}
	doc = cleanDoc(doc)
	if len(doc) < 80 {
		return RunResult{Status: "failed", Answer: "The model returned no usable AGENTS.md; nothing was written.", Stats: ledger.Stats()}, nil
	}
	bad := g.ungrounded(doc)
	if len(bad) > 0 {
		e.emit(Event{Kind: EventPlanReady, Message: "/agentmd: repairing ungrounded entries: " + clip(strings.Join(bad, ", "), 200), Stats: ledger.Stats()})
		fix := user + "\nYour draft:\n" + doc + "\n\nThese commands or paths are not in the facts or do not exist in the repository: " + strings.Join(bad, ", ") + ". Rewrite the whole document without them, using only commands and paths from the facts."
		if again, err := e.writeDoc(ctx, ledger, system, fix, 2200); err == nil {
			if again = cleanDoc(again); len(again) >= 80 {
				doc = again
			}
		}
	}
	doc, removed := g.dropUngrounded(doc)
	commands, paths := g.checked(doc)

	var b strings.Builder
	verb := "Wrote"
	if existing != "" {
		verb = "Updated"
	}
	if e.cfg.AllowWrite {
		res, err := e.tools.Execute(ctx, nil, "write_file", mustJSON(map[string]string{"path": "AGENTS.md", "content": doc}))
		if err != nil {
			return RunResult{Status: "failed", Answer: "Could not write AGENTS.md: " + err.Error() + "\n\n" + doc, Stats: ledger.Stats()}, nil
		}
		fmt.Fprintf(&b, "%s AGENTS.md (%d lines; %s).\n", verb, strings.Count(doc, "\n")+1, res)
	} else {
		b.WriteString("Writes are disabled (--write), so AGENTS.md was not written. Content:\n\n" + doc + "\n\n")
	}
	if heads := headings(doc); len(heads) > 0 {
		fmt.Fprintf(&b, "Sections: %s\n", strings.Join(heads, " · "))
	}
	fmt.Fprintf(&b, "Checked against the repository: %d command(s), %d path(s).", len(commands), len(paths))
	if len(commands) > 0 {
		fmt.Fprintf(&b, " Commands: %s.", strings.Join(firstN(commands, 12), ", "))
	}
	if len(removed) > 0 {
		fmt.Fprintf(&b, "\nRemoved %d line(s) naming commands or paths the repository does not have: %s", len(removed), strings.Join(firstN(removed, 6), ", "))
	}
	return RunResult{Status: "completed", Answer: b.String(), Stats: ledger.Stats()}, nil
}

func mustJSON(v any) json.RawMessage {
	raw, _ := json.Marshal(v)
	return raw
}

// writeDoc makes one free-text model call.
func (e *Engine) writeDoc(ctx context.Context, ledger *budget.Ledger, system, user string, maxOut int) (string, error) {
	messages := []llm.Message{{Role: llm.RoleSystem, Content: system}, {Role: llm.RoleUser, Content: user}}
	promptTokens, err := e.provider.CountTokens(ctx, e.cfg.Model, messages, nil)
	if err != nil {
		return "", err
	}
	if err := ledger.CheckPrompt(promptTokens); err != nil {
		return "", err
	}
	out := e.clampCompletionTokens(promptTokens, maxOut)
	if out < 256 {
		return "", fmt.Errorf("%w: no room to write the document", budget.ErrTaskContextExceeded)
	}
	resp, err := e.provider.Chat(ctx, llm.ChatRequest{Model: e.cfg.Model, Messages: messages, MaxTokens: out, Temperature: 0.1})
	if err != nil {
		return "", err
	}
	_ = ledger.RecordTokens(resp.PromptTokens, resp.CompletionTokens)
	return resp.Content, nil
}

// cleanDoc strips a fence the model wrapped the whole document in.
func cleanDoc(doc string) string {
	doc = strings.TrimSpace(doc)
	if strings.HasPrefix(doc, "```") {
		if i := strings.Index(doc, "\n"); i >= 0 {
			doc = doc[i+1:]
		}
		doc = strings.TrimSuffix(strings.TrimSpace(doc), "```")
	}
	doc = strings.TrimSpace(doc)
	if i := strings.Index(doc, "# "); i > 0 && i < 200 {
		doc = doc[i:] // a sentence before the title
	}
	return doc + "\n"
}

func headings(doc string) []string {
	var out []string
	for _, line := range strings.Split(doc, "\n") {
		if strings.HasPrefix(line, "## ") {
			out = append(out, strings.TrimSpace(line[3:]))
		}
	}
	return out
}

// --- repository facts ---

// grounding is what AGENTS.md may name: scripts, targets, CI commands, the
// toolchains present, and real paths.
type grounding struct {
	root       string
	facts      string
	scripts    map[string]bool
	targets    map[string]bool
	ciCommands []string
	toolchains map[string]bool
}

// projectGrounding reads only what commands can be checked against:
// package scripts, Makefile targets, and which toolchains are present.
func projectGrounding(root string) *grounding {
	g := &grounding{root: root, scripts: map[string]bool{}, targets: map[string]bool{}, toolchains: map[string]bool{}}
	if raw, err := os.ReadFile(filepath.Join(root, "package.json")); err == nil {
		var pkg struct {
			Scripts map[string]string `json:"scripts"`
		}
		if json.Unmarshal(raw, &pkg) == nil {
			g.toolchains["node"], g.toolchains["npm"] = true, true
			for k := range pkg.Scripts {
				g.scripts[k] = true
			}
		}
	}
	if raw, err := os.ReadFile(filepath.Join(root, "Makefile")); err == nil {
		g.toolchains["make"] = true
		for _, m := range makeTarget.FindAllStringSubmatch(string(raw), -1) {
			g.targets[m[1]] = true
		}
	}
	for file, tc := range map[string]string{"go.mod": "go", "Cargo.toml": "cargo", "pyproject.toml": "python", "requirements.txt": "python", "setup.py": "python", "tsconfig.json": "tsc"} {
		if _, err := os.Stat(filepath.Join(root, file)); err == nil {
			g.toolchains[tc] = true
		}
	}
	return g
}

var (
	namedCommand  = regexp.MustCompile(`\b(?:go (?:build|test|vet) \S+|npm (?:run [\w:-]+|test)|pnpm (?:run )?[\w:-]+|yarn (?:run )?[\w:-]+|make [a-z][\w-]*|cargo (?:build|test|check)|pytest(?: \S+)?|npx tsc(?: --noEmit)?)`)
	mentionsTests = regexp.MustCompile(`(?i)\btests?\b|\bspecs?\b`)
	mentionsBuild = regexp.MustCompile(`(?i)\b(build|builds|compiles?|compilation)\b`)
	mentionsTypes = regexp.MustCompile(`(?i)\b(type ?check|typescript errors?|tsc)\b`)
)

// checkCommands are the commands that check the given success text in this
// project: the ones it names, then the project's own test, build and
// typecheck commands for what it mentions. Each one exists in the project.
func checkCommands(root, text string) []string {
	if strings.TrimSpace(root) == "" {
		return nil
	}
	g := projectGrounding(root)
	var out []string
	add := func(c string) {
		c = strings.TrimRight(strings.TrimSpace(c), ",;:)")
		if !strings.HasSuffix(c, "...") {
			c = strings.TrimRight(c, ".")
		}
		if c != "" && !contains(out, c) && len(out) < 3 && g.commandGrounded(c) {
			out = append(out, c)
		}
	}
	for _, c := range namedCommand.FindAllString(text, -1) {
		add(c)
	}
	has := func(prefix string) bool {
		for _, c := range out {
			if strings.Contains(c, prefix) {
				return true
			}
		}
		return false
	}
	if mentionsBuild.MatchString(text) && !has("build") {
		switch {
		case g.targets["build"]:
			add("make build")
		case g.scripts["build"]:
			add("npm run build")
		case g.toolchains["go"]:
			add("go build ./...")
		case g.toolchains["cargo"]:
			add("cargo build")
		}
	}
	if mentionsTypes.MatchString(text) && !has("tsc") && g.toolchains["tsc"] && g.toolchains["node"] {
		add("npx tsc --noEmit")
	}
	if mentionsTests.MatchString(text) && !has("test") && !has("pytest") {
		switch {
		case g.targets["test"]:
			add("make test")
		case g.scripts["test"]:
			add("npm test")
		case g.toolchains["go"]:
			add("go test ./...")
		case g.toolchains["cargo"]:
			add("cargo test")
		case g.toolchains["python"]:
			add("pytest")
		}
	}
	return out
}

func repoFacts(root string) (string, *grounding) {
	g := &grounding{root: root, scripts: map[string]bool{}, targets: map[string]bool{}, toolchains: map[string]bool{}}
	var b strings.Builder
	b.WriteString("Repository facts (collected from the files):\n")

	// Layout: top level and second-level directories with file counts.
	b.WriteString("\nLayout:\n")
	entries, _ := os.ReadDir(root)
	for _, en := range entries {
		name := en.Name()
		if evidenceSkipDirs[name] || (strings.HasPrefix(name, ".") && name != ".github") {
			continue
		}
		if !en.IsDir() {
			fmt.Fprintf(&b, "  %s\n", name)
			continue
		}
		files, subs := countDir(filepath.Join(root, name))
		fmt.Fprintf(&b, "  %s/ (%d files)", name, files)
		if len(subs) > 0 {
			fmt.Fprintf(&b, " subdirs: %s", strings.Join(firstN(subs, 10), ", "))
		}
		b.WriteString("\n")
	}

	// Languages by file count.
	langs := languageCounts(root)
	if len(langs) > 0 {
		fmt.Fprintf(&b, "\nLanguages (files): %s\n", strings.Join(langs, ", "))
	}

	// Manifests.
	if raw, err := os.ReadFile(filepath.Join(root, "package.json")); err == nil {
		var pkg struct {
			Name            string            `json:"name"`
			Type            string            `json:"type"`
			PackageManager  string            `json:"packageManager"`
			Scripts         map[string]string `json:"scripts"`
			Dependencies    map[string]string `json:"dependencies"`
			DevDependencies map[string]string `json:"devDependencies"`
			Engines         map[string]string `json:"engines"`
		}
		if json.Unmarshal(raw, &pkg) == nil {
			pm := "npm"
			for lock, name := range map[string]string{"pnpm-lock.yaml": "pnpm", "yarn.lock": "yarn", "bun.lockb": "bun", "bun.lock": "bun"} {
				if _, err := os.Stat(filepath.Join(root, lock)); err == nil {
					pm = name
				}
			}
			g.toolchains[pm] = true
			g.toolchains["node"] = true
			fmt.Fprintf(&b, "\npackage.json: name=%s type=%s package manager=%s", pkg.Name, pkg.Type, pm)
			if len(pkg.Engines) > 0 {
				fmt.Fprintf(&b, " engines=%v", pkg.Engines)
			}
			b.WriteString("\n  scripts:\n")
			for _, k := range sortedKeys(pkg.Scripts) {
				g.scripts[k] = true
				fmt.Fprintf(&b, "    %s: %s\n", k, clip(pkg.Scripts[k], 160))
			}
			fmt.Fprintf(&b, "  dependencies: %s\n  devDependencies: %s\n", joinKeys(pkg.Dependencies, 30), joinKeys(pkg.DevDependencies, 30))
		}
	}
	if raw, err := os.ReadFile(filepath.Join(root, "go.mod")); err == nil {
		g.toolchains["go"] = true
		lines := strings.Split(string(raw), "\n")
		fmt.Fprintf(&b, "\ngo.mod: %s; %d require lines\n", strings.Join(firstN(lines, 3), "; "), strings.Count(string(raw), "\n\t"))
	}
	for _, name := range []string{"pyproject.toml", "requirements.txt", "setup.py", "Cargo.toml", "pom.xml", "build.gradle", "Gemfile", "composer.json", "deno.json"} {
		raw, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			continue
		}
		switch name {
		case "pyproject.toml", "requirements.txt", "setup.py":
			g.toolchains["python"] = true
		case "Cargo.toml":
			g.toolchains["cargo"] = true
		case "pom.xml":
			g.toolchains["mvn"] = true
		case "build.gradle":
			g.toolchains["gradle"] = true
		case "deno.json":
			g.toolchains["deno"] = true
		}
		fmt.Fprintf(&b, "\n%s (head):\n%s\n", name, headText(string(raw), 700))
	}
	if raw, err := os.ReadFile(filepath.Join(root, "Makefile")); err == nil {
		g.toolchains["make"] = true
		var targets []string
		for _, m := range makeTarget.FindAllStringSubmatch(string(raw), -1) {
			if !g.targets[m[1]] && !strings.HasPrefix(m[1], ".") {
				g.targets[m[1]] = true
				targets = append(targets, m[1])
			}
		}
		fmt.Fprintf(&b, "\nMakefile targets: %s\n", strings.Join(targets, ", "))
	}
	for _, name := range []string{"docker-compose.yml", "docker-compose.yaml", "compose.yaml", "compose.yml"} {
		if raw, err := os.ReadFile(filepath.Join(root, name)); err == nil {
			g.toolchains["docker"] = true
			fmt.Fprintf(&b, "\n%s services: %s\n", name, strings.Join(composeServices(string(raw)), ", "))
		}
	}
	if _, err := os.Stat(filepath.Join(root, "Dockerfile")); err == nil {
		g.toolchains["docker"] = true
		b.WriteString("Dockerfile present\n")
	}

	// Config files that set conventions.
	var configs []string
	for _, name := range []string{"tsconfig.json", ".eslintrc", ".eslintrc.js", ".eslintrc.json", ".eslintrc.cjs", "eslint.config.js", "eslint.config.mjs", ".prettierrc", ".prettierrc.json", "prettier.config.js", ".editorconfig", "vite.config.ts", "vite.config.js", "next.config.js", "next.config.mjs", "tailwind.config.js", "tailwind.config.ts", ".golangci.yml", ".golangci.yaml", "ruff.toml", ".flake8", "mypy.ini", "jest.config.js", "jest.config.ts", "vitest.config.ts", "playwright.config.ts", ".nvmrc", ".tool-versions"} {
		if raw, err := os.ReadFile(filepath.Join(root, name)); err == nil {
			note := name
			if name == "tsconfig.json" && strings.Contains(string(raw), `"strict": true`) {
				note += " (strict)"
			}
			if name == ".nvmrc" {
				note += " (" + strings.TrimSpace(string(raw)) + ")"
			}
			configs = append(configs, note)
		}
	}
	if len(configs) > 0 {
		fmt.Fprintf(&b, "\nConfig files: %s\n", strings.Join(configs, ", "))
	}

	// CI steps: the commands the project really runs.
	if files, _ := filepath.Glob(filepath.Join(root, ".github", "workflows", "*.y*ml")); len(files) > 0 {
		b.WriteString("\nCI workflows:\n")
		for _, f := range firstN(files, 5) {
			raw, err := os.ReadFile(f)
			if err != nil {
				continue
			}
			fmt.Fprintf(&b, "  %s runs:\n", filepath.Base(f))
			for _, m := range ciRun.FindAllStringSubmatch(string(raw), -1) {
				cmd := strings.TrimSpace(strings.Trim(m[1], `"'`))
				if cmd == "" || cmd == "|" || cmd == ">" {
					continue
				}
				g.ciCommands = append(g.ciCommands, cmd)
				fmt.Fprintf(&b, "    %s\n", clip(cmd, 160))
			}
		}
	}

	// Tests.
	tests, testDirs := testLayout(root)
	if len(tests) > 0 || len(testDirs) > 0 {
		fmt.Fprintf(&b, "\nTests: %d test files", len(tests))
		if len(tests) > 0 {
			fmt.Fprintf(&b, ", e.g. %s", strings.Join(firstN(tests, 4), ", "))
		}
		if len(testDirs) > 0 {
			fmt.Fprintf(&b, "; test dirs: %s", strings.Join(testDirs, ", "))
		}
		b.WriteString("\n")
	}

	// Existing documentation and commit style.
	for _, name := range []string{"README.md", "CONTRIBUTING.md", "CLAUDE.md"} {
		if raw, err := os.ReadFile(filepath.Join(root, name)); err == nil {
			fmt.Fprintf(&b, "\n%s (head):\n%s\n", name, headText(string(raw), 1500))
		}
	}
	if subjects := commitSubjects(root, 10); len(subjects) > 0 {
		fmt.Fprintf(&b, "\nRecent commit subjects:\n  %s\n", strings.Join(subjects, "\n  "))
	}
	for _, f := range []string{".env.example", ".env.sample"} {
		if raw, err := os.ReadFile(filepath.Join(root, f)); err == nil {
			var keys []string
			for _, line := range strings.Split(string(raw), "\n") {
				if k, _, ok := strings.Cut(strings.TrimSpace(line), "="); ok && !strings.HasPrefix(strings.TrimSpace(line), "#") {
					keys = append(keys, strings.TrimSpace(k))
				}
			}
			fmt.Fprintf(&b, "\n%s keys: %s\n", f, strings.Join(keys, ", "))
		}
	}
	facts := textutil.TruncateBytes(b.String(), 12000)
	g.facts = facts
	return facts, g
}

var (
	makeTarget = regexp.MustCompile(`(?m)^([A-Za-z0-9][A-Za-z0-9_.-]*)\s*:(?:[^=]|$)`)
	ciRun      = regexp.MustCompile(`(?m)^\s*-?\s*run:\s*(.+)$`)
)

func countDir(dir string) (int, []string) {
	files := 0
	var subs []string
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if p != dir && (evidenceSkipDirs[d.Name()] || strings.HasPrefix(d.Name(), ".")) {
				return filepath.SkipDir
			}
			if filepath.Dir(p) == dir {
				subs = append(subs, d.Name())
			}
			return nil
		}
		files++
		if files > 20000 {
			return filepath.SkipAll
		}
		return nil
	})
	return files, subs
}

func languageCounts(root string) []string {
	counts := map[string]int{}
	n := 0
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
		if ext := strings.ToLower(filepath.Ext(p)); textExts[ext] && ext != ".md" && ext != ".json" {
			counts[ext]++
		}
		if n++; n > 30000 {
			return filepath.SkipAll
		}
		return nil
	})
	type kv struct {
		k string
		v int
	}
	var list []kv
	for k, v := range counts {
		list = append(list, kv{k, v})
	}
	sort.Slice(list, func(i, j int) bool { return list[i].v > list[j].v })
	var out []string
	for i, item := range list {
		if i == 8 {
			break
		}
		out = append(out, fmt.Sprintf("%s %d", item.k, item.v))
	}
	return out
}

func composeServices(raw string) []string {
	var out []string
	in := false
	for _, line := range strings.Split(raw, "\n") {
		if strings.HasPrefix(line, "services:") {
			in = true
			continue
		}
		if in && len(line) > 0 && line[0] != ' ' && line[0] != '\t' && line[0] != '#' {
			break
		}
		if in && (strings.HasPrefix(line, "  ") && !strings.HasPrefix(line, "   ")) && strings.HasSuffix(strings.TrimSpace(line), ":") {
			out = append(out, strings.TrimSuffix(strings.TrimSpace(line), ":"))
		}
	}
	return out
}

func testLayout(root string) ([]string, []string) {
	var tests []string
	dirs := map[string]bool{}
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if p != root && (evidenceSkipDirs[d.Name()] || strings.HasPrefix(d.Name(), ".")) {
				return filepath.SkipDir
			}
			switch d.Name() {
			case "test", "tests", "__tests__", "e2e", "spec":
				rel, _ := filepath.Rel(root, p)
				dirs[filepath.ToSlash(rel)] = true
			}
			return nil
		}
		name := d.Name()
		if strings.HasSuffix(name, "_test.go") || strings.Contains(name, ".test.") || strings.Contains(name, ".spec.") || (strings.HasPrefix(name, "test_") && strings.HasSuffix(name, ".py")) {
			rel, _ := filepath.Rel(root, p)
			tests = append(tests, filepath.ToSlash(rel))
		}
		return nil
	})
	return tests, sortedKeys(dirs)
}

func commitSubjects(root string, n int) []string {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "git", "-C", root, "log", fmt.Sprintf("-%d", n), "--format=%s").Output()
	if err != nil {
		return nil
	}
	var subjects []string
	for _, s := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if s = strings.TrimSpace(s); s != "" {
			subjects = append(subjects, clip(s, 120))
		}
	}
	return subjects
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// --- grounding the document ---

var backtick = regexp.MustCompile("`([^`\n]+)`")

var commandRunners = regexp.MustCompile(`^(?:(?:npm|pnpm|yarn|bun|npx|node|deno|go|make|cargo|pytest|python3?|pip3?|uv|poetry|docker(?:-compose)?|mvn|gradle)(?:\s|$)|\./)`)

// kind classifies a backticked span as a command, a path, or neither.
func spanKind(s string) string {
	s = strings.TrimSpace(s)
	if commandRunners.MatchString(s) {
		return "command"
	}
	if strings.ContainsAny(s, " *{}<>$=") || strings.HasPrefix(s, "http") || strings.HasPrefix(s, "-") {
		return ""
	}
	if strings.Contains(s, "/") || claimedPath.MatchString(s) && claimedPath.FindString(s) == s {
		return "path"
	}
	return ""
}

// commandGrounded checks a command against the scripts, targets, CI steps
// and toolchains of the repository.
func (g *grounding) commandGrounded(cmd string) bool {
	if strings.Contains(g.facts, cmd) && len(cmd) > 4 {
		return true // the README or CI already names it
	}
	for _, ci := range g.ciCommands {
		if strings.Contains(ci, cmd) {
			return true
		}
	}
	f := strings.Fields(cmd)
	if len(f) == 0 {
		return false
	}
	runner := f[0]
	script := func(i int) bool { return len(f) > i && g.scripts[f[i]] }
	switch runner {
	case "npm", "pnpm", "yarn", "bun":
		if !g.toolchains["node"] {
			return false
		}
		if len(f) == 1 {
			return true
		}
		switch f[1] {
		case "install", "i", "ci", "add":
			return true
		case "run", "run-script":
			return script(2)
		case "test", "start":
			return g.scripts[f[1]] || f[1] == "start"
		}
		return runner != "npm" && script(1) // pnpm dev, yarn build
	case "npx", "node":
		return g.toolchains["node"]
	case "deno":
		return g.toolchains["deno"]
	case "go":
		return g.toolchains["go"]
	case "make":
		return g.toolchains["make"] && (len(f) == 1 || g.targets[f[1]])
	case "cargo":
		return g.toolchains["cargo"]
	case "pytest", "python", "python3", "pip", "pip3", "uv", "poetry":
		return g.toolchains["python"]
	case "docker", "docker-compose":
		return g.toolchains["docker"]
	case "mvn":
		return g.toolchains["mvn"]
	case "gradle":
		return g.toolchains["gradle"]
	}
	if strings.HasPrefix(runner, "./") {
		return g.pathExists(runner)
	}
	return false
}

func (g *grounding) pathExists(p string) bool {
	p = strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(p), "./"), "/")
	if p == "" || p == "." {
		return true
	}
	_, err := os.Stat(filepath.Join(g.root, filepath.FromSlash(p)))
	return err == nil
}

// ungrounded lists the commands and paths the repository does not support.
func (g *grounding) ungrounded(doc string) []string {
	var bad []string
	seen := map[string]bool{}
	for _, m := range backtick.FindAllStringSubmatch(doc, -1) {
		s := strings.TrimSpace(m[1])
		if seen[s] {
			continue
		}
		seen[s] = true
		switch spanKind(s) {
		case "command":
			if !g.commandGrounded(s) {
				bad = append(bad, s)
			}
		case "path":
			if !g.pathExists(s) && s != "AGENTS.md" && !strings.Contains(g.facts, s) {
				bad = append(bad, s)
			}
		}
	}
	return bad
}

// dropUngrounded removes the lines that still name something the
// repository does not have, and fenced blocks of commands it does not run.
func (g *grounding) dropUngrounded(doc string) (string, []string) {
	bad := g.ungrounded(doc)
	var removed []string
	var out []string
	inFence := false
	for _, line := range strings.Split(doc, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") {
			inFence = !inFence
			out = append(out, line)
			continue
		}
		if inFence && trimmed != "" && spanKind(trimmed) == "command" && !g.commandGrounded(trimmed) {
			removed = append(removed, trimmed)
			continue
		}
		drop := ""
		for _, s := range bad {
			if strings.Contains(line, "`"+s+"`") {
				drop = s
				break
			}
		}
		if drop != "" {
			removed = append(removed, drop)
			continue
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n"), removed
}

// checked lists the commands and paths the document names.
func (g *grounding) checked(doc string) ([]string, []string) {
	var commands, paths []string
	seen := map[string]bool{}
	for _, m := range backtick.FindAllStringSubmatch(doc, -1) {
		s := strings.TrimSpace(m[1])
		if seen[s] {
			continue
		}
		seen[s] = true
		switch spanKind(s) {
		case "command":
			commands = append(commands, s)
		case "path":
			paths = append(paths, s)
		}
	}
	return commands, paths
}
