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
	"strconv"
	"strings"
	"time"

	"github.com/semay-cli/minig-v0/internal/budget"
	"github.com/semay-cli/minig-v0/internal/textutil"
	"github.com/semay-cli/minig-v0/internal/tool/builtin"
)

// Stage 3: a step is done when its done_when is observed, not when the model
// says so. checkStep verifies each finished step against its done_when; a
// step that failed with real error output then goes through the fix loop:
// capture the exact error, read the files it names, look the error up, fix
// the cause, and run the step again. Only after the fix rounds run out are the
// remaining steps planned again.

const stepCheckSystemPrompt = `You check one finished step against its done_when, using only the tool outputs shown.
Return JSON only: {"met":true} or {"met":false,"missing":"what the outputs do not show; quote the exact error line when there is one"}.
A tool that errored, a command that exited non-zero, or output with an error message did not meet it. A summary or a plan is not evidence. A passing build or typecheck does not prove runtime behaviour (a page rendering, an endpoint answering, tests passing).`

// genericDone are done_when texts that name no observable result.
var genericDone = regexp.MustCompile(`(?i)^\s*(?:it is |the (?:task|step|action|work) is )?(?:done|complete|completed|finished|that (?:one )?(?:action|work) is done)\.?\s*$`)

// runtimeClaim is a done_when that only running the program can show.
var runtimeClaim = regexp.MustCompile(`(?i)\b(render(?:s|ed)?|responds?|returns? (?:\d{3}|rows|data|json|status)|status (?:code )?\d{3}|http \d{3}|serv(?:es|ing)|listening|starts?|launch(?:es)?|loads? in|page|endpoint|tests? pass|no console errors|logs? in|request succeeds)\b`)

// observingTools produce output a judge must read; reads and writes are
// checked by their own success and by the verifier.
var observingTools = map[string]bool{"gitlab": true, "lgtm": true, "workspace_terminal": true, "observability_http": true, "browser_check": true, "graphql": true, "db_graphql": true, "postgres": true, "sql_analyze": true, "log_analyze": true, "sys_inspect": true, "web_fetch": true, "sandbox_python": true, "workspace_code": true, "git": true}

// runtimeTools observe a running program.
var runtimeTools = map[string]bool{"observability_http": true, "browser_check": true, "graphql": true, "db_graphql": true, "postgres": true, "web_fetch": true, "sys_inspect": true}

// defaultDoneWhen gives a step without an observable done_when one that
// names what its tool must show.
func defaultDoneWhen(task MicroTask) string {
	if !genericDone.MatchString(task.DoneWhen) && strings.TrimSpace(task.DoneWhen) != "" {
		return task.DoneWhen
	}
	tool := ""
	if len(task.Tools) > 0 {
		tool = task.Tools[0]
	}
	switch tool {
	case "workspace_terminal":
		return "the command exits 0 and its output shows the expected result"
	case "observability_http", "web_fetch":
		return "the response status is 2xx and the body shows the expected data"
	case "browser_check":
		return "browser_check reports RESULT: PASS"
	case "write_file", "edit_file", "create_file", "append_file":
		return "the file change is written without error"
	case "read_range", "list_dir", "search_text", "glob_files", "file_info":
		return "the output shows what the next step needs"
	case "graphql", "db_graphql", "postgres":
		return "the query returns data without errors"
	}
	return task.DoneWhen
}

