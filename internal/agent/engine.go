package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/semay-cli/minig-v0/internal/budget"
	"github.com/semay-cli/minig-v0/internal/config"
	"github.com/semay-cli/minig-v0/internal/jsonschema"
	"github.com/semay-cli/minig-v0/internal/llm"
	"github.com/semay-cli/minig-v0/internal/textutil"
	"github.com/semay-cli/minig-v0/internal/tool"
	"github.com/semay-cli/minig-v0/internal/tool/builtin"
)

const (
	maxArtifactBytes      = 1200
	maxWorkerOutputTokens = 768
	maxSynthOutputTokens  = 1024
)

// Engine orchestrates micro-task decomposition, isolated execution, and bounded synthesis.
type Engine struct {
	cfg      config.Config
	provider llm.Provider
	tools    *tool.Registry
	observer Observer
}

// NewEngine constructs an Engine after validating dependencies.
func NewEngine(cfg config.Config, provider llm.Provider, tools *tool.Registry, observer Observer) (*Engine, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if provider == nil {
		return nil, errors.New("llm provider must not be nil")
	}
	if tools == nil {
		return nil, errors.New("tool registry must not be nil")
	}
	return &Engine{
		cfg:      cfg,
		provider: provider,
		tools:    tools,
		observer: observer,
	}, nil
}

// Run executes the full micro-task pipeline for userGoal under strict token and step budgets.
func (e *Engine) Run(ctx context.Context, userGoal string) (RunResult, error) {
	goal := textutil.CompactWhitespace(userGoal)
	if goal == "" {
		return RunResult{}, errors.New("user goal must not be empty")
	}

	ctx = builtin.WithBoard(ctx, builtin.NewBoard())
	if sessionID, _ := ctx.Value(builtin.ScratchpadSessionKey).(string); strings.TrimSpace(sessionID) == "" {
		sessionID = fmt.Sprintf("run-%d", time.Now().UnixNano())
		ctx = builtin.WithScratchpadSession(ctx, sessionID)
		defer builtin.CleanupScratchpad(sessionID)
	}

	ledger, err := budget.NewLedger(budget.Limits{
		MaxTotalTokens:       e.cfg.TotalRunTokens,
		MaxTaskContextTokens: e.cfg.TaskContextTokens,
		MaxMicroTasks:        e.cfg.MaxMicroTasks,
		MaxStepsPerTask:      e.cfg.MaxStepsPerTask,
	})
	if err != nil {
		return RunResult{}, err
	}

	tasks, err := e.decompose(ctx, ledger, goal)
	if err != nil {
		return RunResult{}, err
	}
	e.emit(Event{
		Kind:      EventPlanReady,
		Message:   fmt.Sprintf("decomposed into %d micro-task(s)", len(tasks)),
		TaskTotal: len(tasks),
		Stats:     ledger.Stats(),
	})

	results := make([]TaskResult, 0, len(tasks))

	for idx := 0; idx < len(tasks); idx++ {
		task := tasks[idx]
		if err := ctx.Err(); err != nil {
			return RunResult{}, err
		}

		taskBudget, err := ledger.StartTask(task.ID)
		if err != nil {
			return RunResult{}, err
		}

		e.emit(Event{
			Kind:      EventTaskStart,
			TaskID:    task.ID,
			Message:   task.Goal,
			TaskIndex: idx + 1,
			TaskTotal: len(tasks),
			Stats:     ledger.Stats(),
		})

		res, err := e.executeMicroTask(ctx, taskBudget, goal, task, results)
		if err != nil {
			return RunResult{}, fmt.Errorf("micro-task %q failed: %w", task.ID, err)
		}
		taskBudget.Complete()

		results = append(results, res)

		e.emit(Event{
			Kind:      EventTaskDone,
			TaskID:    task.ID,
			Message:   res.Output,
			TaskIndex: idx + 1,
			TaskTotal: len(tasks),
			Stats:     ledger.Stats(),
		})

		if res.Status == "failed" && task.Depth < 1 {
			kids := e.recoverFailedTask(ctx, ledger, task, res)
			if len(kids) > 0 && ledger.Stats().TasksStarted+len(kids) <= e.cfg.MaxMicroTasks {
				tasks = insertTasks(tasks, idx+1, kids)
				e.emit(Event{
					Kind:      EventPlanReady,
					Message:   fmt.Sprintf("split failed step %s into %d smaller step(s)", task.ID, len(kids)),
					TaskTotal: len(tasks),
					Stats:     ledger.Stats(),
				})
			}
		}
	}

	// Fast path: single micro-task output is already the final answer.
	if len(results) == 1 {
		return RunResult{
			Status:  "completed",
			Answer:  results[0].Output,
			Tasks:   results,
			Stats:   ledger.Stats(),
			Planned: len(tasks),
		}, nil
	}

	e.emit(Event{
		Kind:      EventSynthesizing,
		Message:   "synthesizing micro-task results",
		TaskTotal: len(tasks),
		Stats:     ledger.Stats(),
	})

	answer, err := e.synthesize(ctx, ledger, goal, results)
	if err != nil {
		return RunResult{}, err
	}

	return RunResult{
		Status:  "completed",
		Answer:  answer,
		Tasks:   results,
		Stats:   ledger.Stats(),
		Planned: len(tasks),
	}, nil
}

