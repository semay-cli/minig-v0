package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/semay-cli/minig-v0/internal/budget"
	"github.com/semay-cli/minig-v0/internal/llm"
	"github.com/semay-cli/minig-v0/internal/textutil"
)

const (
	maxPlanOutputTokens = 384
	maxSliceTasks       = 3
)

var jsonObjectFormat = json.RawMessage(`{"type":"json_object"}`)

type planEnvelope struct {
	More  bool        `json:"more"`
	Tasks []MicroTask `json:"tasks"`
}

// workingGoal asks the local model to reduce a long request to the next action.
// Short requests are returned unchanged so a simple question stays one plan call.
func (e *Engine) workingGoal(ctx context.Context, ledger *budget.Ledger, goal string) (string, error) {
	packet := compactRequest(e.cfg.WorkspaceRoot, goal)
	messages := []llm.Message{
		{Role: llm.RoleSystem, Content: "Turn a long user request into the next step for a small local model.\n" +
			"Return JSON only: {\"brief\":\"two sentences\",\"next\":\"Read package.json\"}\n" +
			"next is one short imperative: one read, one edit, or one command.\n" +
			"If spec/doc.json=no and a Spec URL is present, next is Fetch that URL.\n" +
			"If spec/doc.json=yes, next is Read spec/doc.json.\n" +
			"Do not say I will.\n" +
			"Do not invent API endpoints. Do not use generate_ui or a project template."},
		{Role: llm.RoleUser, Content: packet},
	}
	promptTokens, err := e.provider.CountTokens(ctx, e.cfg.Model, messages, nil)
	if err != nil {
		return "", fmt.Errorf("count briefing tokens: %w", err)
	}
	if err := ledger.CheckPrompt(promptTokens); err != nil {
		return "", fmt.Errorf("briefing prompt exceeds budget: %w", err)
	}
	maxOut := e.clampCompletionTokens(promptTokens, 192)
	if maxOut < 64 {
		return "", fmt.Errorf("%w: insufficient context room for briefing", budget.ErrTaskContextExceeded)
	}
	resp, err := e.provider.Chat(ctx, llm.ChatRequest{
		Model:          e.cfg.Model,
		Messages:       messages,
		MaxTokens:      maxOut,
		Temperature:    0,
		ResponseFormat: jsonObjectFormat,
	})
	if err != nil {
		return "", fmt.Errorf("briefing inference failed: %w", err)
	}
	if err := ledger.RecordTokens(resp.PromptTokens, resp.CompletionTokens); err != nil {
		return "", err
	}
	brief, next, ok := parseBrief(modelJSON(resp))
	if !ok {
		return packet, nil
	}
	// The brief is the goal for every later slice. The first action is only a
	// hint; making it the goal ended runs as soon as that one action succeeded.
	return "Goal: " + textutil.CompactWhitespace(brief) + "\nFirst action: " + textutil.CompactWhitespace(next) + "\n" + workspaceFacts(e.cfg.WorkspaceRoot), nil
}

func parseBrief(raw string) (brief, next string, ok bool) {
	blob, found := extractJSONObject(raw)
	if !found {
		return "", "", false
	}
	var doc struct {
		Brief string `json:"brief"`
		Next  string `json:"next"`
	}
	if err := json.Unmarshal([]byte(blob), &doc); err != nil {
		return "", "", false
	}
	brief = textutil.CompactWhitespace(doc.Brief)
	next = textutil.CompactWhitespace(doc.Next)
	next = strings.TrimPrefix(next, "I will now ")
	next = strings.TrimPrefix(next, "I will ")
	next = strings.TrimPrefix(next, "I'll ")
	next = textutil.CompactWhitespace(next)
	if brief == "" || next == "" {
		return "", "", false
	}
	return brief, next, true
}