// checkStep verifies a finished step against its done_when and returns the
// result with its verdict. A step that does not meet it becomes failed with
// the reason, so the fix loop and re-planning act on it.
func (e *Engine) checkStep(ctx context.Context, ledger *budget.Ledger, task MicroTask, res TaskResult) TaskResult {
	if isVerifyTask(task) || task.DocID != "" {
		return res
	}
	if reproduceStep.MatchString(task.Goal+" "+task.DoneWhen) && len(res.ToolTrace) > 0 && !isFixStep(task) && task.FixOf == "" {
		// A step that sets out to show the failure succeeds by showing it.
		for _, item := range res.ToolTrace {
			if item.Error != "" || errorLine.MatchString(item.Output) {
				res.Status, res.Check = "completed", "met (the failure is reproduced)"
				res.Output = strings.TrimPrefix(res.Output, "failed: ")
				return res
			}
		}
	}
	if res.Status == "failed" && res.ToolCalls == 0 && alreadyDone.MatchString(res.Output) {
		// The model says the change is already there. The file itself is
		// the evidence: let the judge read it instead of failing the step.
		if view := editTargets(e.cfg.WorkspaceRoot, MicroTask{Goal: task.Goal, Tools: []string{"edit_file"}}); view != "" {
			if met, why := e.judgeEvidence(ctx, ledger, task, view); met {
				res.Status, res.Check = "completed", "met (already in the file)"
				res.Output = "already done: " + strings.TrimPrefix(res.Output, "failed: ")
				return res
			} else if why != "" {
				res.Check = "not met: " + clip(why, 300)
			}
		}
	}
	if res.Status == "failed" {
		return res
	}
	doneWhen := strings.TrimSpace(task.DoneWhen)
	if reason := stepFailure(task, res); reason != "" {
		return notMet(res, reason)
	}
	if broken := e.editGuard(ctx, res); broken != "" {
		// The edit was written but the file no longer compiles or parses.
		return notMet(res, "the edit broke the file: "+broken)
	}
	if len(res.ToolTrace) == 0 || doneWhen == "" || genericDone.MatchString(doneWhen) {
		return res
	}
	observed, onlyTerminal, checksOnly := false, true, true
	for _, item := range res.ToolTrace {
		if observingTools[item.Tool] {
			observed = true
			if item.Tool != "workspace_terminal" || !strings.HasPrefix(item.Output, "Exit code: 0") {
				onlyTerminal = false
			}
			if !testOrBuild.MatchString(commandOf(item.Args)) {
				checksOnly = false
			}
		}
	}
	if onlyTerminal && checksOnly && successClaim.MatchString(doneWhen) {
		// A build or test command that exits 0 is the proof that it passes,
		// whatever example output the plan imagined.
		res.Check = "met (check command exit code 0)"
		return res
	}
	if !observed {
		res.Check = "met"
		return res
	}
	if onlyTerminal && successClaim.MatchString(doneWhen) && !contentClaim.MatchString(doneWhen) {
		// Every command exited 0 (a failed one is caught above), and that
		// is all this done_when asks for; silence is how a build succeeds.
		res.Check = "met (exit code 0)"
		return res
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Step: %s\ndone_when: %s\n\nTool outputs:\n", clip(task.Goal, 400), clip(doneWhen, 300))
	for _, item := range res.ToolTrace {
		out := item.Output
		if item.Error != "" {
			out = "ERROR: " + item.Error + "\n" + out
		}
		fmt.Fprintf(&b, "[%s %s]\n%s\n", item.Tool, clip(item.Args, 200), tail(out, 2500))
	}
	obj, ok := e.smallJSON(ctx, ledger, stepCheckSystemPrompt, b.String(), 160)
	if !ok {
		return res
	}
	var v struct {
		Met     *bool  `json:"met"`
		Missing string `json:"missing"`
	}
	if json.Unmarshal([]byte(obj), &v) != nil || v.Met == nil {
		return res
	}
	if *v.Met {
		res.Check = "met"
		return res
	}
	missing := strings.TrimSpace(v.Missing)
	if missing == "" {
		missing = "the outputs do not show: " + doneWhen
	}
	return notMet(res, missing)
}

func notMet(res TaskResult, reason string) TaskResult {
	res.Status = "failed"
	res.Check = "not met: " + clip(reason, 300)
	res.Output = clip("done_when not met: "+reason+" | "+res.Output, 1500)
	return res
}

// stepFailure is the deterministic part of the check: what no judge needs
// to weigh.
func stepFailure(task MicroTask, res TaskResult) string {
	// The last call of a tool errored and no later call of it succeeded.
	lastByTool := map[string]ToolTraceItem{}
	var order []string
	for _, item := range res.ToolTrace {
		if _, ok := lastByTool[item.Tool]; !ok {
			order = append(order, item.Tool)
		}
		lastByTool[item.Tool] = item
	}
	for _, name := range order {
		if item := lastByTool[name]; item.Error != "" && !strings.HasPrefix(item.Error, "tool budget") {
			return fmt.Sprintf("%s failed: %s", name, clip(item.Error, 400))
		}
	}
	// An action step that observed nothing.
	if len(task.Tools) > 0 && res.ToolCalls == 0 && actionRequest.MatchString(task.Goal) {
		return "no tool ran, so nothing shows: " + firstNonEmpty(task.DoneWhen, task.Goal)
	}
	// A runtime claim backed only by static output.
	if runtimeClaim.MatchString(task.DoneWhen) && len(res.ToolTrace) > 0 {
		runtime := false
		for _, item := range res.ToolTrace {
			if runtimeTools[item.Tool] || (item.Tool == "workspace_terminal" && !isCheckCommand(commandOf(item.Args))) {
				runtime = true
			}
		}
		if !runtime {
			return "done_when needs runtime evidence (" + clip(task.DoneWhen, 160) + "), but the step only produced static output"
		}
	}
	return ""
}

func commandOf(args string) string {
	var v struct {
		Command string `json:"command"`
		Cmd     string `json:"cmd"`
	}
	if json.Unmarshal([]byte(args), &v) == nil {
		return strings.TrimSpace(firstNonEmpty(v.Command, v.Cmd))
	}
	return ""
}

// --- the fix loop ---

const maxFixRounds = 2

// fixable is true when a failure left a real error to fix: a tool failed,
// or its output carries an error message. A judge's "not met" alone is no
// reason to change code; that goes to re-planning.
func fixable(res TaskResult) bool {
	for _, item := range res.ToolTrace {
		if item.Error != "" {
			return true
		}
		for _, re := range []*regexp.Regexp{codeError, testFail} {
			if re.MatchString(item.Output) {
				return true
			}
		}
		for _, l := range strings.Split(item.Output, "\n") {
			if fileLineMsg.MatchString(l) {
				return true
			}
		}
	}
	return false
}

// testOrBuild is a command that runs the project's build or tests.
var testOrBuild = regexp.MustCompile(`(?:^|&&|;)\s*(?:cd \S+ && )?(?:go (?:test|build|vet)|npm (?:test|run (?:test|build|lint|typecheck))|pnpm (?:test|build|run \w+)|yarn (?:test|build)|make (?:test|build|check|lint)|pytest|python3? -m pytest|cargo (?:test|build|check)|npx (?:tsc|vitest|jest)|mvn (?:test|package)|gradle (?:test|build))\b`)

// fixAndRetry plans a fix for a failed step and a rerun of the step itself.
func (e *Engine) fixAndRetry(ctx context.Context, task MicroTask, res TaskResult) []MicroTask {
	root := firstNonEmpty(task.FixOf, task.ID)
	round := task.FixRound + 1
	report := e.failureReport(ctx, res)
	errLine := failureLine(res)
	names := e.tools.Names()
	tools := []string{}
	if missingDependency.MatchString(report) {
		tools = append(tools, "workspace_terminal")
	}
	for _, t := range []string{"edit_file", "write_file", "workspace_terminal", "read_range"} {
		if len(tools) < 3 && contains(names, t) && !contains(tools, t) {
			tools = append(tools, t)
		}
	}
	fix := MicroTask{
		ID:       fmt.Sprintf("%s_fix%d", root, round),
		Goal:     fmt.Sprintf("Fix the root cause of this failure so the step %q passes: %s. Change the file (or run the one command, such as installing a missing package) that removes the cause; re-running the check alone fixes nothing.", clip(task.Goal, 160), clip(errLine, 200)),
		DoneWhen: "the change that removes the cause is written",
		Tools:    tools,
		Depth:    1,
		Context:  report,
		FixOf:    root,
		FixRound: round,
	}
	retry := task
	retry.ID = fmt.Sprintf("%s_retry%d", root, round)
	retry.Depth = 1
	retry.FixOf, retry.FixRound = root, round
	retry.DependsOn, retry.Context = nil, ""
	if cmd := lastCommand(res); cmd != "" && len(retry.Tools) > 0 && retry.Tools[0] == "workspace_terminal" && retry.ForceCommand == "" {
		// Re-verify with the same command, not whatever the model picks.
		retry.ForceCommand, retry.ForceTimeout = cmd, 300
	}
	if commandMisuse.MatchString(errLine) || commandMisuse.MatchString(report) && !codeError.MatchString(errLine) {
		// The command itself is wrong (a path, package, script, or target
		// that does not exist): run the step again with a corrected command,
		// not the same one.
		retry.ForceCommand = ""
		hint := ""
		if cmds := checkCommands(e.cfg.WorkspaceRoot, task.Goal+" "+task.DoneWhen+" build test"); len(cmds) > 0 {
			hint = " The project's own commands: " + strings.Join(cmds, ", ") + "."
		}
		retry.Context = "The previous command was wrong: " + errLine + ". Commands run in the project root; use paths relative to it." + hint + "\n" + report
		return []MicroTask{retry}
	}
	if toolMisuse.MatchString(errLine) {
		// The tool was called with wrong input (old_text not in the file, a
		// missing argument): nothing in the project is broken. Run the step
		// again with the error and the file as it is now.
		retry.Context = "The previous attempt failed: " + errLine + "\n" + report
		return []MicroTask{retry}
	}
	return []MicroTask{fix, retry}
}

// commandMisuse is a command naming something that does not exist, not a
// failure of the project's code.
var commandMisuse = regexp.MustCompile(`(?i)no such file or directory|directory prefix \S+ does not contain|matched no packages|cannot find package|is not in std|command not found|unknown (?:flag|command|shorthand flag)|no rule to make target|missing script|no makefile found|not a directory|package \S+ is not in GOROOT|no Go files in`)

// toolMisuse is an error in how a tool was called, not in the project.
var toolMisuse = regexp.MustCompile(`(?i)old_text (?:not found|must not be empty|and new_text are identical|matches \d+ times|is not unique)|parse \w+ arguments|is required|not permitted for this micro-task|unknown tool|invalid arguments`)

// successClaim is a done_when about a command succeeding; contentClaim asks
// for something in its output.
var (
	successClaim = regexp.MustCompile(`(?i)\b(succeed(?:s|ed|ing)?|success(?:ful|fully)?|pass(?:es|ed|ing)?|green|no errors?|without errors?|exits? (?:with )?(?:code |status )?0|compiles?|builds? (?:cleanly|fine))\b`)
	contentClaim = regexp.MustCompile(`(?i)\b(shows?|prints?|contains?|outputs?|lists?|returns?|includes?|reports?|displays?)\b|["']` + "|`")
)

// editTargets shows the current content of the files an edit step names, so
// the model copies old_text from the file instead of from memory.
func editTargets(root string, task MicroTask) string {
	editing := false
	for _, t := range task.Tools {
		if t == "edit_file" || t == "write_file" || t == "append_file" {
			editing = true
		}
	}
	if !editing || root == "" {
		return ""
	}
	var b strings.Builder
	seen := map[string]bool{}
	for _, m := range claimedPath.FindAllString(task.Goal+" "+task.Context, -1) {
		p, ok := resolveFile(root, m)
		if !ok || seen[p] || len(seen) == 2 || strings.Contains(p, "node_modules/") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(root, p))
		if err != nil {
			continue
		}
		seen[p] = true
		content := string(data)
		if len(content) > 6000 {
			content = focusWindow(content, searchTerms(task.Goal, 4), 6000)
		}
		fmt.Fprintf(&b, "current content of %s (copy old_text exactly from here):\n<<<\n%s\n>>>\n", p, strings.TrimRight(content, "\n"))
	}
	return b.String()
}