// RunWithConfig executes the full pipeline with per-run overrides, structured schema validation,
// and accumulated tool traces.
func (e *Engine) RunWithConfig(ctx context.Context, userGoal string, rc RunConfig) (RunResult, error) {
	start := time.Now()

	// Append context_data to goal if provided and mount it for sandbox_python.
	effectiveGoal := userGoal
	if len(rc.ContextData) > 0 {
		effectiveGoal = fmt.Sprintf("%s\n\nContext Data:\n%s", userGoal, string(rc.ContextData))
		ctx = builtin.WithRunContextData(ctx, rc.ContextData)
	}

	eng := e
	if len(rc.AllowedTools) > 0 {
		sub, err := e.tools.Subset(rc.AllowedTools)
		if err != nil {
			return RunResult{}, err
		}
		if len(sub.Names()) == 0 {
			return RunResult{}, errors.New("allowed_tools matched no registered tools")
		}
		eng = &Engine{cfg: e.cfg, provider: e.provider, tools: sub, observer: e.observer}
	}

	res, err := eng.Run(ctx, effectiveGoal)
	if err != nil {
		res.Status = "error"
		res.DurationMs = time.Since(start).Milliseconds()
		res.RunID = rc.RunID
		return res, err
	}

	res.RunID = rc.RunID
	res.DurationMs = time.Since(start).Milliseconds()

	// Aggregate tool traces from tasks
	var allTrace []ToolTraceItem
	for _, taskRes := range res.Tasks {
		allTrace = append(allTrace, taskRes.ToolTrace...)
	}
	res.ToolTrace = allTrace

	// Enforce response schema if specified
	if len(rc.ResponseSchema) > 0 && res.Answer != "" {
		structured, err := e.enforceSchema(ctx, res.Answer, rc.ResponseSchema, rc.MaxRetries)
		if err == nil {
			res.StructuredOutput = structured
		}
	}

	return res, nil
}

// enforceSchema extracts or instructs the LLM to format the response into the requested JSON schema.
func (e *Engine) enforceSchema(ctx context.Context, answer string, schema json.RawMessage, maxRetries int) (json.RawMessage, error) {
	if maxRetries <= 0 {
		maxRetries = 1
	}

	// 1. First attempt: accept the answer only when it already matches the schema.
	var lastErr error
	if jsonBlob, ok := extractJSONObject(answer); ok && json.Valid([]byte(jsonBlob)) {
		raw := json.RawMessage(jsonBlob)
		if err := jsonschema.Validate(raw, schema); err == nil {
			return raw, nil
		} else {
			lastErr = err
		}
	}

	// 2. Retry loop: ask the model to format according to the schema. One retry is the floor.
	schemaStr := string(schema)
	if len(schemaStr) > 2048 {
		schemaStr = schemaStr[:2048]
	}

	for attempt := 0; attempt < maxRetries; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		userContent := textutil.TruncateBytes(answer, 4096)
		if lastErr != nil {
			userContent += "\n\nPrevious JSON failed schema validation: " + lastErr.Error()
		}

		messages := []llm.Message{
			{
				Role: llm.RoleSystem,
				Content: "Convert the following incident analysis or output into a strictly formatted JSON object matching the provided JSON Schema. " +
					"Respond with ONLY valid JSON without markdown fences, reasoning, or commentary.\n" +
					"Schema:\n" + schemaStr,
			},
			{
				Role:    llm.RoleUser,
				Content: userContent,
			},
		}

		resp, err := e.provider.Chat(ctx, llm.ChatRequest{
			Model:       e.cfg.Model,
			Messages:    messages,
			MaxTokens:   e.clampCompletionTokens(256, 1024),
			Temperature: 0.0,
		})
		if err != nil {
			lastErr = err
			continue
		}

		if jsonBlob, ok := extractJSONObject(resp.Content); ok && json.Valid([]byte(jsonBlob)) {
			raw := json.RawMessage(jsonBlob)
			if err := jsonschema.Validate(raw, schema); err == nil {
				return raw, nil
			} else {
				lastErr = err
			}
		} else {
			lastErr = errors.New("response did not contain a JSON object")
		}
	}

	if lastErr != nil {
		return nil, fmt.Errorf("failed to produce structured output matching schema: %w", lastErr)
	}
	return nil, errors.New("failed to produce structured output matching schema")
}