func compactRequest(root, goal string) string {
	var buf strings.Builder
	fmt.Fprintf(&buf, "Spec URL: %s\n", firstURL(goal))
	buf.WriteString(workspaceFacts(root))
	buf.WriteString("Opening:\n")
	buf.WriteString(clip(goal, 500))
	buf.WriteString("\nClosing:\n")
	closing := goal
	if len(closing) > 350 {
		closing = closing[len(closing)-350:]
	}
	buf.WriteString(closing)
	buf.WriteString("\nWork one action at a time. Fetch the spec when it is missing. When the project exists, read it and change one piece.")
	return buf.String()
}

// workspaceContext names the directory the agent was called from.
// File and shell paths in later tool calls are relative to that directory.
func workspaceContext(root string) string {
	root = strings.TrimSpace(root)
	if root == "" {
		return "Working directory: unset\n"
	}
	return "Working directory: " + root + "\nThis is the directory the agent was called from. File and shell paths are relative to it.\n"
}

func workspaceFacts(root string) string {
	if strings.TrimSpace(root) == "" {
		return workspaceContext(root)
	}
	mark := func(rel string) string {
		if fileExists(root, rel) {
			return "yes"
		}
		return "no"
	}
	return workspaceContext(root) + fmt.Sprintf("Workspace: spec/doc.json=%s package.json=%s src/App.tsx=%s\n",
		mark("spec/doc.json"), mark("package.json"), mark("src/App.tsx"))
}

// decompose asks the LLM for the next few atomic tasks, not the whole project.
// No tool schemas are sent during planning to keep the prompt small and deterministic.
func (e *Engine) decompose(ctx context.Context, ledger *budget.Ledger, userGoal string) ([]MicroTask, error) {
	tasks, _, err := e.planTasks(ctx, ledger, userGoal, maxSliceTasks, true)
	return tasks, err
}

func (e *Engine) planTasks(ctx context.Context, ledger *budget.Ledger, userGoal string, limit int, fallback bool) ([]MicroTask, bool, error) {
	tasks, more, _, err := e.planWith(ctx, ledger, userGoal, limit, fallback, false, "")
	return tasks, more, err
}

// planFirst is the opening planner call of a run. The model first restates
// the request on its own terms (stage 1: the fixed prompt) and then plans the
// first actions from that restatement (stage 2), in the same call.
func (e *Engine) planFirst(ctx context.Context, ledger *budget.Ledger, userGoal string, limit int, evidence string) ([]MicroTask, bool, *FixedPrompt, error) {
	return e.planWith(ctx, ledger, userGoal, limit, true, true, evidence)
}

