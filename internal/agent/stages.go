package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/semay-cli/minig-v0/internal/budget"
	"github.com/semay-cli/minig-v0/internal/textutil"
)

// Every run follows three stages:
//  1. fix the prompt: restate the request on its own terms (goal, task type,
//     completion check, constraints, missing information) without assuming it
//     resembles an earlier request;
//  2. plan from that fixed prompt, not from the raw wording;
//  3. execute, re-plan the remaining steps when a step fails, and check the
//     result against the completion check before reporting done.
// Stages 1 and 2 share one planner call so a small local model pays for them once.

// FixedPrompt is the stage-1 restatement of a request.
type FixedPrompt struct {
	Goal        string   `json:"goal"`
	Type        string   `json:"type"`
	DoneWhen    string   `json:"done_when"`
	Success     []string `json:"success_criteria"`
	Constraints []string `json:"constraints"`
	Missing     []string `json:"missing"`
	// Research are the questions to look up before the plan is final.
	Research []string `json:"research,omitempty"`
	// Requirements are every requirement read from a long request, chunk by
	// chunk, so none is dropped (phase 0).
	Requirements []string `json:"-"`
	// Request is the user's own wording, for checks that look for the
	// commands it names.
	Request string `json:"-"`
}

const fixedPromptInstructions = `Before planning, restate the request on its own terms. Judge it only by its own words: it may be a different kind of task from anything earlier.
Put the restatement first in the JSON as "fixed": {"goal":"the exact end state requested now","type":"question|research|coding|analysis|writing|troubleshooting|data|build|other","done_when":"one objective check that proves the goal is met","success_criteria":["concrete, testable proofs, e.g. the dev server answers, the page renders the login form with no console errors, the query returns rows"],"constraints":["files, commands, or rules the request names"],"missing":["each ambiguity, with the assumption you will make"],"research":["up to 3 web searches for external facts or library usage the answer depends on, in general terms without hosts, paths, or project names; [] when the project's own files hold the answer"]}.
Then plan the tasks from the fixed goal, not from the raw wording. Ground the plan in the project snapshot: read the files that matter (package.json, entry points, router, config) before changing them. For an unfamiliar error or library API, plan a web_search before guessing.
`

func parseFixedPrompt(raw string) *FixedPrompt {
	obj, ok := extractJSONObject(raw)
	if !ok {
		return nil
	}
	var env struct {
		Fixed *FixedPrompt `json:"fixed"`
	}
	if json.Unmarshal([]byte(obj), &env) != nil || env.Fixed == nil {
		return nil
	}
	f := env.Fixed
	f.Goal = textutil.CompactWhitespace(f.Goal)
	f.Type = strings.ToLower(textutil.CompactWhitespace(f.Type))
	f.DoneWhen = textutil.CompactWhitespace(f.DoneWhen)
	f.Success = compactList(f.Success)
	f.Constraints = compactList(f.Constraints)
	f.Missing = compactList(f.Missing)
	f.Research = compactList(f.Research)
	if f.Goal == "" {
		return nil
	}
	return f
}

func compactList(in []string) []string {
	var out []string
	for _, s := range in {
		if s = textutil.CompactWhitespace(s); s != "" {
			out = append(out, clip(s, 240))
		}
	}
	return out
}

// Brief renders the fixed prompt as the working goal for later stages. The
// original request follows it so no detail of the user's wording is lost.
func (f *FixedPrompt) Brief(original string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Goal: %s\n", f.Goal)
	if f.Type != "" {
		fmt.Fprintf(&b, "Task type: %s\n", f.Type)
	}
	if f.DoneWhen != "" {
		fmt.Fprintf(&b, "Done when: %s\n", f.DoneWhen)
	}
	if len(f.Success) > 0 {
		fmt.Fprintf(&b, "Success criteria: %s\n", strings.Join(f.Success, "; "))
	}
	if len(f.Requirements) > 0 {
		b.WriteString("Requirements from the whole request (keep every one):\n")
		for i, r := range f.Requirements {
			fmt.Fprintf(&b, "%d. %s\n", i+1, r)
		}
	}
	if len(f.Constraints) > 0 {
		fmt.Fprintf(&b, "Constraints: %s\n", strings.Join(f.Constraints, "; "))
	}
	if len(f.Missing) > 0 {
		fmt.Fprintf(&b, "Assumptions for missing info: %s\n", strings.Join(f.Missing, "; "))
	}
	if strings.TrimSpace(original) != "" && !strings.Contains(original, f.Goal) {
		fmt.Fprintf(&b, "Original request: %s\n", clip(original, 1200))
	}
	return b.String()
}