func (e *Engine) executeMicroTask(
	ctx context.Context,
	tb *budget.TaskBudget,
	overallGoal string,
	task MicroTask,
	done []TaskResult,
) (TaskResult, error) {
	// One to three schemas. nil must never reach Specs: nil means every tool.
	bound := boundToolNames(task.Tools)
	task.Tools = bound
	toolIndex := e.toolIndex()

	observation := ""
	nudge := ""
	nudged := false
	repairs := 0
	repairLimit := e.cfg.MaxRetries
	if repairLimit < 0 {
		repairLimit = 0
	}
	if repairLimit > 3 {
		repairLimit = 3
	}
	constrainNext := false

	toolCallsCount := 0
	var trace []ToolTraceItem
	failCount := map[string]int{}

	for {
		if _, err := tb.NextStep(); err != nil {
			return TaskResult{}, err
		}

		var allowedSpecs []llm.ToolSpec
		var format json.RawMessage
		if constrainNext {
			format = jsonObjectFormat
			constrainNext = false
		} else {
			allowedSpecs = e.tools.Specs(bound)
		}

		messages := []llm.Message{
			{Role: llm.RoleSystem, Content: workerSystemPrompt},
			{Role: llm.RoleUser, Content: renderTaskPrompt(overallGoal, task, done, observation, toolIndex, nudge)},
		}
		nudge = ""

		promptTokens, err := e.provider.CountTokens(ctx, e.cfg.Model, messages, allowedSpecs)
		if err != nil {
			return TaskResult{}, fmt.Errorf("count task tokens: %w", err)
		}
		if err := tb.CheckPrompt(promptTokens); err != nil {
			return TaskResult{}, err
		}

		maxOut := e.clampCompletionTokens(promptTokens, maxWorkerOutputTokens)
		if maxOut < 64 {
			return TaskResult{}, fmt.Errorf("%w: prompt (%d tokens) leaves insufficient completion room",
				budget.ErrTaskContextExceeded, promptTokens)
		}

		resp, err := e.provider.Chat(ctx, llm.ChatRequest{
			Model:          e.cfg.Model,
			Messages:       messages,
			Tools:          allowedSpecs,
			MaxTokens:      maxOut,
			Temperature:    e.cfg.Temperature,
			ResponseFormat: format,
		})
		if err != nil {
			return TaskResult{}, err
		}
		if err := tb.RecordTokens(resp.PromptTokens, resp.CompletionTokens); err != nil {
			return TaskResult{}, err
		}
		if strings.TrimSpace(resp.Reasoning) != "" {
			builtin.RememberThought(ctx, textutil.TruncateBytes(resp.Reasoning, 240))
			e.emit(Event{
				Kind:    EventToken,
				TaskID:  task.ID,
				Message: "thinking: " + textutil.TruncateBytes(resp.Reasoning, 180),
			})
		}
		if strings.TrimSpace(resp.Content) != "" {
			e.emit(Event{
				Kind:    EventToken,
				TaskID:  task.ID,
				Message: textutil.TruncateBytes(resp.Content, 240),
			})
		}

		if len(resp.ToolCalls) == 0 && looksLikeToolMarkup(resp.Content) {
			if !nudged {
				nudged = true
				observation = "The previous reply was a broken tool call, not an answer. Invoke the tool through the tool interface."
				nudge = "Call the bound tool now."
				continue
			}
			return TaskResult{
				Task:       task,
				Status:     "failed",
				Output:     taskOutput("failed", "the model printed a tool call that could not be read", ""),
				TokensUsed: tb.TokensUsed(),
				ToolCalls:  toolCallsCount,
				ToolTrace:  trace,
			}, nil
		}

		if len(resp.ToolCalls) == 0 {
			status, summary, artifact, kind := classifyAnswer(resp.Content)
			if kind == "invalid" && repairs < repairLimit {
				repairs++
				observation = "invalid JSON. Reply with only the status object. Snippet: " + clip(resp.Content, 240)
				constrainNext = true
				continue
			}
			if kind == "prose" && !nudged && toolCallsCount == 0 && len(bound) > 0 && looksLikeDeferredWork(resp.Content) {
				nudged = true
				nudge = "Call the bound tool now."
				continue
			}
			if summary == "" {
				summary = textutil.CompactWhitespace(resp.Reasoning)
			}
			if status == "" {
				status = "ok"
			}
			return TaskResult{
				Task:       task,
				Status:     status,
				Output:     taskOutput(status, summary, artifact),
				Artifact:   artifact,
				TokensUsed: tb.TokensUsed(),
				ToolCalls:  toolCallsCount,
				ToolTrace:  trace,
			}, nil
		}

		tc := resp.ToolCalls[0]
		toolCallsCount++
		tb.RecordToolCall()
		e.emit(Event{
			Kind:    EventToolCall,
			TaskID:  task.ID,
			Message: fmt.Sprintf("%s(%s)", tc.Name, textutil.TruncateBytes(string(tc.Arguments), 120)),
		})

		perToolCap := e.cfg.MaxToolOutputBytes
		if ctxByteCap := e.cfg.TaskContextTokens * 2; ctxByteCap < perToolCap {
			perToolCap = ctxByteCap
		}
		toolOut, execErr := e.tools.Execute(ctx, bound, tc.Name, tc.Arguments)
		rawOut := toolOut
		if execErr == nil {
			if herr := httpStatusFailure(tc.Name, rawOut); herr != nil {
				execErr = herr
			}
		}
		if execErr != nil && strings.Contains(execErr.Error(), "not permitted") {
			if _, known := exactToolName(tc.Name, e.tools.Names()); known {
				return TaskResult{
					Task:       task,
					Status:     "failed",
					Output:     taskOutput("failed", "this step needs "+tc.Name, tc.Name),
					Artifact:   tc.Name,
					TokensUsed: tb.TokensUsed(),
					ToolCalls:  toolCallsCount,
					ToolTrace: append(trace, ToolTraceItem{
						TaskID: task.ID,
						Tool:   tc.Name,
						Args:   textutil.TruncateBytes(string(tc.Arguments), 240),
						Error:  execErr.Error(),
					}),
				}, nil
			}
		}
		var errStr string
		if execErr != nil {
			errStr = execErr.Error()
			failCount[tc.Name]++
			diag := formatToolErrorDiagnostic(tc.Name, execErr)
			limit := e.cfg.MaxRetries
			if limit > 0 && failCount[tc.Name] > limit {
				diag = fmt.Sprintf("retries exhausted (%d/%d). %s", failCount[tc.Name], limit, diag)
			} else if limit > 0 {
				diag = fmt.Sprintf("%s retry %d of %d.", diag, failCount[tc.Name], limit)
			}
			if strings.TrimSpace(rawOut) != "" {
				toolOut = diag + " " + rawOut
			} else {
				toolOut = diag
			}
		} else if compressed, ok := compressOversized(tc.Name, toolOut); ok {
			toolOut = compressed
		}
		toolOut = textutil.TruncateBytes(textutil.CompactWhitespace(toolOut), perToolCap)
		if len(resp.ToolCalls) > 1 {
			toolOut += " Ignored extra tool calls. One action per step."
		}
		e.emit(Event{
			Kind:    EventToolResult,
			TaskID:  task.ID,
			Message: fmt.Sprintf("%s => %s", tc.Name, textutil.TruncateBytes(toolOut, 180)),
		})
		trace = append(trace, ToolTraceItem{
			TaskID: task.ID,
			Tool:   tc.Name,
			Args:   textutil.TruncateBytes(string(tc.Arguments), 240),
			Output: textutil.TruncateBytes(toolOut, 240),
			Error:  errStr,
		})
		// Drop the raw chat history. The next turn sees only this observation.
		observation = toolOut
	}
}