// focusWindow keeps about n bytes of a large file around the first line that
// mentions one of the terms.
func focusWindow(content string, terms []string, n int) string {
	at := 0
	low := strings.ToLower(content)
	for _, t := range terms {
		if i := strings.Index(low, strings.ToLower(t)); i >= 0 {
			at = i
			break
		}
	}
	from := max(0, at-n/3)
	if i := strings.LastIndex(content[:from], "\n"); i >= 0 {
		from = i + 1
	}
	to := min(len(content), from+n)
	if i := strings.LastIndex(content[:to], "\n"); i > from {
		to = i
	}
	return "…\n" + content[from:to] + "\n…"
}

var (
	missingDependency = regexp.MustCompile(`(?i)cannot find module|module not found|no module named|command not found|could not resolve|not installed|ERR_MODULE_NOT_FOUND|package .* is not in`)
	errorFileRef      = regexp.MustCompile(`([A-Za-z0-9_@./-]+\.(?:go|ts|tsx|js|jsx|mjs|cjs|py|json|css|scss|html|sql|yaml|yml|toml|vue|svelte|rs|java|prisma))(?:[:(](\d+))?`)
)

// failureReport is what a person reads before fixing: the exact error, the
// lines of the files it points at, and what a web search says about it.
func (e *Engine) failureReport(ctx context.Context, res TaskResult) string {
	var b strings.Builder
	b.WriteString("Exact error output:\n")
	var raw strings.Builder
	for _, item := range res.ToolTrace {
		if item.Error != "" {
			fmt.Fprintf(&raw, "[%s] ERROR: %s\n", item.Tool, clip(item.Error, 600))
		}
		if item.Output != "" {
			fmt.Fprintf(&raw, "[%s] %s\n", item.Tool, tail(item.Output, 1200))
		}
	}
	if raw.Len() == 0 {
		raw.WriteString(res.Output)
	}
	b.WriteString(tail(raw.String(), 1800) + "\n")
	shown := 0
	seen := map[string]bool{}
	for _, m := range errorFileRef.FindAllStringSubmatch(raw.String(), -1) {
		if shown == 3 {
			break
		}
		p, ok := resolveFile(e.cfg.WorkspaceRoot, m[1])
		if !ok || seen[p] || strings.Contains(p, "node_modules/") {
			continue
		}
		seen[p] = true
		data, err := os.ReadFile(filepath.Join(e.cfg.WorkspaceRoot, p))
		if err != nil {
			continue
		}
		line, _ := strconv.Atoi(m[2])
		fmt.Fprintf(&b, "\n%s%s:\n%s\n", p, map[bool]string{true: " around line " + m[2], false: ""}[line > 0], fileWindow(string(data), line, 8))
		shown++
	}
	if q := failureLine(res); q != "" && codeError.MatchString(raw.String()) {
		sctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		hits, err := webLookup(sctx, q, 3)
		cancel()
		if err == nil && len(hits) > 0 {
			fmt.Fprintf(&b, "\nWeb search for %q:\n%s\n", builtin.SanitizeQuery(q), strings.Join(hits, "\n"))
		}
	}
	return textutil.TruncateBytes(b.String(), 4000)
}