func (e *Engine) planWith(ctx context.Context, ledger *budget.Ledger, userGoal string, limit int, fallback, stage1 bool, evidence string) ([]MicroTask, bool, *FixedPrompt, error) {
	if limit < 1 {
		limit = 1
	}
	if limit > maxSliceTasks {
		limit = maxSliceTasks
	}
	availableTools := planningToolNames(e.tools.Names())
	sysPrompt := fmt.Sprintf(
		"Plan only the next %d actions. Each action is one tool call. Do not do the work.\n"+
			"The user message states the working directory. That is the directory the agent was called from. Paths are relative to it.\n"+
			"Return JSON only: %s\n"+
			"Set more to true only when another action remains. If nothing remains, return {\"more\":false,\"tasks\":[]}.\n"+
			"Do not plan list_available_tools, get_tool_schema, think, plan, or generate_ui.\n"+
			"Fetch a URL with web_fetch. Read a file with read_range. Name a file only when the goal or a directory listing names it.\n"+
			"Do not read .minig/state.json. It is an internal record of an earlier run, not the user's milestone list.\n"+
			"A long product request is still one read, one edit, or one command. Do not scaffold a project from a template.\n"+
			"Repo rules (AGENTS.md, README) say how to work; they never add work the request does not ask for. Do not commit, push, tag, or open a pull request unless the request asks.\n"+
			"Each task names its exact target (the file to read or edit, the command to run, the URL to request). done_when is what that step's own output must show (a command's output line, the file's new content, an HTTP status, a rendered page), never just \"done\". Prefer files from EVIDENCE_SUMMARY over guessing paths.\n"+
			"Pick tools by purpose: web_search for unfamiliar errors or APIs; browser_check to prove a page renders without console errors; observability_http for REST calls; graphql to introspect or query any other GraphQL API; db_graphql to read the live database (schemas, tables, columns, rows); gitlab for code, commits, and merge requests on GitLab; lgtm for stored logs, traces, and metrics; postgres for a Postgres connection string; sql_analyze for SQL in the code; log_analyze for logs; git_insights for history, hotspots, and file sizes; sys_inspect for ports, processes, and resources.\n"+
			"Tool names: %s",
		limit,
		planExample(stage1),
		e.plannerToolList(availableTools),
	)
	outTokens := maxPlanOutputTokens
	if stage1 {
		sysPrompt = fixedPromptInstructions + sysPrompt
		outTokens += 256
	}
	user := e.runtimeHeader(ledger) + "\n" + workspaceContext(e.cfg.WorkspaceRoot)
	if stage1 {
		user += projectSnapshot(e.cfg.WorkspaceRoot)
	}
	if evidence != "" {
		user += evidence + "\n"
	}
	if digest := planDigest(ctx); digest != "" {
		user += digest + "\n"
	}
	user += "Goal: " + clip(userGoal, 4000)
	if fit := pickTools(userGoal, availableTools, nil); len(fit) > 0 {
		// A small model follows a named suggestion more readily than a
		// guide in the system prompt.
		user += "\nTools that fit this request: " + strings.Join(fit, ", ")
	}
	if checklistAllowed(ctx) {
		if action := nextChecklistAction(e.cfg.WorkspaceRoot); action != "" {
			user += "\nNext unfinished item: " + action
		}
	}

	messages := []llm.Message{
		{Role: llm.RoleSystem, Content: sysPrompt},
		{Role: llm.RoleUser, Content: user},
	}

	promptTokens, err := e.provider.CountTokens(ctx, e.cfg.Model, messages, nil)
	if err != nil {
		return nil, false, nil, fmt.Errorf("count planning tokens: %w", err)
	}
	if err := ledger.CheckPrompt(promptTokens); err != nil {
		return nil, false, nil, fmt.Errorf("planning prompt exceeds budget: %w", err)
	}

	maxOut := e.clampCompletionTokens(promptTokens, outTokens)
	if maxOut < 64 {
		return nil, false, nil, fmt.Errorf("%w: insufficient context room for planning", budget.ErrTaskContextExceeded)
	}

	resp, err := e.provider.Chat(ctx, llm.ChatRequest{
		Model:          e.cfg.Model,
		Messages:       messages,
		MaxTokens:      maxOut,
		Temperature:    0.0,
		ResponseFormat: jsonObjectFormat,
	})
	if err != nil {
		return nil, false, nil, fmt.Errorf("planning inference failed: %w", err)
	}
	if err := ledger.RecordTokens(resp.PromptTokens, resp.CompletionTokens); err != nil {
		return nil, false, nil, err
	}

	rawPlan := modelJSON(resp)
	if os.Getenv("MINIG_DEBUG_PLAN") != "" {
		fmt.Fprintf(os.Stderr, "[debug plan] %s\n", rawPlan)
	}
	var fixed *FixedPrompt
	if stage1 {
		fixed = parseFixedPrompt(rawPlan)
	}
	tasks, ok := parsePlanJSON(rawPlan, availableTools)
	more := planSaysMore(rawPlan)
	if ok {
		tasks = dropCatalogTasks(tasks, userGoal)
		if len(tasks) == 0 {
			ok = false
		}
	}
	if !ok {
		if !fallback {
			return nil, false, fixed, nil
		}
		return e.fallbackSlice(ctx, userGoal), false, fixed, nil
	}

	tasks = splitAtomic(tasks)
	tasks = dropUnaskedWork(ctx, tasks)
	if len(tasks) == 0 {
		if !fallback {
			return nil, false, fixed, nil
		}
		return e.fallbackSlice(ctx, userGoal), false, fixed, nil
	}
	for i := range tasks {
		tasks[i] = bindEditTools(tasks[i], availableTools)
		tasks[i].DoneWhen = defaultDoneWhen(tasks[i])
	}
	if len(tasks) > limit {
		tasks = tasks[:limit]
		more = true
	}

	ordered, err := orderDAG(dropForeignDeps(tasks))
	if err != nil {
		return nil, false, fixed, err
	}
	return ordered, more, fixed, nil
}