func (e *Engine) recoverFailedTask(ctx context.Context, ledger *budget.Ledger, task MicroTask, res TaskResult) []MicroTask {
	if task.Depth >= 1 {
		return nil
	}
	names := e.tools.Names()
	if name, ok := exactToolName(res.Artifact, names); ok {
		return []MicroTask{{
			ID:       task.ID + "_bind",
			Goal:     task.Goal,
			DoneWhen: task.DoneWhen,
			Tools:    []string{name},
			Depth:    task.Depth + 1,
		}}
	}
	if name, ok := exactToolName(res.Output, names); ok {
		return []MicroTask{{
			ID:       task.ID + "_bind",
			Goal:     task.Goal,
			DoneWhen: task.DoneWhen,
			Tools:    []string{name},
			Depth:    task.Depth + 1,
		}}
	}
	kids, err := e.decomposeStep(ctx, ledger, task, res.Output)
	if err != nil || len(kids) == 0 {
		return nil
	}
	return kids
}

func (e *Engine) decomposeStep(ctx context.Context, ledger *budget.Ledger, task MicroTask, failure string) ([]MicroTask, error) {
	tasks, err := e.decompose(ctx, ledger, "Split only this failed step into at most 3 single-tool steps.\nStep: "+task.Goal+"\nError: "+clip(failure, 300))
	if err != nil {
		return nil, err
	}
	if len(tasks) == 1 && len(tasks[0].Tools) == 0 {
		return nil, nil
	}
	if len(tasks) > 3 {
		tasks = tasks[:3]
	}
	idMap := make(map[string]string, len(tasks))
	for i := range tasks {
		old := tasks[i].ID
		tasks[i].ID = task.ID + "__" + old
		tasks[i].Depth = task.Depth + 1
		idMap[old] = tasks[i].ID
	}
	for i := range tasks {
		for j, dep := range tasks[i].DependsOn {
			if mapped, ok := idMap[dep]; ok {
				tasks[i].DependsOn[j] = mapped
			}
		}
	}
	return tasks, nil
}