// Summary is the one-line form shown to the user when the run starts.
func (f *FixedPrompt) Summary() string {
	s := "understood as"
	if f.Type != "" {
		s += " (" + f.Type + ")"
	}
	s += ": " + f.Goal
	if f.DoneWhen != "" {
		s += " — done when " + f.DoneWhen
	}
	if len(f.Missing) > 0 {
		s += " — assuming " + strings.Join(f.Missing, "; ")
	}
	return s
}

// maxReplans bounds how often one run rewrites its remaining steps after a
// failure.
const maxReplans = 3

// replanRest replaces the steps after a failed one with steps planned from
// the fixed goal, the work done so far, and the failure.
func (e *Engine) replanRest(ctx context.Context, ledger *budget.Ledger, active string, results []TaskResult, failed MicroTask, res TaskResult, files []string) ([]MicroTask, error) {
	prompt := nextSlicePrompt(active, results)
	if len(files) > 0 {
		prompt += "\nRelevant files: " + strings.Join(firstN(files, 6), ", ")
	}
	prompt += "\nThe step \"" + clip(failed.Goal, 160) + "\" failed: " + failureLine(res) + "\nFind the root cause first."
	if q := failureLine(res); codeError.MatchString(q) {
		// Only a program's own error message is worth searching for, never
		// the agent's description of a step.
		prompt += " The error is a program message; if it is unfamiliar, make the first step a web_search for: " + q + "."
	}
	prompt += " Then plan the remaining steps so the goal is still reached, taking a different route around the failure."
	next, _, err := e.planTasks(ctx, ledger, prompt, maxSliceTasks, false)
	if err != nil {
		return nil, err
	}
	return freshTasks(next, results), nil
}

// withStages adds to the answer what stage 1 assumed and, when the final
// completion check still found a gap, what is not done.
func withStages(answer string, f *FixedPrompt, gap string) string {
	answer = strings.TrimRight(answer, "\n")
	if f != nil && len(f.Missing) > 0 {
		answer += "\n\nAssumptions made: " + strings.Join(f.Missing, "; ")
	}
	if gap != "" {
		answer += "\n\nNot done yet: " + gap
	}
	return answer
}

// toolHints maps what a step talks about to the tool that observes it.
var toolHints = []struct {
	words *regexp.Regexp
	tool  string
}{
	{regexp.MustCompile(`(?i)\b(page|render|ui|screen|component|console|browser|login form|visible|dom|button|route)\b`), "browser_check"},
	{regexp.MustCompile(`(?i)\bgraphql\b`), "graphql"},
	{regexp.MustCompile(`(?i)\b(live database|database schemas?|db schema|tables?|columns?|foreign keys?|rows)\b`), "db_graphql"},
	{regexp.MustCompile(`(?i)\b(endpoint|api|http|status code|request|response|rest|curl)\b`), "observability_http"},
	{regexp.MustCompile(`(?i)\b(run|command|server|start|build|test|tsc|npm|go test|compile|install|script|wc -l|lines?)\b`), "workspace_terminal"},
	{regexp.MustCompile(`(?i)\b(log|logs|stack trace|exception)\b`), "log_analyze"},
	{regexp.MustCompile(`(?i)\b(port|process|listening|memory|disk|container|docker)\b`), "sys_inspect"},
	{regexp.MustCompile(`(?i)\b(rows?|table|database|sql query|postgres)\b`), "postgres"},
	{regexp.MustCompile(`(?i)\b(largest|biggest|hotspot|history|commit|churn|line count)\b`), "git_insights"},
	{regexp.MustCompile(`(?i)\b(search|look up|documentation|docs)\b`), "web_search"},
	{regexp.MustCompile(`(?i)\b(file|contains|read|config)\b`), "read_range"},
}