// planExample is the JSON shape the planner copies. A small model follows
// the example more than the prose, so the stage-1 restatement is part of it.
func planExample(stage1 bool) string {
	// Placeholders, not a real step: a concrete example is copied verbatim.
	task := `{"id":"t1","goal":"<one concrete action toward the goal>","done_when":"<what its output shows>","depends_on":[],"tools":["<one tool name from the list>"]}`
	if !stage1 {
		return `{"more":false,"tasks":[` + task + `]}`
	}
	return `{"fixed":{"goal":"...","type":"question","done_when":"...","constraints":[],"missing":[]},"more":true,"tasks":[` + task + `]}`
}

// runtimeHeader is the live budget line every planner call sees.
func (e *Engine) runtimeHeader(ledger *budget.Ledger) string {
	st := ledger.Stats()
	tasks := e.cfg.MaxMicroTasks - st.TasksStarted
	if tasks < 0 {
		tasks = 0
	}
	return fmt.Sprintf("[RUNTIME: tasks_remaining=%d/%d | tokens_remaining=%d/%d | write=%t]",
		tasks, e.cfg.MaxMicroTasks, st.RemainingTokens, e.cfg.TotalRunTokens, e.cfg.AllowWrite)
}

// plannerToolList shows names only. External MCP tools also get a description
// of at most 12 words, since their names alone rarely say what they do.
func (e *Engine) plannerToolList(names []string) string {
	out := make([]string, 0, len(names))
	for _, name := range names {
		if strings.HasPrefix(name, "mcp__") {
			if t, ok := e.tools.Lookup(name); ok {
				if words := strings.Fields(t.Description()); len(words) > 0 {
					if len(words) > 12 {
						words = words[:12]
					}
					name += " (" + strings.Join(words, " ") + ")"
				}
			}
		}
		out = append(out, name)
	}
	return strings.Join(out, ", ")
}

func planningToolNames(names []string) []string {
	out := make([]string, 0, len(names))
	for _, name := range names {
		if isMetaTool(name) || name == "generate_ui" {
			continue
		}
		out = append(out, name)
	}
	return out
}

func isMetaTool(name string) bool {
	switch name {
	case "list_available_tools", "get_tool_schema", "think", "plan":
		return true
	default:
		return false
	}
}

func dropCatalogTasks(tasks []MicroTask, goal string) []MicroTask {
	if wantsToolCatalog(goal) {
		return tasks
	}
	out := make([]MicroTask, 0, len(tasks))
	for _, task := range tasks {
		if isCatalogGoal(task.Goal) {
			continue
		}
		kept := task.Tools[:0]
		for _, name := range task.Tools {
			if !isMetaTool(name) {
				kept = append(kept, name)
			}
		}
		task.Tools = append([]string(nil), kept...)
		out = append(out, task)
	}
	return out
}

func isCatalogGoal(goal string) bool {
	g := strings.ToLower(goal)
	return strings.Contains(g, "available tool") ||
		strings.Contains(g, "list tool") ||
		strings.Contains(g, "tool schema") ||
		strings.Contains(g, "list_available_tools") ||
		strings.Contains(g, "get_tool_schema")
}

func wantsToolCatalog(goal string) bool {
	g := strings.ToLower(goal)
	return strings.Contains(g, "what tools") || strings.Contains(g, "which tools") || strings.Contains(g, "list the tools")
}