func insertTasks(tasks []MicroTask, at int, kids []MicroTask) []MicroTask {
	if at < 0 {
		at = 0
	}
	if at > len(tasks) {
		at = len(tasks)
	}
	out := make([]MicroTask, 0, len(tasks)+len(kids))
	out = append(out, tasks[:at]...)
	out = append(out, kids...)
	out = append(out, tasks[at:]...)
	return out
}

func looksLikeToolMarkup(content string) bool {
	text := strings.ToLower(content)
	if strings.Contains(text, "tool_call") || strings.Contains(text, "<|tool") {
		return true
	}
	idx := strings.Index(text, "call:")
	return idx >= 0 && strings.Contains(text[idx:], "{")
}

func looksLikeDeferredWork(content string) bool {
	text := strings.ToLower(content)
	for _, phrase := range []string{"i will ", "i'll ", "let me ", "going to ", "first i ", "next i "} {
		if strings.Contains(text, phrase) {
			return true
		}
	}
	return false
}

func formatToolErrorDiagnostic(toolName string, err error) string {
	msg := err.Error()
	if strings.Contains(msg, "old_text not found") || strings.Contains(msg, "DIAGNOSTIC") {
		return fmt.Sprintf("TOOL EXECUTION FAILED: %s\nRECOVERY GUIDANCE: Inspect the exact lines with read_range to verify whitespace and indentation, then retry edit_file with precise context.", msg)
	}
	if strings.Contains(msg, "does not exist") || strings.Contains(msg, "no such file") || strings.Contains(msg, "access path") {
		return fmt.Sprintf("TOOL EXECUTION FAILED: %s\nRECOVERY GUIDANCE: File or path was not found. Use glob_files, list_dir, or search_text to locate the correct path before retrying.", msg)
	}
	if strings.Contains(strings.ToLower(msg), "syntax") || strings.Contains(strings.ToLower(msg), "relation") || strings.Contains(strings.ToLower(msg), "column") {
		return fmt.Sprintf("TOOL EXECUTION FAILED: %s\nRECOVERY GUIDANCE: Database or syntax error. Call postgres with action=tables or action=describe before running the SQL again.", msg)
	}
	return "error: " + msg
}