// fileWindow shows numbered lines around line (or the head when line is 0).
func fileWindow(content string, line, radius int) string {
	lines := strings.Split(content, "\n")
	from, to := 0, min(len(lines), 2*radius+4)
	if line > 0 {
		from, to = max(0, line-1-radius), min(len(lines), line+radius)
	}
	var b strings.Builder
	for i := from; i < to; i++ {
		fmt.Fprintf(&b, "%4d  %s\n", i+1, clip(lines[i], 200))
	}
	return strings.TrimRight(b.String(), "\n")
}

// changeRequest is a request to change something; only then are failures
// fixed in code. A request to run or check something is answered by its
// result, failing or not.
var changeRequest = regexp.MustCompile(`(?i)\b(fix(?:es|ed|ing)?|auto-?fix|repair|resolve|create|implement|install|update|upgrade|add|write|generate|make|change|refactor|migrate|build|scaffold|set ?up|configure|convert|rename|remove|delete|finish|complete)\b`)

var fixStepID = regexp.MustCompile(`_fix\d+$`)

// imperativeChange is a request that opens by asking for a change.
var imperativeChange = regexp.MustCompile(`(?i)^\s*(?:please\s+|can you\s+|could you\s+|now\s+)?(?:fix|repair|resolve|implement|add|create|build|make|write|update|upgrade|change|refactor|install|remove|delete|migrate|set ?up|configure|rename|convert|generate|finish|complete)\b|\bmake (?:the )?tests? pass\b`)

