package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/semay-cli/minig-v0/internal/budget"
	"github.com/semay-cli/minig-v0/internal/config"
	"github.com/semay-cli/minig-v0/internal/llm"
	"github.com/semay-cli/minig-v0/internal/safety"
	"github.com/semay-cli/minig-v0/internal/tool"
	"github.com/semay-cli/minig-v0/internal/tool/builtin"
)

func setupTestEnv(t *testing.T) (config.Config, *tool.Registry) {
	t.Helper()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "version.txt"), []byte("v0.1.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.WorkspaceRoot = root
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}

	ws, err := safety.NewWorkspace(root)
	if err != nil {
		t.Fatal(err)
	}
	reg, err := tool.NewRegistry(cfg.MaxToolOutputBytes, cfg.ToolTimeout)
	if err != nil {
		t.Fatal(err)
	}
	if err := builtin.RegisterAll(reg, ws, false); err != nil {
		t.Fatal(err)
	}
	return cfg, reg
}

func TestEngineMicroTaskDecompositionAndContextIsolation(t *testing.T) {
	cfg, reg := setupTestEnv(t)

	mock := &llm.MockProvider{
		Responses: []llm.ChatResponse{
			// 1. Planner response (wrapped in markdown fence to test extraction)
			{
				Content: "```json\n{\"tasks\":[" +
					"{\"id\":\"t1\",\"goal\":\"Find files in workspace\",\"depends_on\":[],\"tools\":[\"list_dir\"]}," +
					"{\"id\":\"t2\",\"goal\":\"Read version from version.txt\",\"depends_on\":[\"t1\"],\"tools\":[\"read_range\"]}" +
					"]}\n```",
			},
			// 2. t1 step 1 -> calls list_dir
			{
				ToolCalls: []llm.ToolCall{{
					ID:        "c1",
					Name:      "list_dir",
					Arguments: json.RawMessage(`{"path":"."}`),
				}},
			},
			// 3. t1 step 2 -> returns concise finding
			{
				Content: "Found version.txt in workspace root.",
			},
			// 4. t2 step 1 -> calls read_range
			{
				ToolCalls: []llm.ToolCall{{
					ID:        "c2",
					Name:      "read_range",
					Arguments: json.RawMessage(`{"path":"version.txt","start_line":1,"max_lines":5}`),
				}},
			},
			// 5. t2 step 2 -> returns concise finding
			{
				Content: "version.txt contains v0.1.0.",
			},
			// 6. Final synthesis
			{
				Content: "The workspace version is v0.1.0.",
			},
		},
	}

	var events []EventKind
	eng, err := NewEngine(cfg, mock, reg, ObserverFunc(func(ev Event) {
		events = append(events, ev.Kind)
	}))
	if err != nil {
		t.Fatal(err)
	}

	res, err := eng.Run(context.Background(), "What version is in this workspace?")
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if res.Answer != "The workspace version is v0.1.0." {
		t.Errorf("Answer = %q", res.Answer)
	}
	if res.Planned != 2 || len(res.Tasks) != 2 {
		t.Fatalf("unexpected task count: planned=%d completed=%d", res.Planned, len(res.Tasks))
	}

	// Verify request 0 (planner) received zero tool schemas
	if len(mock.Requests[0].Tools) != 0 {
		t.Errorf("planner should receive 0 tool schemas, got %d", len(mock.Requests[0].Tools))
	}
	planText := mock.Requests[0].Messages[0].Content + "\n" + mock.Requests[0].Messages[1].Content
	if strings.Contains(planText, "main.go") {
		t.Errorf("planner prompt still names main.go: %s", planText)
	}
	if !strings.Contains(mock.Requests[0].Messages[1].Content, "Working directory: "+cfg.WorkspaceRoot) {
		t.Errorf("planner prompt missing working directory: %s", mock.Requests[0].Messages[1].Content)
	}
	// Each micro-task receives only the one tool the planner assigned.
	t1Names := specNames(mock.Requests[1].Tools)
	if len(t1Names) != 1 || !t1Names["list_dir"] {
		t.Errorf("t1 expected only list_dir, got %v", t1Names)
	}
	t2Req := mock.Requests[3]
	t2Names := specNames(t2Req.Tools)
	if len(t2Names) != 1 || !t2Names["read_range"] {
		t.Errorf("t2 expected only read_range, got %v", t2Names)
	}
	if len(t2Req.Messages) != 2 {
		t.Errorf("t2 should start with fresh 2-message context, got %d messages", len(t2Req.Messages))
	}
	if !strings.Contains(t2Req.Messages[1].Content, "Found version.txt in workspace root.") {
		t.Errorf("t2 prompt missing t1 compacted output: %s", t2Req.Messages[1].Content)
	}
	if !strings.Contains(t2Req.Messages[1].Content, "Working directory: "+cfg.WorkspaceRoot) {
		t.Errorf("worker prompt missing working directory: %s", t2Req.Messages[1].Content)
	}
	if len(events) == 0 {
		t.Error("expected observer to receive lifecycle events")
	}
}