func (e *Engine) synthesize(ctx context.Context, ledger *budget.Ledger, userGoal string, results []TaskResult) (string, error) {
	var body strings.Builder
	fmt.Fprintf(&body, "User Goal: %s\n\nCompleted Micro-Task Results:\n", userGoal)
	for _, r := range results {
		fmt.Fprintf(&body, "- [%s] %s => %s\n", r.Task.ID, r.Task.Goal, r.Output)
	}

	messages := []llm.Message{
		{
			Role:    llm.RoleSystem,
			Content: "Synthesize the completed micro-task results into a direct, concise final answer for the user goal.",
		},
		{
			Role:    llm.RoleUser,
			Content: textutil.TruncateBytes(body.String(), e.cfg.TaskContextTokens*3),
		},
	}

	promptTokens, err := e.provider.CountTokens(ctx, e.cfg.Model, messages, nil)
	if err != nil {
		return assembleFallbackAnswer(results), nil
	}
	if err := ledger.CheckPrompt(promptTokens); err != nil {
		// If remaining token budget is tight, return the assembled micro-task outputs instead of failing.
		return assembleFallbackAnswer(results), nil
	}

	maxOut := e.clampCompletionTokens(promptTokens, maxSynthOutputTokens)
	if maxOut < 64 {
		return assembleFallbackAnswer(results), nil
	}

	resp, err := e.provider.Chat(ctx, llm.ChatRequest{
		Model:       e.cfg.Model,
		Messages:    messages,
		MaxTokens:   maxOut,
		Temperature: e.cfg.Temperature,
	})
	if err != nil {
		return "", fmt.Errorf("synthesis inference failed: %w", err)
	}
	if err := ledger.RecordTokens(resp.PromptTokens, resp.CompletionTokens); err != nil {
		return "", err
	}

	answer := textutil.CompactWhitespace(resp.Content)
	if answer == "" {
		return assembleFallbackAnswer(results), nil
	}
	return answer, nil
}

func (e *Engine) clampCompletionTokens(promptTokens, desiredMax int) int {
	if e.cfg.MaxCompletionTokens > 0 && e.cfg.MaxCompletionTokens < desiredMax {
		desiredMax = e.cfg.MaxCompletionTokens
	}
	remainingInWindow := e.cfg.TaskContextTokens - promptTokens
	if remainingInWindow < desiredMax {
		return remainingInWindow
	}
	return desiredMax
}

func httpStatusFailure(toolName, output string) error {
	switch toolName {
	case "observability_http", "web_fetch", "doc_extract", "alert_dispatch":
	default:
		return nil
	}
	line := output
	if i := strings.IndexByte(output, '\n'); i >= 0 {
		line = output[:i]
	}
	var code int
	if _, err := fmt.Sscanf(strings.TrimSpace(line), "HTTP %d", &code); err == nil && code >= 400 {
		return fmt.Errorf("HTTP %d response from %s", code, toolName)
	}
	return nil
}

func compressOversized(toolName, output string) (string, bool) {
	if strings.TrimSpace(output) == "" {
		return "", false
	}
	lines := strings.Count(output, "\n") + 1
	looksLikeLogs := toolName == "observability_http" || strings.Contains(output, "ERROR") || strings.Contains(output, "Exception")
	if lines < 40 || !looksLikeLogs || len(output) < 1500 {
		return "", false
	}
	compressed, err := builtin.CompressLogs(output, 12)
	if err != nil || len(compressed) >= len(output) {
		return "", false
	}
	return "COMPRESSED LOG SUMMARY:\n" + compressed, true
}

func (e *Engine) emit(ev Event) {
	if e.observer != nil {
		e.observer.OnEvent(ev)
	}
}

func assembleFallbackAnswer(results []TaskResult) string {
	var buf strings.Builder
	for i, r := range results {
		if i > 0 {
			buf.WriteByte('\n')
		}
		fmt.Fprintf(&buf, "[%s] %s", r.Task.ID, r.Output)
	}
	return buf.String()
}