// reproduceStep sets out to observe a failure, so the failure is its result.
var reproduceStep = regexp.MustCompile(`(?i)\b(reproduce|capture|confirm|show|see|observe|record|get)\b[^.]{0,40}\b(errors?|failures?|failing|error state|stack trace)\b`)

func isFixStep(t MicroTask) bool { return fixStepID.MatchString(t.ID) }

// failureLine is the one line that names a failure: a tool's error, else an
// error message in the tool output, else the step's own summary.
func failureLine(res TaskResult) string {
	var text strings.Builder
	firstErr := ""
	for _, item := range res.ToolTrace {
		if item.Error != "" && toolMisuse.MatchString(item.Error) {
			return clip(firstLine(item.Error), 200)
		}
		if firstErr == "" && item.Error != "" {
			firstErr = firstLine(item.Error)
		}
		text.WriteString(item.Error + "\n" + item.Output + "\n")
	}
	if line := bestErrorLine(text.String()); line != "" {
		return clip(line, 200)
	}
	return clip(firstNonEmpty(firstErr, firstLine(strings.TrimPrefix(res.Output, "failed: "))), 200)
}

var (
	fileLineMsg = regexp.MustCompile(`^\s*[\w./@-]+\.\w+:\d+(?::\d+)?:? .{4,}`)
	testFail    = regexp.MustCompile(`--- FAIL: \S+|FAIL:? \S+|\b\d+ (?:failed|failing)\b|AssertionError.*`)
	noiseLine   = regexp.MustCompile(`\[no test files\]|^\s*ok\s|^Exit code: |^\s*$`)
)

// bestErrorLine picks the line a person would quote: a program's error
// message, then a file:line message (compiler or test assertion), then a
// failing test's name, then any line about an error.
func bestErrorLine(text string) string {
	var lines []string
	for _, l := range strings.Split(text, "\n") {
		l = strings.TrimPrefix(strings.TrimSpace(l), "error: ")
		if i := strings.Index(l, "command exited with code "); i >= 0 {
			if j := strings.Index(l[i:], ": "); j >= 0 {
				l = strings.TrimSpace(l[i+j+2:])
			}
		}
		if !noiseLine.MatchString(l) {
			lines = append(lines, l)
		}
	}
	for _, match := range []func(string) string{
		codeError.FindString,
		func(l string) string {
			if fileLineMsg.MatchString(l) {
				return l
			}
			return ""
		},
		testFail.FindString,
		errorLine.FindString,
	} {
		for _, l := range lines {
			if m := match(l); m != "" {
				return m
			}
		}
	}
	return ""
}