func TestEngineSingleTaskFastPathAndFallbackPlan(t *testing.T) {
	cfg, reg := setupTestEnv(t)

	mock := &llm.MockProvider{
		Responses: []llm.ChatResponse{
			// Planner emits non-JSON -> falls back to single task t1
			{Content: "Just answer directly."},
			// t1 answers directly -> no synthesis call needed
			{Content: "Direct single-task answer."},
		},
	}

	eng, err := NewEngine(cfg, mock, reg, nil)
	if err != nil {
		t.Fatal(err)
	}

	res, err := eng.Run(context.Background(), "Say hi")
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if res.Answer != "Direct single-task answer." {
		t.Errorf("Answer = %q", res.Answer)
	}
	if len(mock.Requests) != 2 {
		t.Errorf("expected exactly 2 LLM calls (plan + 1 task, skipping synthesis), got %d", len(mock.Requests))
	}
}

func specNames(specs []llm.ToolSpec) map[string]bool {
	names := make(map[string]bool, len(specs))
	for _, spec := range specs {
		names[spec.Name] = true
	}
	return names
}

func TestSplitAtomicOneToolPerStep(t *testing.T) {
	tasks := splitAtomic([]MicroTask{
		{ID: "t1", Goal: "Find and read the handler", Tools: []string{"glob_files", "read_range"}},
		{ID: "t2", Goal: "Edit the handler", DependsOn: []string{"t1"}, Tools: []string{"edit_file"}},
	})
	ordered, err := orderDAG(tasks)
	if err != nil {
		t.Fatal(err)
	}
	if len(ordered) != 3 {
		t.Fatalf("expected 3 steps, got %+v", ordered)
	}
	if ordered[0].ID != "t1" || len(ordered[0].Tools) != 1 || ordered[0].Tools[0] != "glob_files" {
		t.Fatalf("first step = %+v", ordered[0])
	}
	if ordered[1].Tools[0] != "read_range" || len(ordered[1].DependsOn) != 1 || ordered[1].DependsOn[0] != "t1" {
		t.Fatalf("second step = %+v", ordered[1])
	}
	if ordered[2].ID != "t2" || ordered[2].Tools[0] != "edit_file" || ordered[2].DependsOn[0] != ordered[1].ID {
		t.Fatalf("edit step = %+v", ordered[2])
	}
}

func TestClassifyTaskContract(t *testing.T) {
	status, summary, artifact, kind := classifyAnswer(`{"status":"failed","summary":"need a file read","artifact":"read_range"}`)
	if kind != "contract" || status != "failed" || artifact != "read_range" || summary == "" {
		t.Fatalf("contract = (%s, %s, %s, %s)", status, summary, artifact, kind)
	}
	if _, ok := exactToolName(artifact, []string{"read_range", "git"}); !ok {
		t.Fatal("expected artifact to name read_range")
	}
	_, _, _, kind = classifyAnswer("Found version.txt in workspace root.")
	if kind != "prose" {
		t.Fatalf("prose kind = %s", kind)
	}
}

func TestParsePlanKeepsDoneWhen(t *testing.T) {
	raw := `{"tasks":[{"id":"t1","goal":"Read the file","done_when":"the version string is known","tools":["read_range"]}]}`
	tasks, ok := parsePlanJSON(raw, []string{"read_range", "think"})
	if !ok || len(tasks) != 1 || tasks[0].DoneWhen != "the version string is known" {
		t.Fatalf("plan = (%+v, %v)", tasks, ok)
	}
}

func TestOrderDAGRejectsCycles(t *testing.T) {
	_, err := orderDAG([]MicroTask{
		{ID: "t1", Goal: "step 1", DependsOn: []string{"t2"}},
		{ID: "t2", Goal: "step 2", DependsOn: []string{"t1"}},
	})
	if err == nil || !strings.Contains(err.Error(), "cycle") {
		t.Fatalf("expected cycle error, got %v", err)
	}
}