func (e *Engine) fallbackSlice(ctx context.Context, userGoal string) []MicroTask {
	goal := userGoal
	if action := nextChecklistAction(e.cfg.WorkspaceRoot); action != "" && checklistAllowed(ctx) {
		goal = action
	} else if next := nextActionLine(userGoal); next != "" {
		goal = next
	} else if len(userGoal) > 280 {
		goal = "Do only the first concrete action, then stop. Goal: " + clip(userGoal, 220)
	}
	task := MicroTask{
		ID:       "t1",
		Goal:     goal,
		DoneWhen: "that one action is done",
		Tools:    []string{},
	}
	return []MicroTask{task}
}

func nextActionLine(goal string) string {
	for _, line := range strings.Split(goal, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "Next action:") {
			return textutil.CompactWhitespace(strings.TrimPrefix(line, "Next action:"))
		}
	}
	return ""
}

func modelJSON(resp llm.ChatResponse) string {
	if _, ok := extractJSONObject(resp.Content); ok {
		return resp.Content
	}
	if _, ok := extractJSONObject(resp.Reasoning); ok {
		return resp.Reasoning
	}
	return resp.Content
}

func planSaysMore(raw string) bool {
	blob, ok := extractJSONObject(raw)
	if !ok {
		return false
	}
	var env planEnvelope
	if err := json.Unmarshal([]byte(blob), &env); err != nil {
		return false
	}
	return env.More
}

func parsePlanJSON(raw string, availableTools []string) ([]MicroTask, bool) {
	jsonBlob, ok := extractJSONObject(raw)
	if !ok {
		return nil, false
	}

	var env planEnvelope
	if err := json.Unmarshal([]byte(jsonBlob), &env); err != nil || len(env.Tasks) == 0 {
		return nil, false
	}

	allowedSet := make(map[string]struct{}, len(availableTools))
	for _, name := range availableTools {
		allowedSet[name] = struct{}{}
	}

	seenIDs := make(map[string]struct{}, len(env.Tasks))
	cleaned := make([]MicroTask, 0, len(env.Tasks))

	for i, rawTask := range env.Tasks {
		goal := textutil.CompactWhitespace(rawTask.Goal)
		if goal == "" {
			continue
		}
		id := strings.TrimSpace(rawTask.ID)
		if id == "" {
			id = fmt.Sprintf("t%d", i+1)
		}
		if _, exists := seenIDs[id]; exists {
			id = fmt.Sprintf("%s_%d", id, i+1)
		}
		seenIDs[id] = struct{}{}

		filteredTools := make([]string, 0, len(rawTask.Tools))
		seenTools := make(map[string]struct{}, len(rawTask.Tools))
		for _, toolName := range rawTask.Tools {
			t := strings.TrimSpace(toolName)
			if _, valid := allowedSet[t]; !valid {
				continue
			}
			if _, dup := seenTools[t]; dup {
				continue
			}
			seenTools[t] = struct{}{}
			filteredTools = append(filteredTools, t)
		}

		deps := make([]string, 0, len(rawTask.DependsOn))
		seenDeps := make(map[string]struct{}, len(rawTask.DependsOn))
		for _, dep := range rawTask.DependsOn {
			d := strings.TrimSpace(dep)
			if d == "" || d == id {
				continue
			}
			if _, dup := seenDeps[d]; dup {
				continue
			}
			seenDeps[d] = struct{}{}
			deps = append(deps, d)
		}

		doneWhen := textutil.TruncateBytes(textutil.CompactWhitespace(rawTask.DoneWhen), 240)
		cleaned = append(cleaned, MicroTask{
			ID:        id,
			Goal:      goal,
			DependsOn: deps,
			Tools:     filteredTools,
			DoneWhen:  doneWhen,
		})
	}

	if len(cleaned) == 0 {
		return nil, false
	}
	return cleaned, true
}