// pickTools chooses up to maxBoundTools tools a step can call: tools its
// text names, then tools matching what it talks about, then fallbacks.
// A step without bound tools can only describe the work.
func pickTools(text string, available, fallback []string) []string {
	has := map[string]bool{}
	for _, n := range available {
		has[n] = true
	}
	var out []string
	add := func(n string) {
		if has[n] && !contains(out, n) && len(out) < maxBoundTools {
			out = append(out, n)
		}
	}
	lower := strings.ToLower(text)
	for _, n := range available {
		if strings.Contains(lower, strings.ToLower(n)) {
			add(n)
		}
	}
	for _, h := range toolHints {
		if h.words.MatchString(text) {
			add(h.tool)
		}
	}
	for _, n := range fallback {
		add(n)
	}
	return out
}

func gapTools(text string, available []string) []string {
	return pickTools(text, available, []string{"workspace_terminal", "read_range", "glob_files", "sandbox_python"})
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

var claimedPath = regexp.MustCompile(`(?:[A-Za-z0-9_.-]+/)*[A-Za-z0-9_-]+\.(?:go|ts|tsx|js|jsx|json|md|py|yaml|yml|toml|txt|css|html|sql|sh)\b`)

// ungroundedPaths lists file paths an answer states that no tool output or
// task goal shows. A small model's judge can miss an invented file name; this
// check cannot.
func ungroundedPaths(answer string, results []TaskResult) []string {
	var evidence strings.Builder
	for _, r := range results {
		evidence.WriteString(r.Task.Goal + "\n")
		for _, item := range r.ToolTrace {
			if item.Error == "" {
				evidence.WriteString(item.Output + "\n" + item.Args + "\n")
			}
		}
	}
	ev := evidence.String()
	seen := map[string]bool{}
	var out []string
	for _, p := range claimedPath.FindAllString(answer, -1) {
		if seen[p] || strings.Contains(ev, p) {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	return out
}

type checklistKey struct{}

var mentionsChecklist = regexp.MustCompile(`(?i)\b(todo(?:\.md)?|checklist|mile[\s-]?stones?|mi\w*ton\w*|continue|resume|pick up|left off|next item|unchecked)\b`)

// withChecklistScope records whether this request may read TODO.md. A new
// task is planned from its own words; an old checklist only guides a run that
// asks for it.
func withChecklistScope(ctx context.Context, goal string) context.Context {
	return context.WithValue(ctx, checklistKey{}, mentionsChecklist.MatchString(goal))
}

func checklistAllowed(ctx context.Context) bool {
	ok, _ := ctx.Value(checklistKey{}).(bool)
	return ok
}

// --- phase 0: sequential ingestion of long requests ---

const ingestSystemPrompt = `You read one part of a longer request. List every requirement, constraint, and success check in this part, in order, as short imperative items that keep the specifics (names, numbers, paths, versions, URLs).
Return JSON only: {"requirements":["..."]}. Return {"requirements":[]} for a part with none.`

const (
	ingestChunkBytes = 2200
	maxRequirements  = 80
)

// chunkRequest splits a request at blank lines (or lines) into parts of about
// ingestChunkBytes, so every part is read in full.
func chunkRequest(text string) []string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	paras := strings.Split(text, "\n\n")
	var chunks []string
	var cur strings.Builder
	flush := func() {
		if strings.TrimSpace(cur.String()) != "" {
			chunks = append(chunks, strings.TrimSpace(cur.String()))
		}
		cur.Reset()
	}
	for _, p := range paras {
		for len(p) > ingestChunkBytes {
			cut := strings.LastIndex(p[:ingestChunkBytes], "\n")
			if cut < ingestChunkBytes/2 {
				cut = ingestChunkBytes
			}
			flush()
			chunks = append(chunks, strings.TrimSpace(p[:cut]))
			p = p[cut:]
		}
		if cur.Len()+len(p) > ingestChunkBytes {
			flush()
		}
		cur.WriteString(p + "\n\n")
	}
	flush()
	return chunks
}

// ingest reads a long request part by part and returns its requirements in
// order, without duplicates. Each part is a separate small call, so the
// middle of a long request is read as carefully as its start and end.
func (e *Engine) ingest(ctx context.Context, ledger *budget.Ledger, raw string) []string {
	chunks := chunkRequest(raw)
	if len(chunks) < 2 {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for i, c := range chunks {
		e.emit(Event{Kind: EventPlanReady, Message: fmt.Sprintf("reading the request: part %d of %d", i+1, len(chunks)), Stats: ledger.Stats()})
		obj, ok := e.smallJSON(ctx, ledger, ingestSystemPrompt, fmt.Sprintf("Part %d of %d:\n%s", i+1, len(chunks), c), 512)
		if !ok {
			continue
		}
		var v struct {
			Requirements []string `json:"requirements"`
		}
		if json.Unmarshal([]byte(obj), &v) != nil {
			continue
		}
		for _, r := range compactList(v.Requirements) {
			key := strings.ToLower(r)
			if !seen[key] && len(out) < maxRequirements {
				seen[key] = true
				out = append(out, r)
			}
		}
	}
	return out
}

// --- phase 1: ground the plan in the project ---

// projectSnapshot is what a person glances at before planning: the top-level
// entries, the package manifests with their scripts and dependencies, and
// the names (never the values) of .env keys.
func projectSnapshot(root string) string {
	if strings.TrimSpace(root) == "" {
		return ""
	}
	var b strings.Builder
	entries, err := os.ReadDir(root)
	if err != nil {
		return ""
	}
	var names []string
	for i, e := range entries {
		if i >= 40 {
			names = append(names, "…")
			break
		}
		n := e.Name()
		if e.IsDir() {
			n += "/"
		}
		names = append(names, n)
	}
	fmt.Fprintf(&b, "Project snapshot:\ntop level: %s\n", strings.Join(names, " "))
	if raw, err := os.ReadFile(filepath.Join(root, "package.json")); err == nil {
		var pkg struct {
			Name            string            `json:"name"`
			Scripts         map[string]string `json:"scripts"`
			Dependencies    map[string]string `json:"dependencies"`
			DevDependencies map[string]string `json:"devDependencies"`
		}
		if json.Unmarshal(raw, &pkg) == nil {
			fmt.Fprintf(&b, "package.json: %s; scripts: %s; deps: %s\n", pkg.Name, joinKeys(pkg.Scripts, 12), joinKeys(pkg.Dependencies, 25))
		}
	}
	if raw, err := os.ReadFile(filepath.Join(root, "go.mod")); err == nil {
		lines := strings.SplitN(string(raw), "\n", 4)
		fmt.Fprintf(&b, "go.mod: %s\n", strings.Join(lines[:min(3, len(lines))], "; "))
	}
	for _, f := range []string{"pyproject.toml", "requirements.txt", "Cargo.toml", "pom.xml", "build.gradle", "docker-compose.yml", "compose.yaml", "Makefile", "schema.prisma"} {
		if _, err := os.Stat(filepath.Join(root, f)); err == nil {
			fmt.Fprintf(&b, "has %s\n", f)
		}
	}
	for _, f := range []string{".env", ".env.local", ".env.example"} {
		raw, err := os.ReadFile(filepath.Join(root, f))
		if err != nil {
			continue
		}
		var keys []string
		for _, line := range strings.Split(string(raw), "\n") {
			line = strings.TrimSpace(line)
			if k, _, ok := strings.Cut(line, "="); ok && !strings.HasPrefix(line, "#") {
				keys = append(keys, strings.TrimSpace(strings.TrimPrefix(k, "export ")))
			}
		}
		fmt.Fprintf(&b, "%s keys (values hidden): %s\n", f, strings.Join(keys, ", "))
	}
	return b.String()
}

func joinKeys(m map[string]string, n int) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if len(keys) > n {
		keys = append(keys[:n], "…")
	}
	return strings.Join(keys, ", ")
}

// --- phase 2: end-to-end verification ---

// Actionable task types change something; their success is observed, not
// read off a summary.
func (f *FixedPrompt) Actionable() bool {
	switch f.Type {
	case "coding", "build", "troubleshooting", "data", "other", "":
		return true
	}
	return false
}

var verifyToolNames = []string{"workspace_terminal", "browser_check", "observability_http", "graphql", "db_graphql", "gitlab", "lgtm", "postgres", "log_analyze", "sys_inspect", "read_range", "list_dir", "search_text", "glob_files", "file_info"}

// verifyTask is the last step of every plan for an actionable request: it
// observes the success criteria (runs the program, requests the endpoint,
// renders the page) instead of trusting a passing build.
func (e *Engine) verifyTask(f *FixedPrompt, n int) MicroTask {
	criteria := f.Success
	if len(criteria) == 0 && f.DoneWhen != "" {
		criteria = []string{f.DoneWhen}
	}
	if len(criteria) == 0 {
		criteria = []string{f.Goal}
	}
	tools := pickTools(strings.Join(criteria, " "), e.tools.Names(), verifyToolNames)
	task := MicroTask{
		ID:       fmt.Sprintf("verify%d", n),
		Goal:     "End-to-end verification. Check each success criterion by observing real output: run the command or program, request the endpoint, open the page with browser_check, read the logs. Do not change files. For each criterion report met or not met with the evidence you observed. Criteria: " + strings.Join(criteria, "; "),
		DoneWhen: "every criterion is reported as met or not met with observed evidence",
		Tools:    tools,
		Depth:    1, // a failed check is a finding for the completion check, not a step to split
	}
	text := strings.Join(append(append([]string{f.Goal, f.DoneWhen, f.Request}, criteria...), f.Constraints...), " ")
	if cmds := checkCommands(e.cfg.WorkspaceRoot, text); len(cmds) > 0 && contains(e.tools.Names(), "workspace_terminal") {
		// The project's own build and test commands are the check; Go runs
		// them first so the verdict rests on their real output.
		task.ForceCommand = strings.Join(cmds, " && ")
		task.ForceTimeout = 300
		rest := []string{"workspace_terminal"}
		for _, t := range tools {
			if t != "workspace_terminal" && len(rest) < 3 {
				rest = append(rest, t)
			}
		}
		task.Tools = rest
		task.Goal += ". The check command `" + task.ForceCommand + "` runs first; judge its output."
	}
	return task
}

// writeActiveTask replaces .minig/active_task.md with this run's task, so
// the record on disk is never an earlier task's.
func writeActiveTask(root, raw string, f *FixedPrompt, evidence string) {
	if strings.TrimSpace(root) == "" || f == nil {
		return
	}
	var b strings.Builder
	b.WriteString("# ACTIVE_TASK\n\nWritten at the start of this run; it replaces any earlier task.\n\n")
	b.WriteString(f.Brief(""))
	fmt.Fprintf(&b, "\n## Request\n\n%s\n", clip(raw, 6000))
	if evidence != "" {
		fmt.Fprintf(&b, "\n## Evidence gathered before planning\n\n%s\n", evidence)
	}
	dir := filepath.Join(root, ".minig")
	if os.MkdirAll(dir, 0o755) == nil {
		_ = os.WriteFile(filepath.Join(dir, "active_task.md"), []byte(b.String()), 0o644)
	}
}

func isVerifyTask(t MicroTask) bool { return strings.HasPrefix(t.ID, "verify") }

var needsBrowser = regexp.MustCompile(`(?i)\b(render(?:s|ed|ing)?|console|javascript errors?|js errors?|runtime errors?|shows? (?:the|a)|displays?|visible|blank page|page loads?|ui works)\b`)

// requiredEvidence names evidence a request cannot be judged without, no
// matter what a summary claims: what a page renders and which JavaScript
// errors it throws is only observable in a real browser, never in raw HTML
// or an HTTP status.
func requiredEvidence(goal string, results []TaskResult, available []string) string {
	if !needsBrowser.MatchString(goal) || !contains(available, "browser_check") {
		return ""
	}
	for _, r := range results {
		for _, item := range r.ToolTrace {
			if item.Tool == "browser_check" {
				return ""
			}
		}
	}
	return "Open the page with browser_check: only a real browser shows what renders and which JavaScript errors occur; raw HTML or an HTTP status does not."
}

// repeatsEvidence is true when the last step's tool calls, arguments and
// outputs all appeared in an earlier step: it learned nothing new.
func repeatsEvidence(results []TaskResult) bool {
	if len(results) < 2 {
		return false
	}
	last := results[len(results)-1]
	if len(last.ToolTrace) == 0 {
		return false
	}
	seen := map[string]bool{}
	for _, r := range results[:len(results)-1] {
		for _, item := range r.ToolTrace {
			seen[item.Tool+"\x00"+item.Output+"\x00"+item.Error] = true
		}
	}
	for _, item := range last.ToolTrace {
		if !seen[item.Tool+"\x00"+item.Output+"\x00"+item.Error] {
			return false
		}
	}
	return true
}