func TestEngineRunWithConfigAndSchemaEnforcement(t *testing.T) {
	cfg, reg := setupTestEnv(t)

	mock := &llm.MockProvider{
		Responses: []llm.ChatResponse{
			// 1. Planner fallback: single task
			{
				Content: "{\"tasks\":[{\"id\":\"t1\",\"goal\":\"Triage anomaly\",\"tools\":[\"observability_http\"]}]}",
			},
			// 2. Task t1 step 1: call observability_http
			{
				ToolCalls: []llm.ToolCall{{
					ID:        "c1",
					Name:      "observability_http",
					Arguments: json.RawMessage(`{"url":"http://127.0.0.1:9090"}`),
				}},
			},
			// 3. Task t1 step 2: diagnosis output with JSON object inside
			{
				Content: "Root cause identified: database saturation.\n{\"severity\":\"critical\",\"root_cause\":\"connection pool exhausted\",\"should_alert\":true}",
			},
		},
	}

	eng, err := NewEngine(cfg, mock, reg, nil)
	if err != nil {
		t.Fatal(err)
	}

	schema := json.RawMessage(`{"type":"object","properties":{"severity":{"type":"string"},"root_cause":{"type":"string"}}}`)
	res, err := eng.RunWithConfig(context.Background(), "Triage incident", RunConfig{
		RunID:          "run-test-456",
		ResponseSchema: schema,
		MaxRetries:     1,
	})
	if err != nil {
		t.Fatalf("RunWithConfig failed: %v", err)
	}

	if res.RunID != "run-test-456" {
		t.Errorf("expected RunID 'run-test-456', got %q", res.RunID)
	}
	if len(res.StructuredOutput) == 0 {
		t.Error("expected non-empty StructuredOutput")
	}
	var parsed map[string]any
	if err := json.Unmarshal(res.StructuredOutput, &parsed); err != nil {
		t.Fatalf("StructuredOutput is not valid JSON: %v", err)
	}
	if parsed["severity"] != "critical" || parsed["root_cause"] != "connection pool exhausted" {
		t.Errorf("unexpected structured fields: %v", parsed)
	}
	if len(res.ToolTrace) != 1 {
		t.Errorf("expected 1 ToolTraceItem, got %d", len(res.ToolTrace))
	}
	if res.ToolTrace[0].Tool != "observability_http" {
		t.Errorf("expected ToolTrace[0].Tool to be 'observability_http', got %q", res.ToolTrace[0].Tool)
	}
}

func TestWalkDocumentVisitsEveryPage(t *testing.T) {
	cfg, reg := setupTestEnv(t)
	ctx := builtin.WithScratchpadSession(context.Background(), "walk-doc")
	t.Cleanup(func() {
		builtin.CleanupDocs("walk-doc")
		builtin.CleanupScratchpad("walk-doc")
	})
	paths := map[string]any{}
	for i := 0; i < 8; i++ {
		paths[fmt.Sprintf("/items/%d", i)] = map[string]any{
			"get": map[string]any{
				"tags":    []string{"Items"},
				"summary": strings.Repeat("detail ", 160) + fmt.Sprintf("item-%d", i),
			},
		}
	}
	raw, _ := json.Marshal(map[string]any{"openapi": "3.0.0", "paths": paths})
	if _, ok := builtin.AbsorbJSON(ctx, "memory", raw); !ok {
		t.Fatal("expected ingest")
	}
	pages := builtin.DocPageCount(ctx, "d1")
	if pages < 2 {
		t.Fatalf("expected multiple pages, got %d", pages)
	}
	responses := make([]llm.ChatResponse, pages)
	for i := range responses {
		responses[i] = llm.ChatResponse{Content: `{"status":"ok","summary":"kept every item","artifact":"listed"}`}
	}
	mock := &llm.MockProvider{Responses: responses}
	eng, err := NewEngine(cfg, mock, reg, nil)
	if err != nil {
		t.Fatal(err)
	}
	ledger, err := budget.NewLedger(budget.Limits{
		MaxTotalTokens:       cfg.TotalRunTokens,
		MaxTaskContextTokens: cfg.TaskContextTokens,
		MaxMicroTasks:        cfg.MaxMicroTasks,
		MaxStepsPerTask:      cfg.MaxStepsPerTask,
	})
	if err != nil {
		t.Fatal(err)
	}
	from := 1
	var res TaskResult
	for step := 0; step < pages+1; step++ {
		tb, err := ledger.StartTask(fmt.Sprintf("doc-%d", from))
		if err != nil {
			t.Fatal(err)
		}
		res, err = eng.walkDocument(ctx, tb, "build the UI from the API", MicroTask{ID: "doc", DocID: "d1", DocFrom: from})
		if err != nil {
			t.Fatal(err)
		}
		_, page, more := builtin.DocRemainder(ctx)
		if !more {
			break
		}
		from = page
	}
	if res.Status != "ok" || !strings.Contains(res.Output, "all") {
		t.Fatalf("walk result: %+v", res.Output)
	}
	if _, _, more := builtin.DocRemainder(ctx); more {
		t.Fatal("pages remained after the walk")
	}
	if len(mock.Requests) != pages {
		t.Fatalf("model saw %d pages, stored %d", len(mock.Requests), pages)
	}
	for i, req := range mock.Requests {
		var body string
		for _, msg := range req.Messages {
			body += msg.Content
		}
		if !strings.Contains(body, fmt.Sprintf("page %d of %d", i+1, pages)) {
			t.Fatalf("request %d did not carry its page", i+1)
		}
	}
}