// lastCommand is the last shell command a step ran.
func lastCommand(res TaskResult) string {
	for i := len(res.ToolTrace) - 1; i >= 0; i-- {
		if item := res.ToolTrace[i]; item.Tool == "workspace_terminal" {
			if cmd := commandOf(item.Args); cmd != "" {
				return cmd
			}
		}
	}
	return ""
}

// resolveFile finds a file an error names: as given, else the one file in
// the workspace with that name (test and compiler output often print paths
// relative to the package).
func resolveFile(root, name string) (string, bool) {
	p, ok := cleanRelPath(name)
	if !ok {
		return "", false
	}
	if _, err := os.Stat(filepath.Join(root, p)); err == nil {
		return p, true
	}
	base := filepath.Base(p)
	var found []string
	n := 0
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if path != root && (evidenceSkipDirs[d.Name()] || strings.HasPrefix(d.Name(), ".")) {
				return filepath.SkipDir
			}
			return nil
		}
		if n++; n > maxSearchFiles {
			return filepath.SkipAll
		}
		if d.Name() == base && strings.HasSuffix(filepath.ToSlash(path), "/"+p) {
			rel, _ := filepath.Rel(root, path)
			found = append(found, filepath.ToSlash(rel))
		}
		return nil
	})
	if len(found) == 1 {
		return found[0], true
	}
	return "", false
}

// filesRead maps each file read successfully in this run to whether it is
// still unchanged since that read.
func filesRead(done []TaskResult) map[string]bool {
	read := map[string]bool{}
	for _, res := range done {
		for _, item := range res.ToolTrace {
			m := tracePathPattern.FindStringSubmatch(item.Args)
			if m == nil || item.Error != "" {
				continue
			}
			p := strings.TrimPrefix(m[1], "./")
			switch {
			case item.Tool == "read_range":
				read[p] = true
			case mutatingTools[item.Tool]:
				if _, ok := read[p]; ok {
					read[p] = false
				}
			}
		}
	}
	return read
}

// rereads is true for a planned read of a file whose unchanged content is
// already in hand.
func rereads(task MicroTask, read map[string]bool) bool {
	if len(task.Tools) != 1 || task.Tools[0] != "read_range" {
		return false
	}
	for _, p := range claimedPath.FindAllString(task.Goal, -1) {
		p = strings.TrimPrefix(p, "./")
		if fresh, ok := read[p]; ok && fresh {
			return true
		}
		for q, fresh := range read {
			if fresh && !strings.Contains(p, "/") && filepath.Base(q) == p {
				return true
			}
		}
	}
	return false
}

// mutatingCommand is a shell command that changes the project.
var mutatingCommand = regexp.MustCompile(`(?:^|&&|;|\|\|)\s*(?:npm (?:i|install|add|uninstall|rm)\b|pnpm (?:add|install|remove)\b|yarn (?:add|install|remove)\b|bun (?:add|install)\b|go (?:get|mod tidy|generate)\b|pip3? install\b|uv (?:add|pip install)\b|poetry add\b|cargo add\b|npx [\w@/.-]+ (?:init|create|add|generate)\b|mkdir\b|mv\b|cp\b|rm\b|touch\b|sed -i\b|git (?:mv|rm|apply|checkout|restore)\b|gofmt -w\b|prettier (?:--write|-w)\b|eslint .*--fix\b)|[^2]>\s*[\w./]`)

// madeChange is true once a step changed the project: a file tool wrote,
// or a command that changes files ran without error.
func madeChange(results []TaskResult) bool {
	if len(changedPaths(results)) > 0 {
		return true
	}
	for _, r := range results {
		for _, item := range r.ToolTrace {
			if item.Tool == "workspace_terminal" && item.Error == "" && mutatingCommand.MatchString(commandOf(item.Args)) {
				return true
			}
		}
	}
	return false
}

var changeVerb = regexp.MustCompile(`(?i)\b(added|created|updated|modified|changed|edited|wrote|written|rewrote|fixed|implemented|applied|appended|inserted|replaced|renamed|removed|deleted)\b`)

var sentenceSplit = regexp.MustCompile(`[.!?\n]+\s+`)