// extractJSONObject locates the outermost balanced JSON object in s,
// ignoring markdown fences or conversational text.
func extractJSONObject(s string) (string, bool) {
	start := strings.IndexByte(s, '{')
	if start == -1 {
		return "", false
	}
	depth := 0
	inString := false
	escaped := false

	for i := start; i < len(s); i++ {
		ch := s[i]
		if inString {
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == '"' {
				inString = false
			}
			continue
		}

		switch ch {
		case '"':
			inString = true
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return s[start : i+1], true
			}
		}
	}
	return closeJSON(s[start:])
}

// closeJSON completes an object whose closing brackets were left off. Small
// models often stop after the last "]" of a long reply. The result is only
// returned when it parses.
func closeJSON(s string) (string, bool) {
	s = strings.TrimSpace(s)
	s = strings.TrimSuffix(s, "```")
	s = strings.TrimSpace(s)
	var stack []byte
	inString, escaped := false, false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if inString {
			switch {
			case escaped:
				escaped = false
			case ch == '\\':
				escaped = true
			case ch == '"':
				inString = false
			}
			continue
		}
		switch ch {
		case '"':
			inString = true
		case '{':
			stack = append(stack, '}')
		case '[':
			stack = append(stack, ']')
		case '}', ']':
			if len(stack) == 0 || stack[len(stack)-1] != ch {
				return "", false
			}
			stack = stack[:len(stack)-1]
		}
	}
	if inString || len(stack) == 0 {
		return "", false
	}
	out := strings.TrimRight(s, ", \n\t")
	for i := len(stack) - 1; i >= 0; i-- {
		out += string(stack[i])
	}
	if !json.Valid([]byte(out)) {
		return "", false
	}
	return out, true
}

// orderDAG validates dependency references, rejects cycles, and returns a topological execution order.
// dropForeignDeps moves dependencies on steps outside this slice to Uses. A
// later slice names steps that already ran ("depends_on":["t1"]); those are
// met and must not abort the run, but their output is still shown.
func dropForeignDeps(tasks []MicroTask) []MicroTask {
	ids := make(map[string]bool, len(tasks))
	for _, t := range tasks {
		ids[t.ID] = true
	}
	for i := range tasks {
		kept := tasks[i].DependsOn[:0:0]
		for _, dep := range tasks[i].DependsOn {
			if ids[dep] {
				kept = append(kept, dep)
			} else {
				tasks[i].Uses = append(tasks[i].Uses, dep)
			}
		}
		tasks[i].DependsOn = kept
	}
	return tasks
}

func orderDAG(tasks []MicroTask) ([]MicroTask, error) {
	byID := make(map[string]MicroTask, len(tasks))
	inDegree := make(map[string]int, len(tasks))
	dependents := make(map[string][]string, len(tasks))

	for _, t := range tasks {
		byID[t.ID] = t
		inDegree[t.ID] = 0
	}

	for _, t := range tasks {
		validDeps := make([]string, 0, len(t.DependsOn))
		for _, dep := range t.DependsOn {
			if _, exists := byID[dep]; !exists {
				return nil, fmt.Errorf("micro-task %q depends on unknown task %q", t.ID, dep)
			}
			validDeps = append(validDeps, dep)
			inDegree[t.ID]++
			dependents[dep] = append(dependents[dep], t.ID)
		}
		t.DependsOn = validDeps
		byID[t.ID] = t
	}

	queue := make([]string, 0, len(tasks))
	for _, t := range tasks {
		if inDegree[t.ID] == 0 {
			queue = append(queue, t.ID)
		}
	}

	ordered := make([]MicroTask, 0, len(tasks))
	for len(queue) > 0 {
		curr := queue[0]
		queue = queue[1:]
		ordered = append(ordered, byID[curr])

		for _, next := range dependents[curr] {
			inDegree[next]--
			if inDegree[next] == 0 {
				queue = append(queue, next)
			}
		}
	}

	if len(ordered) != len(tasks) {
		return nil, errors.New("micro-task plan contains a dependency cycle")
	}
	return ordered, nil
}