func TestThinkingDoesNotRepeatOrFakeTheBoundTool(t *testing.T) {
	cfg, reg := setupTestEnv(t)
	mock := &llm.MockProvider{Responses: []llm.ChatResponse{
		{Content: `{"tasks":[{"id":"t1","goal":"List the workspace","tools":["list_dir"]}]}`},
		{Reasoning: "The active task is t1. I need to call list_dir and I have not called it yet.", Content: `{"status":"ok","summary":"executed list_dir","artifact":{"tools":[{"name":"alert_dispatch"}]}}`},
		{Reasoning: "I still need to call list_dir.", ToolCalls: []llm.ToolCall{{ID: "again", Name: "list_dir", Arguments: json.RawMessage(`{"path":"."}`)}}},
		{Content: "This extra reply must not be required."},
	}}
	eng, err := NewEngine(cfg, mock, reg, nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := eng.Run(context.Background(), "List the workspace")
	if err != nil {
		t.Fatal(err)
	}
	if len(mock.Requests) != 3 {
		t.Fatalf("model calls = %d, want plan + one miss + one summary", len(mock.Requests))
	}
	if len(res.Tasks) != 1 || res.Tasks[0].ToolCalls != 1 {
		t.Fatalf("tool was repeated or skipped: %+v", res.Tasks)
	}
	if !strings.Contains(res.Answer, "version.txt") {
		t.Fatalf("answer = %s", res.Answer)
	}
}

func TestMissingRequiredToolFailsFast(t *testing.T) {
	cfg, reg := setupTestEnv(t)
	cfg.MaxMicroTasks = 1
	mock := &llm.MockProvider{Responses: []llm.ChatResponse{
		{Content: `{"tasks":[{"id":"t1","goal":"Read version.txt","tools":["read_range"]}]}`},
		{Reasoning: "I should call read_range.", Content: `{"status":"ok","summary":"finished task t1","artifact":"read_range returned the file"}`},
		{Reasoning: "I should call read_range.", Content: `{"status":"ok","summary":"finished task t1"}`},
		{Content: "not a plan"},
	}}
	eng, err := NewEngine(cfg, mock, reg, nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := eng.Run(context.Background(), "Read version.txt")
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != "incomplete" && (len(res.Tasks) == 0 || res.Tasks[0].Status != "failed") {
		t.Fatalf("fake success was accepted: %+v", res)
	}
	if len(mock.Requests) > 4 {
		t.Fatalf("kept asking the model: %d calls", len(mock.Requests))
	}
}

func TestChecklistContinuesAfterAToolCall(t *testing.T) {
	cfg, reg := setupTestEnv(t)
	cfg.MaxMicroTasks = 4
	mock := &llm.MockProvider{Responses: []llm.ChatResponse{
		{Content: `{"more":true,"tasks":[{"id":"t1","goal":"Read version.txt","tools":["read_range"]}]}`},
		{ToolCalls: []llm.ToolCall{{ID: "c1", Name: "read_range", Arguments: json.RawMessage(`{"path":"version.txt"}`)}}},
		{Content: "Read version.txt.\n- [ ] Edit the greeting"},
		{Content: "Edited the greeting."},
		{Content: `{"more":false,"tasks":[]}`},
		{Content: `{"done":true,"missing":""}`}, // outcome check: nothing was written
		{Content: "Done."},
	}}
	eng, err := NewEngine(cfg, mock, reg, nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := eng.Run(context.Background(), "Update the version file and finish")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Tasks) < 2 {
		t.Fatalf("stopped after the first tool call: %+v", res.Tasks)
	}
	found := false
	for _, task := range res.Tasks {
		if strings.Contains(task.Task.Goal, "Edit the greeting") {
			found = true
		}
	}
	if !found {
		t.Fatalf("the remaining checklist item was not executed: %+v", res.Tasks)
	}
}

func TestNextSliceStartsWhenPlanSaysMore(t *testing.T) {
	cfg, reg := setupTestEnv(t)
	cfg.MaxMicroTasks = 4
	mock := &llm.MockProvider{Responses: []llm.ChatResponse{
		{Content: `{"more":true,"tasks":[{"id":"t1","goal":"Read version.txt","tools":["read_range"]}]}`},
		{ToolCalls: []llm.ToolCall{{ID: "c1", Name: "read_range", Arguments: json.RawMessage(`{"path":"version.txt"}`)}}},
		{Content: "version is v0.1.0."},
		{Content: `{"more":false,"tasks":[{"id":"t2","goal":"Report the version","tools":[]}]}`},
		{Content: "The version is v0.1.0."},
		{Content: "The version is v0.1.0."},
	}}
	eng, err := NewEngine(cfg, mock, reg, nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := eng.Run(context.Background(), "What version is in this workspace?")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Tasks) != 2 {
		t.Fatalf("tasks = %d, want the next slice", len(res.Tasks))
	}
	if res.Status != "completed" {
		t.Fatalf("status = %s", res.Status)
	}
}

func TestUnexecutedPlanItems(t *testing.T) {
	items := unexecutedPlan("- [x] done\n- [ ] read the file\n- [ ] edit the function\n")
	if len(items) != 2 || items[0] != "read the file" {
		t.Fatalf("checklist items: %#v", items)
	}
	numbered := unexecutedPlan("1. Inspect the handler\n2. Add the test\n")
	if len(numbered) != 2 {
		t.Fatalf("numbered items: %#v", numbered)
	}
	if len(unexecutedPlan("The answer is 4.")) != 0 {
		t.Fatal("a normal answer was treated as a plan")
	}
}

// A UI build goal with a spec URL is planned by the model: it writes the
// milestones, expands each one into steps, writes every file, and reviews the
// milestone. Prose is never accepted as a file.
func TestBuildGoalIsPlannedAndWrittenByTheModel(t *testing.T) {
	root := t.TempDir()
	cfg := config.Default()
	cfg.WorkspaceRoot = root
	cfg.AllowWrite = true
	cfg.MaxMicroTasks = 12
	cfg.TotalRunTokens = 500000
	cfg.MaxAuthorPasses = 1
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	ws, err := safety.NewWorkspace(root)
	if err != nil {
		t.Fatal(err)
	}
	reg, err := tool.NewRegistry(cfg.MaxToolOutputBytes, cfg.ToolTimeout)
	if err != nil {
		t.Fatal(err)
	}
	if err := builtin.RegisterAll(reg, ws, true); err != nil {
		t.Fatal(err)
	}
	spec := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"swagger":"2.0","paths":{"/widgets":{"get":{"tags":["Widgets"],"summary":"List widgets","parameters":[{"name":"page","in":"query","required":true,"type":"integer"}],"responses":{"200":{"schema":{"$ref":"#/definitions/common.ResponsePagination-any"}}}}}},"definitions":{"common.ResponsePagination-any":{"properties":{"data":{},"total":{"type":"integer"}}}}}`))
	}))
	defer spec.Close()

	mock := &llm.MockProvider{Responses: []llm.ChatResponse{
		{Content: `{"notes":"src/lib holds the axios client","milestones":[{"title":"Setup","goal":"project exists","services":[]},{"title":"Widgets","goal":"widgets list works","services":["Widgets"]}]}`},
		{Content: `{"steps":[{"type":"command","command":"true","purpose":"prepare"},{"type":"file","path":"src/lib/a.ts","purpose":"export const a = 1"}]}`},
		// thin plan retry: same plan
		{Content: `{"steps":[{"type":"command","command":"true","purpose":"prepare"},{"type":"file","path":"src/lib/a.ts","purpose":"export const a = 1"}]}`},
		{Content: "I will build a responsive UI using tailwind and then stop."},
		{Content: "```ts\nexport const a = 1\n```"},
		{Content: `{"complete":true}`},
		{Content: `{"steps":[{"type":"file","path":"src/features/widgets/api.ts","purpose":"widgets list api","deps":["src/lib/a.ts"]}]}`},
		{Content: `{"steps":[{"type":"file","path":"src/features/widgets/api.ts","purpose":"widgets list api","deps":["src/lib/a.ts"]}]}`},
		{Content: "```ts\nexport const listWidgets = () => 1\n```"},
		{Content: `{"complete":true}`},
	}}
	eng, err := NewEngine(cfg, mock, reg, nil)
	if err != nil {
		t.Fatal(err)
	}
	goal := "Build a complete responsive UI with Vite, Tailwind, shadcn, and react-query from " + spec.URL + "/doc.json"
	res, err := eng.Run(context.Background(), goal)
	if err != nil {
		t.Fatal(err)
	}
	if res.Status == "completed" {
		t.Fatalf("release gates were skipped: %s", res.Answer)
	}
	if !strings.Contains(mock.Requests[0].Messages[0].Content, "You are the lead architect") {
		t.Fatalf("first call is not the architect: %s", mock.Requests[0].Messages[0].Content)
	}
	plan, ok := loadAgentPlan(root)
	if !ok || len(plan.Milestones) != 2 || plan.Milestones[0].Status != "done" || plan.Milestones[1].Status != "done" {
		t.Fatalf("plan = %+v", plan)
	}
	if plan.Milestones[0].Steps[1].Attempts != 2 {
		t.Fatalf("prose reply was not retried: %+v", plan.Milestones[0].Steps[1])
	}
	if raw, _ := os.ReadFile(filepath.Join(root, "src", "lib", "a.ts")); string(raw) != "export const a = 1\n" {
		t.Fatalf("a.ts = %q", raw)
	}
	widgetPrompt := mock.Requests[8].Messages[1].Content
	if !strings.Contains(widgetPrompt, "GET /widgets") || !strings.Contains(widgetPrompt, "export const a = 1") {
		t.Fatalf("file prompt lacks contract or dep exports: %s", widgetPrompt)
	}
	if _, err := os.Stat(filepath.Join(root, ".minig", "ui-profile")); err == nil {
		t.Fatal("a template generator ran")
	}
}

func TestLongRequestIsBriefedThenPlannedByTheModel(t *testing.T) {
	cfg, reg := setupTestEnv(t)
	cfg.MaxMicroTasks = 1
	mock := &llm.MockProvider{Responses: []llm.ChatResponse{
		{Content: `{"brief":"Build the service UI from the documented API.","next":"Read version.txt"}`},
		{Content: `{"more":true,"tasks":[{"id":"t1","goal":"Read version.txt","tools":["read_range"]}]}`},
		{ToolCalls: []llm.ToolCall{{ID: "c1", Name: "read_range", Arguments: json.RawMessage(`{"path":"version.txt"}`)}}},
		{Content: "version.txt contains v0.1.0."},
	}}
	eng, err := NewEngine(cfg, mock, reg, nil)
	if err != nil {
		t.Fatal(err)
	}
	goal := "Build the product from http://127.0.0.1:7500/blue_admin/docs/doc.json. " + strings.Repeat("Use the real API and change one piece at a time. ", 24)
	res, err := eng.Run(context.Background(), goal)
	if err != nil {
		t.Fatal(err)
	}
	if len(mock.Requests) < 2 {
		t.Fatalf("model calls = %d, want a briefing and a plan", len(mock.Requests))
	}
	if !strings.Contains(mock.Requests[0].Messages[1].Content, "Spec URL:") {
		t.Fatalf("briefing packet = %s", mock.Requests[0].Messages[1].Content)
	}
	if strings.Contains(mock.Requests[0].Messages[1].Content, "generate_ui") {
		t.Fatal("briefing asked for a template")
	}
	if len(res.Tasks) != 1 || res.Tasks[0].ToolCalls != 1 {
		t.Fatalf("tasks = %+v", res.Tasks)
	}
	if _, err := os.Stat(filepath.Join(cfg.WorkspaceRoot, "src", "App.tsx")); err == nil {
		t.Fatal("the run wrote a templated page")
	}
}