// unbackedClaims lists the files an answer says were changed that no step
// changed in this run.
func unbackedClaims(answer string, results []TaskResult) []string {
	changed := changedPaths(results)
	var out []string
	seen := map[string]bool{}
	for _, sentence := range sentenceSplit.Split(answer, -1) {
		if !changeVerb.MatchString(sentence) || regexp.MustCompile(`(?i)\bnot\b|n't\b`).MatchString(sentence) {
			continue
		}
		for _, p := range claimedPath.FindAllString(sentence, -1) {
			p = strings.TrimPrefix(p, "./")
			if seen[p] {
				continue
			}
			seen[p] = true
			backed := false
			for _, c := range changed {
				if c == p || strings.HasSuffix(c, "/"+p) || strings.HasSuffix(p, "/"+c) {
					backed = true
				}
			}
			if !backed {
				out = append(out, p)
			}
		}
	}
	return out
}

// requestKey carries the user's own words for gates that must not trust a
// restatement.
type requestKey struct{}

var (
	// publishAsked: the request itself mentions publishing work.
	publishAsked = regexp.MustCompile(`(?i)\b(commit|push|pull request|pr|tag|publish|deploy|release)\b`)
	// publishStep: a step whose action is to publish.
	publishStep = regexp.MustCompile(`(?i)^\s*(?:then\s+|finally\s+)?(?:commit|push|tag|publish|deploy|stage and commit|open (?:a )?(?:pr|pull request)|create (?:a )?(?:pr|pull request))\b|\bgit (?:commit|push|tag)\b`)
)

// dropUnaskedWork removes steps that commit, push, or release when the
// request never asked for that: repo rules describe how to commit, they do
// not ask for a commit.
func dropUnaskedWork(ctx context.Context, tasks []MicroTask) []MicroTask {
	req, _ := ctx.Value(requestKey{}).(string)
	if req == "" || publishAsked.MatchString(req) {
		return tasks
	}
	out := tasks[:0:0]
	for _, t := range tasks {
		if publishStep.MatchString(t.Goal) {
			continue
		}
		out = append(out, t)
	}
	return out
}

// sourceFiles orders files so code comes before docs.
func sourceFiles(files []string) []string {
	var code, docs []string
	for _, f := range files {
		if strings.HasSuffix(f, ".md") || strings.HasSuffix(f, ".txt") {
			docs = append(docs, f)
		} else {
			code = append(code, f)
		}
	}
	return append(code, docs...)
}

// alreadyDone is a model's claim that a change is already present.
var alreadyDone = regexp.MustCompile(`(?i)\balready (?:includes?|contains?|has|have|present|exists?|defined|implemented|applied|there|in place|done)\b|\bno (?:change|edit)s? (?:is |are )?(?:needed|required)\b`)

// judgeEvidence asks the step judge whether the given evidence meets the
// step's done_when.
func (e *Engine) judgeEvidence(ctx context.Context, ledger *budget.Ledger, task MicroTask, evidence string) (bool, string) {
	doneWhen := firstNonEmpty(task.DoneWhen, task.Goal)
	user := fmt.Sprintf("Step: %s\ndone_when: %s\n\nTool outputs:\n[read_range]\n%s", clip(task.Goal, 400), clip(doneWhen, 300), textutil.TruncateBytes(evidence, 6000))
	obj, ok := e.smallJSON(ctx, ledger, stepCheckSystemPrompt, user, 160)
	if !ok {
		return false, ""
	}
	var v struct {
		Met     *bool  `json:"met"`
		Missing string `json:"missing"`
	}
	if json.Unmarshal([]byte(obj), &v) != nil || v.Met == nil {
		return false, ""
	}
	return *v.Met, v.Missing
}

// summaryOf reads the summary out of a worker's JSON answer.
func summaryOf(content string) string {
	_, summary, artifact, kind := classifyAnswer(content)
	if kind != "contract" {
		return ""
	}
	return strings.TrimSpace(summary + " " + artifact)
}

const noChangeGap = "Nothing has been changed yet: no step edited a file or ran a command that changes the project. Make the change itself: "

const noTestGap = "No test has been added or changed yet, and the request asks for one; passing existing tests does not count."

// asksForTest is a request that asks for a new test.
var asksForTest = regexp.MustCompile(`(?i)\b(?:add|write|create|include|plus|with|and)\b[^.;]{0,40}\b(?:unit |integration |e2e |regression )?tests?\b(?: for| that| covering| to)?|\btest (?:for|that|covering) `)

// changedTestFile is true when a step wrote a test file.
func changedTestFile(results []TaskResult) bool {
	for _, p := range changedPaths(results) {
		base := filepath.Base(p)
		if strings.HasSuffix(base, "_test.go") || strings.Contains(base, ".test.") || strings.Contains(base, ".spec.") || strings.HasPrefix(base, "test_") || strings.Contains(p, "/tests/") || strings.Contains(p, "__tests__/") || strings.HasPrefix(p, "tests/") {
			return true
		}
	}
	return false
}

// editVerb opens a step that changes a file.
var (
	editVerb    = regexp.MustCompile(`(?i)^\s*(?:add|write|create|update|edit|insert|append|modify|change|implement|replace|remove|delete|rename|define|declare|extend|refactor|fix)\b`)
	commandWord = regexp.MustCompile(`(?i)\b(?:run|install|npm|pnpm|yarn|go (?:get|mod|test|build)|pip|make|command|terminal|script|migrate)\b`)
	editTools   = map[string]bool{"edit_file": true, "write_file": true, "create_file": true, "append_file": true}
)

// bindEditTools gives a step that changes a named file an editing tool when
// the planner bound it to a tool that cannot change files.
func bindEditTools(task MicroTask, available []string) MicroTask {
	if !editVerb.MatchString(task.Goal) || commandWord.MatchString(task.Goal) || claimedPath.FindString(task.Goal) == "" {
		return task
	}
	for _, t := range task.Tools {
		if editTools[t] {
			return task
		}
	}
	tools := []string{}
	for _, t := range []string{"edit_file", "write_file"} {
		if contains(available, t) {
			tools = append(tools, t)
		}
	}
	if regexp.MustCompile(`(?i)^\s*(?:create|write)\b`).MatchString(task.Goal) && len(tools) == 2 {
		tools[0], tools[1] = tools[1], tools[0]
	}
	if len(tools) > 0 {
		task.Tools = tools
	}
	return task
}

// editGuard checks the files a step just wrote the way an editor would on
// save: Go packages compile (tests included), JSON parses, Python compiles.
// It returns the errors that point into the edited files.
func (e *Engine) editGuard(ctx context.Context, res TaskResult) string {
	root := e.cfg.WorkspaceRoot
	if root == "" {
		return ""
	}
	var edited []string
	for _, item := range res.ToolTrace {
		if !mutatingTools[item.Tool] || item.Error != "" {
			continue
		}
		if m := tracePathPattern.FindStringSubmatch(item.Args); m != nil {
			if p, ok := resolveFile(root, m[1]); ok && !contains(edited, p) {
				edited = append(edited, p)
			}
		}
	}
	var problems []string
	goDirs := map[string]bool{}
	for _, p := range edited {
		full := filepath.Join(root, p)
		switch strings.ToLower(filepath.Ext(p)) {
		case ".go":
			goDirs[filepath.Dir(p)] = true
		case ".json":
			if raw, err := os.ReadFile(full); err == nil && !json.Valid(raw) && !strings.HasPrefix(filepath.Base(p), "tsconfig") {
				problems = append(problems, p+": invalid JSON")
			}
		case ".py":
			if out, err := runQuiet(ctx, root, "python3", "-m", "py_compile", p); err != nil {
				// The whole message: it quotes the line that is wrong.
				problems = append(problems, clip(out, 500))
			}
		}
	}
	if len(goDirs) > 0 {
		if _, err := os.Stat(filepath.Join(root, "go.mod")); err == nil {
			for dir := range goDirs {
				out, err := runQuiet(ctx, root, "go", "test", "-count=1", "-run", "^$", "./"+filepath.ToSlash(dir))
				if err == nil {
					continue
				}
				for _, line := range strings.Split(out, "\n") {
					for _, p := range edited {
						if strings.Contains(line, filepath.Base(p)+":") && len(problems) < 4 {
							problems = append(problems, strings.TrimSpace(line))
						}
					}
				}
			}
		}
	}
	return strings.Join(problems, "; ")
}

func runQuiet(ctx context.Context, dir, name string, args ...string) (string, error) {
	return runQuietEnv(ctx, dir, nil, name, args...)
}

// runQuietEnv is runQuiet with extra environment variables (NAME=value).
func runQuietEnv(ctx context.Context, dir string, env []string, name string, args ...string) (string, error) {
	if _, err := exec.LookPath(name); err != nil {
		return "", nil
	}
	cctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(cctx, name, args...)
	cmd.Dir = dir
	if len(env) > 0 {
		cmd.Env = append(os.Environ(), env...)
	}
	out, err := cmd.CombinedOutput()
	return string(out), err
}
