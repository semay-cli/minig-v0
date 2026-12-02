package agent

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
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

func setupWriteEnv(t *testing.T) (config.Config, *tool.Registry) {
	t.Helper()
	cfg, _ := setupTestEnv(t)
	cfg.AllowWrite = true
	ws, err := safety.NewWorkspace(cfg.WorkspaceRoot)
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
	return cfg, reg
}

func noWeb(t *testing.T) *[]string {
	t.Helper()
	var queries []string
	old := webLookup
	webLookup = func(_ context.Context, q string, _ int) ([]string, error) {
		queries = append(queries, q)
		return []string{"Fix for " + q + " — https://example.test/answer\n  install the missing package"}, nil
	}
	t.Cleanup(func() { webLookup = old })
	return &queries
}

// answerPlanning answers the planning calls that come before the first
// planner slice. The analysis repeats the "fixed" restatement of the next
// queued reply, so each test still states its task in one place.
func answerPlanning(mock *llm.MockProvider) *llm.MockProvider {
	mock.Answer = func(m *llm.MockProvider, req llm.ChatRequest) (llm.ChatResponse, bool) {
		switch req.Messages[0].Content {
		case analysisSystemPrompt:
			fixed := &FixedPrompt{Goal: "carry out the request", Type: "other", DoneWhen: "it is carried out"}
			if len(m.Responses) > 0 {
				if f := parseFixedPrompt(m.Responses[0].Content); f != nil {
					fixed = f
				}
			}
			scope := scopeAnswer
			if fixed.Actionable() {
				scope = scopeChange
			}
			raw, _ := json.Marshal(map[string]any{"goal": fixed.Goal, "type": fixed.Type, "done_when": fixed.DoneWhen, "scope": scope})
			return llm.ChatResponse{Content: string(raw)}, true
		case blueprintSystemPrompt:
			return llm.ChatResponse{Content: `{"architecture":["edit in place"],"files":[{"path":"version.txt","purpose":"holds the version of the project"}],"checks":[{"requirements":["R1"],"type":"command","target":"cat version.txt"}]}`}, true
		case reviewPlanSystemPrompt:
			return llm.ChatResponse{Content: `{"approved":true}`}, true
		}
		return llm.ChatResponse{}, false
	}
	return mock
}

func seedHistory(t *testing.T, root string, h taskHistory) {
	t.Helper()
	raw, _ := json.Marshal(h)
	if err := os.MkdirAll(filepath.Join(root, ".minig"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".minig", historyName), raw, 0o644); err != nil {
		t.Fatal(err)
	}
}

func planRequests(mock *llm.MockProvider) []string {
	var out []string
	for _, r := range mock.Requests {
		if len(r.Messages) > 1 && strings.Contains(r.Messages[0].Content, "Plan only the next") {
			out = append(out, r.Messages[1].Content)
		}
	}
	return out
}

// "continue" resumes the unfinished task from its first step that is not
// done, under the task's own brief, without planning it again.
func TestContinueResumesFirstPendingMicroTask(t *testing.T) {
	cfg, reg := setupTestEnv(t)
	cfg.AllowWrite = true
	seedHistory(t, cfg.WorkspaceRoot, taskHistory{Active: "task-1", Tasks: []TaskRecord{{
		ID: "task-1", Request: "report the version and the go version", Status: "active",
		Brief: "Goal: report the version and the go version\nTask type: question\n",
		Fixed: &FixedPrompt{Goal: "report the version and the go version", Type: "question", DoneWhen: "both are stated"},
		Steps: []StepRecord{
			{ID: "s1", Goal: "Read version.txt", Status: "done", Result: "version.txt: v0.1.0"},
			{ID: "s2", Goal: "State both versions", Status: "pending"},
		},
	}}})
	mock := &llm.MockProvider{Responses: []llm.ChatResponse{
		{Content: "The version is v0.1.0."},
		{Content: `{"done":true,"missing":""}`},
		{Content: "Version v0.1.0."},
	}}
	var events []string
	eng, err := NewEngine(cfg, mock, reg, ObserverFunc(func(ev Event) { events = append(events, ev.Message) }))
	if err != nil {
		t.Fatal(err)
	}
	res, err := eng.Run(context.Background(), "continue")
	if err != nil {
		t.Fatal(err)
	}
	if len(planRequests(mock)) != 0 {
		t.Fatal("a resumed task must not be planned again")
	}
	if len(res.Tasks) != 2 || res.Tasks[0].Task.ID != "s1" || res.Tasks[1].Task.ID != "s2" {
		t.Fatalf("expected the finished s1 and the resumed s2: %+v", res.Tasks)
	}
	if w := mock.Requests[0].Messages[1].Content; !strings.Contains(w, "active_task: [s2]") || !strings.Contains(w, "report the version and the go version") {
		t.Fatalf("the resumed step must run under the task's brief: %s", w)
	}
	if !strings.Contains(strings.Join(events, "\n"), "resuming") {
		t.Fatalf("resume must be announced: %v", events)
	}
	h := loadHistory(cfg.WorkspaceRoot)
	if len(h.Tasks) != 1 || h.Tasks[0].Status != "done" {
		t.Fatalf("the resumed task must be recorded as done, not duplicated: %+v", h.Tasks)
	}
}

// A follow-up that names a file an earlier task changed starts from that
// task's COMPACT_CONTEXT; the planner sees it inside the EVIDENCE_SUMMARY.
func TestRelatedFollowUpGetsCompactContext(t *testing.T) {
	cfg, reg := setupTestEnv(t)
	cfg.AllowWrite = true
	noWeb(t)
	seedHistory(t, cfg.WorkspaceRoot, taskHistory{Tasks: []TaskRecord{{
		ID: "task-1", Request: "set the version to v0.1.0", Status: "done", Started: "2026-11-01T00:00:00Z", Updated: "2026-11-01T00:00:00Z",
		Fixed: &FixedPrompt{Goal: "set the version to v0.1.0"}, Files: []string{"version.txt"},
		Decisions: []string{"assumed: semver without a v prefix is wrong"}, Answer: "version.txt now holds v0.1.0",
	}}})
	mock := &llm.MockProvider{Responses: []llm.ChatResponse{
		{Content: `{"fixed":{"goal":"say what version.txt holds","type":"question","done_when":"the value is stated"},"more":false,"tasks":[{"id":"t1","goal":"State the version","tools":[]}]}`},
		{Content: "v0.1.0"},
		{Content: `{"done":true,"missing":""}`},
	}}
	answerPlanning(mock)
	eng, err := NewEngine(cfg, mock, reg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Run(context.Background(), "what does version.txt hold now"); err != nil {
		t.Fatal(err)
	}
	plans := planRequests(mock)
	if len(plans) == 0 {
		t.Fatal("no planner call")
	}
	p := plans[0]
	for _, want := range []string{"EVIDENCE_SUMMARY", "COMPACT_CONTEXT", "task-1", "Modified files: version.txt", "assumed: semver"} {
		if !strings.Contains(p, want) {
			t.Fatalf("planner prompt lacks %q:\n%s", want, p)
		}
	}
	h := loadHistory(cfg.WorkspaceRoot)
	if len(h.Tasks) != 2 || len(h.Tasks[1].Related) != 1 || h.Tasks[1].Related[0] != "task-1" {
		t.Fatalf("the follow-up must be a new task linked to task-1: %+v", h.Tasks)
	}
}

// An unrelated task starts fresh: no earlier context, and no model call to
// decide it.
func TestUnrelatedTaskStartsFresh(t *testing.T) {
	cfg, reg := setupTestEnv(t)
	cfg.AllowWrite = true
	seedHistory(t, cfg.WorkspaceRoot, taskHistory{Tasks: []TaskRecord{{
		ID: "task-1", Request: "rename the payment webhook handler", Status: "done", Files: []string{"src/webhook.ts"},
	}}})
	mock := &llm.MockProvider{Responses: []llm.ChatResponse{
		{Content: `{"fixed":{"goal":"count Go files","type":"question","done_when":"a count is given"},"more":false,"tasks":[{"id":"t1","goal":"Count","tools":[]}]}`},
		{Content: "None."},
		{Content: `{"done":true,"missing":""}`},
	}}
	answerPlanning(mock)
	eng, err := NewEngine(cfg, mock, reg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Run(context.Background(), "how many golang sources exist"); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(mock.Requests[0].Messages[0].Content, "earlier tasks") {
		t.Fatal("an unrelated prompt must not need a relation call")
	}
	if p := planRequests(mock)[0]; strings.Contains(p, "COMPACT_CONTEXT") || strings.Contains(p, "webhook") {
		t.Fatalf("unrelated history leaked into the plan:\n%s", p)
	}
}

// Seen in a live session: a plan was rejected, the user added "there is no
// git involved here …", that was planned alone, and the model made up a
// "Hello, World!" program as the goal.
func TestACorrectionAfterAnUnfinishedPlanAddsToIt(t *testing.T) {
	cfg, reg := setupTestEnv(t)
	cfg.AllowWrite = true
	noWeb(t)
	request := "build me a backend service that uses fastapi and sqlalchemy"
	seedHistory(t, cfg.WorkspaceRoot, taskHistory{Active: "task-1", Tasks: []TaskRecord{{
		ID: "task-1", Request: request, Status: "incomplete", Open: []string{"an approved plan"},
		Answer: "Nothing was written, because no plan was approved.",
	}}})
	mock := &llm.MockProvider{Responses: []llm.ChatResponse{{Content: `{"message":"adds_to_it"}`}}}
	var analysed string
	mock.Answer = func(m *llm.MockProvider, req llm.ChatRequest) (llm.ChatResponse, bool) {
		switch req.Messages[0].Content {
		case addsToSystemPrompt:
			return llm.ChatResponse{}, false // from the queue
		case analysisSystemPrompt:
			analysed = req.Messages[1].Content
			return llm.ChatResponse{Content: `{"goal":"answer","type":"question","scope":"answer","done_when":"answered"}`}, true
		}
		if strings.Contains(req.Messages[0].Content, "Plan only the next") {
			return llm.ChatResponse{Content: `{"more":false,"tasks":[{"id":"t1","goal":"Answer","tools":[]}]}`}, true
		}
		return llm.ChatResponse{Content: `{"done":true,"missing":""}`}, true
	}
	eng, err := NewEngine(cfg, mock, reg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Run(context.Background(), "thre is no git involved here you are planning and starting from scratch"); err != nil {
		t.Fatal(err)
	}
	if len(mock.Requests) != 1 || !strings.Contains(mock.Requests[0].Messages[1].Content, request) {
		t.Fatal("after an unfinished request, the model must be asked with the whole request whether the message adds to it")
	}
	if !strings.Contains(analysed, request) || !strings.Contains(analysed, "Added by the user afterwards: thre is no git") {
		t.Fatalf("the analysis must see the original request with the correction:\n%s", analysed)
	}
}

// Wording that leans on earlier work is classified by the model.
func TestRelationAskedWhenWordingRefersBack(t *testing.T) {
	cfg, reg := setupTestEnv(t)
	cfg.AllowWrite = true
	seedHistory(t, cfg.WorkspaceRoot, taskHistory{Tasks: []TaskRecord{{
		ID: "task-1", Request: "find why login fails", Status: "incomplete", Open: []string{"token expiry not checked"},
	}}})
	mock := &llm.MockProvider{Responses: []llm.ChatResponse{
		{Content: `{"message":"new_job"}`}, // nothing ran, so it is asked first
		{Content: `{"related":["task-1"]}`},
		{Content: `{"fixed":{"goal":"explain the finding","type":"question","done_when":"explained"},"more":false,"tasks":[{"id":"t1","goal":"Explain","tools":[]}]}`},
		{Content: "Token expiry is not checked."},
		{Content: `{"done":true,"missing":""}`},
	}}
	answerPlanning(mock)
	eng, err := NewEngine(cfg, mock, reg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := eng.Run(context.Background(), "explain that in simpler words"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(mock.Requests[1].Messages[0].Content, "builds on earlier tasks") {
		t.Fatalf("expected a relation call: %s", mock.Requests[1].Messages[0].Content)
	}
	if p := planRequests(mock)[0]; !strings.Contains(p, "token expiry not checked") {
		t.Fatalf("the open issue of the related task must reach the planner:\n%s", p)
	}
}

func TestCompactCommandSavesSessionContext(t *testing.T) {
	cfg, reg := setupTestEnv(t)
	cfg.AllowWrite = true
	seedHistory(t, cfg.WorkspaceRoot, taskHistory{Tasks: []TaskRecord{
		{ID: "task-1", Started: "2026-11-01T00:00:00Z", Request: "add a health endpoint", Status: "done", Files: []string{"server/health.go"}, Decisions: []string{"assumed: GET /healthz"}, Answer: "added /healthz"},
		{ID: "task-2", Started: "2026-11-02T00:00:00Z", Request: "add metrics", Status: "incomplete", Files: []string{"server/metrics.go"}, Open: []string{"prometheus client not installed"},
			Steps: []StepRecord{{ID: "s1", Goal: "write metrics.go", Status: "done"}, {ID: "s2", Goal: "register the route", Status: "pending"}}},
	}})
	eng, err := NewEngine(cfg, &llm.MockProvider{}, reg, nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := eng.Run(context.Background(), "/compact")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"COMPACT_CONTEXT", "server/health.go", "server/metrics.go", "assumed: GET /healthz", "prometheus client not installed", "not run: register the route"} {
		if !strings.Contains(res.Answer, want) {
			t.Fatalf("compact lacks %q:\n%s", want, res.Answer)
		}
	}
	raw, err := os.ReadFile(filepath.Join(cfg.WorkspaceRoot, ".minig", compactName))
	if err != nil || !strings.Contains(string(raw), "COMPACT_CONTEXT") {
		t.Fatalf("compact_context.md not written: %v", err)
	}
	if h := loadHistory(cfg.WorkspaceRoot); h.Compact == "" {
		t.Fatal("the compact block must be kept for follow-ups")
	}
}

// /agentmd writes AGENTS.md from repository facts; a command the repository
// does not have survives neither the repair round nor the final check.
func TestAgentMDWritesGroundedFile(t *testing.T) {
	cfg, reg := setupWriteEnv(t)
	root := cfg.WorkspaceRoot
	must := func(p, s string) {
		_ = os.MkdirAll(filepath.Dir(filepath.Join(root, p)), 0o755)
		if err := os.WriteFile(filepath.Join(root, p), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	must("package.json", `{"name":"shop","scripts":{"dev":"vite","build":"tsc && vite build","test":"vitest"},"dependencies":{"react":"18"}}`)
	must("src/main.tsx", "export {}\n")
	must("README.md", "# Shop\nA storefront.\n")
	draft := "# AGENTS.md\n\n## Build and run\n- `npm run dev` starts the dev server\n- `npm run deploy` deploys\n- entry: `src/main.tsx`\n- config: `src/config.ts`\n"
	mock := &llm.MockProvider{Responses: []llm.ChatResponse{
		{Content: draft},
		{Content: draft}, // the repair round changes nothing
	}}
	eng, err := NewEngine(cfg, mock, reg, nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := eng.Run(context.Background(), "/agentmd")
	if err != nil {
		t.Fatal(err)
	}
	facts := mock.Requests[0].Messages[1].Content
	for _, want := range []string{"dev: vite", "build: tsc && vite build", "src/", "README.md"} {
		if !strings.Contains(facts, want) {
			t.Fatalf("facts lack %q:\n%s", want, facts)
		}
	}
	if len(mock.Requests) != 2 || !strings.Contains(mock.Requests[1].Messages[1].Content, "npm run deploy") {
		t.Fatal("ungrounded entries must be sent back once for repair")
	}
	raw, err := os.ReadFile(filepath.Join(root, "AGENTS.md"))
	if err != nil {
		t.Fatal(err)
	}
	doc := string(raw)
	if !strings.Contains(doc, "`npm run dev`") || !strings.Contains(doc, "`src/main.tsx`") {
		t.Fatalf("grounded lines must stay:\n%s", doc)
	}
	if strings.Contains(doc, "deploy") || strings.Contains(doc, "src/config.ts") {
		t.Fatalf("ungrounded lines must be removed:\n%s", doc)
	}
	if res.Status != "completed" || !strings.Contains(res.Answer, "Removed 2 line(s)") {
		t.Fatalf("the report must say what was removed: %s %q", res.Status, res.Answer)
	}
}

func TestEvidenceFindsDefinitionsRulesAndErrors(t *testing.T) {
	cfg, reg := setupTestEnv(t)
	root := cfg.WorkspaceRoot
	_ = os.MkdirAll(filepath.Join(root, "internal", "auth"), 0o755)
	_ = os.WriteFile(filepath.Join(root, "internal", "auth", "token.go"), []byte("package auth\n\nfunc ValidateToken(s string) error {\n\treturn nil\n}\n"), 0o644)
	_ = os.WriteFile(filepath.Join(root, "internal", "auth", "token_test.go"), []byte("package auth\n"), 0o644)
	_ = os.WriteFile(filepath.Join(root, "notes.md"), []byte("nothing here\n"), 0o644)
	_ = os.WriteFile(filepath.Join(root, "AGENTS.md"), []byte("# AGENTS.md\nRun `go test ./...` before finishing.\n"), 0o644)
	queries := noWeb(t)
	eng, err := NewEngine(cfg, &llm.MockProvider{}, reg, nil)
	if err != nil {
		t.Fatal(err)
	}
	ev := eng.gatherEvidence(context.Background(), "ValidateToken panics: panic: runtime error: invalid memory address", "")
	s := ev.Summary()
	for _, want := range []string{"internal/auth/token.go", "3: func ValidateToken", "internal/auth/token_test.go", "Repo rules (AGENTS.md)", "go test ./...", "Web search for"} {
		if !strings.Contains(s, want) {
			t.Fatalf("evidence lacks %q:\n%s", want, s)
		}
	}
	if len(*queries) != 1 || !strings.Contains((*queries)[0], "panic: runtime error") {
		t.Fatalf("the quoted error must be searched: %v", *queries)
	}
	if strings.Contains(s, "notes.md") {
		t.Fatalf("an unrelated file must not be listed:\n%s", s)
	}
}

func TestStepCheckDeterministicFailures(t *testing.T) {
	task := MicroTask{ID: "t1", Goal: "Start the app and confirm the page renders", DoneWhen: "the page renders the login form", Tools: []string{"workspace_terminal"}}
	static := TaskResult{Status: "completed", ToolCalls: 1, ToolTrace: []ToolTraceItem{{Tool: "workspace_terminal", Args: `{"command":"npm run build"}`, Output: "built in 2s"}}}
	if r := stepFailure(task, static); !strings.Contains(r, "runtime evidence") {
		t.Fatalf("a build is not proof that a page renders: %q", r)
	}
	errored := TaskResult{Status: "completed", ToolCalls: 1, ToolTrace: []ToolTraceItem{{Tool: "workspace_terminal", Error: "exit status 1: Cannot find module 'zod'"}}}
	if r := stepFailure(task, errored); !strings.Contains(r, "Cannot find module") {
		t.Fatalf("a failed call must fail the step with its error: %q", r)
	}
	nothing := TaskResult{Status: "completed"}
	if r := stepFailure(MicroTask{Goal: "Install zod", Tools: []string{"workspace_terminal"}, DoneWhen: "zod is in package.json"}, nothing); !strings.Contains(r, "no tool ran") {
		t.Fatalf("an action that ran nothing proves nothing: %q", r)
	}
	retried := TaskResult{Status: "completed", ToolCalls: 2, ToolTrace: []ToolTraceItem{{Tool: "read_range", Error: "no such file"}, {Tool: "read_range", Output: "ok"}}}
	if r := stepFailure(MicroTask{Goal: "Read the config", Tools: []string{"read_range"}}, retried); r != "" {
		t.Fatalf("a later success clears an earlier error: %q", r)
	}
}

func TestStepCheckAsksJudgeForObservedOutput(t *testing.T) {
	cfg, reg := setupTestEnv(t)
	mock := &llm.MockProvider{Responses: []llm.ChatResponse{{Content: `{"met":false,"missing":"2 tests failed: TestLogin"}`}}}
	eng, err := NewEngine(cfg, mock, reg, nil)
	if err != nil {
		t.Fatal(err)
	}
	ledger, _ := budget.NewLedger(budget.Limits{MaxTotalTokens: 100000, MaxTaskContextTokens: 16000, MaxMicroTasks: 4, MaxStepsPerTask: 4})
	task := MicroTask{ID: "t1", Goal: "Run the tests", DoneWhen: "all tests pass", Tools: []string{"workspace_terminal"}}
	res := TaskResult{Task: task, Status: "completed", Output: "ran tests", ToolCalls: 1, ToolTrace: []ToolTraceItem{{Tool: "workspace_terminal", Args: `{"command":"go test ./..."}`, Output: "--- FAIL: TestLogin\nFAIL"}}}
	got := eng.checkStep(context.Background(), ledger, task, res)
	if got.Status != "failed" || !strings.Contains(got.Check, "TestLogin") || !strings.HasPrefix(got.Output, "done_when not met") {
		t.Fatalf("the judge's verdict must fail the step: %+v", got)
	}
	if !strings.Contains(mock.Requests[0].Messages[1].Content, "--- FAIL: TestLogin") {
		t.Fatal("the judge must see the tool output")
	}
}

func TestFixAndRetryCarriesTheFailureReport(t *testing.T) {
	cfg, reg := setupWriteEnv(t)
	root := cfg.WorkspaceRoot
	_ = os.MkdirAll(filepath.Join(root, "src"), 0o755)
	_ = os.WriteFile(filepath.Join(root, "src", "a.ts"), []byte("import x from 'y'\nconst a = 1\nfoo(a)\nexport {}\n"), 0o644)
	queries := noWeb(t)
	eng, err := NewEngine(cfg, &llm.MockProvider{}, reg, nil)
	if err != nil {
		t.Fatal(err)
	}
	task := MicroTask{ID: "t2", Goal: "Typecheck the project", DoneWhen: "tsc reports no errors", Tools: []string{"workspace_terminal"}}
	res := TaskResult{Task: task, Status: "failed", Output: "failed: tsc errors", ToolTrace: []ToolTraceItem{{Tool: "workspace_terminal", Args: `{"command":"npx tsc --noEmit"}`, Output: "src/a.ts(3,1): error TS2304: Cannot find name 'foo'."}}}
	kids := eng.fixAndRetry(context.Background(), task, res)
	if len(kids) != 2 || kids[0].ID != "t2_fix1" || kids[1].ID != "t2_retry1" {
		t.Fatalf("expected a fix step then a retry: %+v", kids)
	}
	fix, retry := kids[0], kids[1]
	for _, want := range []string{"error TS2304: Cannot find name 'foo'", "src/a.ts around line 3", "   3  foo(a)", "Web search for"} {
		if !strings.Contains(fix.Context, want) {
			t.Fatalf("fix evidence lacks %q:\n%s", want, fix.Context)
		}
	}
	if !contains(fix.Tools, "edit_file") || !isFixStep(fix) || fix.Depth != 1 {
		t.Fatalf("the fix step edits files and is not split: %+v", fix)
	}
	if retry.Goal != task.Goal || retry.DoneWhen != task.DoneWhen || retry.FixRound != 1 || retry.FixOf != "t2" {
		t.Fatalf("the retry reruns the same step: %+v", retry)
	}
	if len(*queries) != 1 {
		t.Fatalf("the error must be looked up once: %v", *queries)
	}
	if p := renderTaskPrompt(root, "g", fix, nil, "", "", "", ""); !strings.Contains(p, "failure_evidence:\n") || !strings.Contains(p, "foo(a)") {
		t.Fatalf("the worker must see the failure evidence in full: %s", p)
	}
	// A second failure of the retry gets round 2; after that, re-planning.
	again := eng.fixAndRetry(context.Background(), retry, res)
	if again[0].ID != "t2_fix2" || again[1].FixRound != 2 {
		t.Fatalf("round 2: %+v", again)
	}
}

// End to end: a failing step is fixed and rerun before anything else runs.
func TestFailedEditIsRetriedWithTheFileAsItIs(t *testing.T) {
	cfg, reg := setupWriteEnv(t)
	cfg.MaxMicroTasks = 8
	noWeb(t)
	mock := &llm.MockProvider{Responses: []llm.ChatResponse{
		{Content: `{"fixed":{"goal":"version.txt holds v0.2.0","type":"coding","done_when":"version.txt contains v0.2.0"},"more":false,"tasks":[{"id":"t1","goal":"Change v0.1.0 to v0.2.0 in version.txt","done_when":"version.txt contains v0.2.0","tools":["edit_file"]}]}`},
		// t1: the edit uses text that is not in the file.
		{ToolCalls: []llm.ToolCall{{ID: "e1", Name: "edit_file", Arguments: json.RawMessage(`{"path":"version.txt","old_text":"version 0.9","new_text":"v0.2.0"}`)}}},
		{Content: `{"status":"failed","summary":"edit failed"}`},
		// A wrong old_text is a tool-input error, not a project bug: the step
		// runs again with the error and the file as it is now.
		{ToolCalls: []llm.ToolCall{{ID: "r1", Name: "edit_file", Arguments: json.RawMessage(`{"path":"version.txt","old_text":"v0.1.0","new_text":"v0.2.0"}`)}}},
		{Content: `{"status":"ok","summary":"version.txt contains v0.2.0"}`},
		// verify1 observes the file.
		{ToolCalls: []llm.ToolCall{{ID: "v1", Name: "read_range", Arguments: json.RawMessage(`{"path":"version.txt"}`)}}},
		{Content: `{"status":"ok","summary":"met: version.txt contains v0.2.0"}`},
		{Content: `{"done":true,"missing":""}`},
		{Content: `{"confirmed":true,"evidence":"v0.2.0"}`},
		{Content: "version.txt now says v0.2.0."},
	}}
	answerPlanning(mock)
	eng, err := NewEngine(cfg, mock, reg, nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := eng.Run(context.Background(), "fix version.txt to say v0.2.0")
	if err != nil {
		for i, r := range mock.Requests {
			last := r.Messages[len(r.Messages)-1].Content
			if k := strings.Index(last, "active_task"); k >= 0 {
				last = last[k:]
			}
			t.Logf("req %d: sys=%.70q last=%.140q", i, r.Messages[0].Content, last)
		}
		t.Fatal(err)
	}
	var ids []string
	for _, r := range res.Tasks {
		ids = append(ids, r.Task.ID)
	}
	if len(ids) < 2 || ids[0] != "t1" || ids[1] != "t1_retry1" {
		t.Fatalf("expected t1 then t1_retry1: %v", ids)
	}
	retryPrompt := ""
	for _, r := range mock.Requests {
		if len(r.Messages) > 1 && strings.Contains(r.Messages[1].Content, "active_task: [t1_retry1]") {
			retryPrompt = r.Messages[1].Content
			break
		}
	}
	for _, want := range []string{"failure_evidence:", "The previous attempt failed: old_text not found", "current content of version.txt", "<<<\nv0.1.0\n>>>"} {
		if !strings.Contains(retryPrompt, want) {
			t.Fatalf("the retry must see %q:\n%s", want, retryPrompt)
		}
	}
	raw, _ := os.ReadFile(filepath.Join(cfg.WorkspaceRoot, "version.txt"))
	if !strings.Contains(string(raw), "v0.2.0") {
		t.Fatalf("the fix was not applied: %q", raw)
	}
}

func TestEngineCommandParsing(t *testing.T) {
	for in, want := range map[string]string{"/agentmd": "agentmd", "/AGENTMD keep it short": "agentmd", "/compact": "compact", "/plan": "", "compact": ""} {
		name, _, ok := engineCommand(in)
		if (want == "") == ok || name != want {
			t.Fatalf("%q: got %q %v", in, name, ok)
		}
	}
}

func TestCheckCommandsComeFromTheProject(t *testing.T) {
	root := t.TempDir()
	_ = os.WriteFile(filepath.Join(root, "go.mod"), []byte("module x\n"), 0o644)
	_ = os.WriteFile(filepath.Join(root, "Makefile"), []byte("test:\n\tgo test ./...\n"), 0o644)
	got := checkCommands(root, "go build ./... succeeds and all tests pass; also run npm run lint")
	if strings.Join(got, " | ") != "go build ./... | make test" {
		t.Fatalf("named go build, then the Makefile test target, and no npm (no package.json): %v", got)
	}
	web := t.TempDir()
	_ = os.WriteFile(filepath.Join(web, "package.json"), []byte(`{"scripts":{"build":"vite build"}}`), 0o644)
	_ = os.WriteFile(filepath.Join(web, "tsconfig.json"), []byte(`{}`), 0o644)
	if got := checkCommands(web, "the app builds with no TypeScript errors"); strings.Join(got, " | ") != "npm run build | npx tsc --noEmit" {
		t.Fatalf("got %v", got)
	}
	if got := checkCommands(web, "the page renders"); len(got) != 0 {
		t.Fatalf("nothing to run for a render check: %v", got)
	}
}

func TestExitZeroMeetsASuccessDoneWhen(t *testing.T) {
	cfg, reg := setupTestEnv(t)
	mock := &llm.MockProvider{}
	eng, _ := NewEngine(cfg, mock, reg, nil)
	ledger, _ := budget.NewLedger(budget.Limits{MaxTotalTokens: 100000, MaxTaskContextTokens: 16000, MaxMicroTasks: 4, MaxStepsPerTask: 4})
	task := MicroTask{ID: "t1", Goal: "Run go build ./...", DoneWhen: "the build succeeds", Tools: []string{"workspace_terminal"}}
	res := TaskResult{Task: task, Status: "completed", ToolCalls: 1, ToolTrace: []ToolTraceItem{{Tool: "workspace_terminal", Args: `{"command":"go build ./..."}`, Output: "Exit code: 0 (completed with no output)"}}}
	if got := eng.checkStep(context.Background(), ledger, task, res); got.Status != "completed" || !strings.Contains(got.Check, "exit code 0") || len(mock.Requests) != 0 {
		t.Fatalf("a silent exit 0 meets 'succeeds' without a judge: %+v", got)
	}
}

func TestEditStepSeesTheCurrentFile(t *testing.T) {
	root := t.TempDir()
	_ = os.MkdirAll(filepath.Join(root, "internal", "cart"), 0o755)
	_ = os.WriteFile(filepath.Join(root, "internal", "cart", "cart.go"), []byte("package cart\n\nfunc Total() int { return 1 }\n"), 0o644)
	view := editTargets(root, MicroTask{Goal: "Edit internal/cart/cart.go to add shippingFee", Tools: []string{"edit_file"}})
	if !strings.Contains(view, "current content of internal/cart/cart.go") || !strings.Contains(view, "func Total() int { return 1 }") {
		t.Fatalf("view: %s", view)
	}
	if editTargets(root, MicroTask{Goal: "Read internal/cart/cart.go", Tools: []string{"read_range"}}) != "" {
		t.Fatal("only edit steps get the file view")
	}
}

func TestToolMisuseIsRetriedWithoutAFixStep(t *testing.T) {
	cfg, reg := setupWriteEnv(t)
	noWeb(t)
	eng, _ := NewEngine(cfg, &llm.MockProvider{}, reg, nil)
	task := MicroTask{ID: "t3", Goal: "Edit version.txt", Tools: []string{"edit_file"}}
	res := TaskResult{Task: task, Status: "failed", ToolTrace: []ToolTraceItem{{Tool: "edit_file", Args: `{"path":"version.txt"}`, Error: `old_text not found in "version.txt"`}}}
	kids := eng.fixAndRetry(context.Background(), task, res)
	if len(kids) != 1 || kids[0].ID != "t3_retry1" || !strings.Contains(kids[0].Context, "old_text not found") {
		t.Fatalf("expected one retry carrying the error: %+v", kids)
	}
}

func TestFailureLineAndPackageRelativeFiles(t *testing.T) {
	out := "Exit code: 1 (FAILED)\n?   \texample.com/shop/cmd/shop\t[no test files]\n--- FAIL: TestEmptyCart (0.00s)\n    cart_test.go:21: empty cart total = 499, want 0\nFAIL\n"
	res := TaskResult{ToolTrace: []ToolTraceItem{{Tool: "workspace_terminal", Args: `{"command":"make test"}`, Error: "command exited with code 1: ?   \texample.com/shop/cmd/shop\t[no test files]", Output: out}}}
	if got := failureLine(res); got != "cart_test.go:21: empty cart total = 499, want 0" {
		t.Fatalf("the assertion is the line to quote: %q", got)
	}
	root := t.TempDir()
	_ = os.MkdirAll(filepath.Join(root, "internal", "cart"), 0o755)
	_ = os.WriteFile(filepath.Join(root, "internal", "cart", "cart_test.go"), []byte("package cart\n"), 0o644)
	if p, ok := resolveFile(root, "cart_test.go"); !ok || p != "internal/cart/cart_test.go" {
		t.Fatalf("a package-relative name resolves to the one matching file: %q %v", p, ok)
	}
	task := MicroTask{ID: "t3", Goal: "Run make test", Tools: []string{"workspace_terminal"}}
	cfg, reg := setupWriteEnv(t)
	noWeb(t)
	eng, _ := NewEngine(cfg, &llm.MockProvider{}, reg, nil)
	kids := eng.fixAndRetry(context.Background(), task, res)
	if len(kids) != 2 || kids[1].ForceCommand != "make test" {
		t.Fatalf("the retry re-runs the same check command: %+v", kids)
	}
}

func TestUnbackedChangeClaimsAreCaught(t *testing.T) {
	results := []TaskResult{{ToolTrace: []ToolTraceItem{{Tool: "edit_file", Args: `{"path":"internal/cart/cart.go"}`}}}}
	answer := "The Discount field was added to internal/cart/cart.go. A new test was also added to internal/cart/cart_test.go. README.md was not changed."
	if got := unbackedClaims(answer, results); len(got) != 1 || got[0] != "internal/cart/cart_test.go" {
		t.Fatalf("only the unwritten test file is an unbacked claim: %v", got)
	}
}

func TestWrongCommandIsRetriedWithProjectCommands(t *testing.T) {
	cfg, reg := setupWriteEnv(t)
	noWeb(t)
	_ = os.WriteFile(filepath.Join(cfg.WorkspaceRoot, "go.mod"), []byte("module x\n"), 0o644)
	_ = os.WriteFile(filepath.Join(cfg.WorkspaceRoot, "Makefile"), []byte("test:\n\tgo test ./...\n"), 0o644)
	eng, _ := NewEngine(cfg, &llm.MockProvider{}, reg, nil)
	task := MicroTask{ID: "t4", Goal: "Run the cart tests", Tools: []string{"workspace_terminal"}}
	res := TaskResult{ToolTrace: []ToolTraceItem{{Tool: "workspace_terminal", Args: `{"command":"go test ./cart"}`, Error: "command exited with code 1: # ./cart\npattern ./cart: directory prefix cart does not contain main module or its selected dependencies", Output: "Exit code: 1 (FAILED)"}}}
	kids := eng.fixAndRetry(context.Background(), task, res)
	if len(kids) != 1 || kids[0].ForceCommand != "" || !strings.Contains(kids[0].Context, "make test") {
		t.Fatalf("a wrong command is corrected, not repeated or 'fixed' in code: %+v", kids)
	}
}

func TestChangeRequestIsNotDoneWithoutAChange(t *testing.T) {
	if madeChange([]TaskResult{{ToolTrace: []ToolTraceItem{{Tool: "read_range", Args: `{"path":"a.go"}`}, {Tool: "workspace_terminal", Args: `{"command":"go test ./..."}`, Output: "Exit code: 0"}}}}) {
		t.Fatal("reads and checks change nothing")
	}
	if !madeChange([]TaskResult{{ToolTrace: []ToolTraceItem{{Tool: "workspace_terminal", Args: `{"command":"npm install zod"}`, Output: "Exit code: 0"}}}}) {
		t.Fatal("an install changes the project")
	}
}

func TestUnaskedCommitStepsAreDropped(t *testing.T) {
	tasks := []MicroTask{{ID: "a", Goal: "Edit internal/cart/cart.go"}, {ID: "b", Goal: "Commit the changes with the required message", Tools: []string{"git"}}, {ID: "c", Goal: "State the release notes"}, {ID: "d", Goal: "Show the last commit message", Tools: []string{"git"}}}
	ctx := context.WithValue(context.Background(), requestKey{}, "add a discount field")
	var ids []string
	for _, t := range dropUnaskedWork(ctx, tasks) {
		ids = append(ids, t.ID)
	}
	if strings.Join(ids, ",") != "a,c,d" {
		t.Fatalf("only the unasked commit step goes: %v", ids)
	}
	asked := context.WithValue(context.Background(), requestKey{}, "add the field and commit it")
	if len(dropUnaskedWork(asked, tasks)) != 4 {
		t.Fatal("a request that asks for a commit keeps it")
	}
}

func TestAlreadyPresentChangeIsJudgedOnTheFile(t *testing.T) {
	cfg, reg := setupTestEnv(t)
	_ = os.WriteFile(filepath.Join(cfg.WorkspaceRoot, "cart.go"), []byte("type Item struct {\n\tDiscount int\n}\n"), 0o644)
	mock := &llm.MockProvider{Responses: []llm.ChatResponse{{Content: `{"met":true}`}}}
	eng, _ := NewEngine(cfg, mock, reg, nil)
	ledger, _ := budget.NewLedger(budget.Limits{MaxTotalTokens: 100000, MaxTaskContextTokens: 16000, MaxMicroTasks: 4, MaxStepsPerTask: 4})
	task := MicroTask{ID: "t3", Goal: "Edit cart.go to add a Discount field", DoneWhen: "Item has a Discount field", Tools: []string{"edit_file"}}
	res := TaskResult{Task: task, Status: "failed", Output: "failed: the model did not call the bound tool | cart.go already includes a Discount field"}
	got := eng.checkStep(context.Background(), ledger, task, res)
	if got.Status != "completed" || got.Check != "met (already in the file)" {
		t.Fatalf("a change already in the file is met, judged on the file: %+v", got)
	}
	if !strings.Contains(mock.Requests[0].Messages[1].Content, "Discount int") {
		t.Fatal("the judge must read the file itself")
	}
}

func TestRequestForATestNeedsATestFileChange(t *testing.T) {
	if !asksForTest.MatchString("add a Discount field, apply it in Total, and add a test for it") || asksForTest.MatchString("run the tests and tell me what fails") {
		t.Fatal("asksForTest")
	}
	code := []TaskResult{{ToolTrace: []ToolTraceItem{{Tool: "edit_file", Args: `{"path":"internal/cart/cart.go"}`}}}}
	if changedTestFile(code) {
		t.Fatal("a code change is not a test")
	}
	withTest := append(code, TaskResult{ToolTrace: []ToolTraceItem{{Tool: "edit_file", Args: `{"path":"internal/cart/cart_test.go"}`}}})
	if !changedTestFile(withTest) {
		t.Fatal("a _test.go edit is a test")
	}
}

func TestEditStepsGetEditTools(t *testing.T) {
	avail := []string{"edit_file", "write_file", "workspace_terminal", "read_range"}
	got := bindEditTools(MicroTask{Goal: "Add a new test function for the Discount field in internal/cart/cart_test.go", Tools: []string{"workspace_terminal"}}, avail)
	if len(got.Tools) == 0 || got.Tools[0] != "edit_file" {
		t.Fatalf("an add-to-file step edits: %v", got.Tools)
	}
	if got := bindEditTools(MicroTask{Goal: "Install zod with npm in package.json", Tools: []string{"workspace_terminal"}}, avail); got.Tools[0] != "workspace_terminal" {
		t.Fatalf("an install stays a command: %v", got.Tools)
	}
}

func TestEditGuardCatchesABrokenGoFile(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go not installed")
	}
	cfg, reg := setupTestEnv(t)
	root := cfg.WorkspaceRoot
	_ = os.WriteFile(filepath.Join(root, "go.mod"), []byte("module x\n\ngo 1.22\n"), 0o644)
	_ = os.MkdirAll(filepath.Join(root, "cart"), 0o755)
	_ = os.WriteFile(filepath.Join(root, "cart", "cart.go"), []byte("package cart\n\nfunc Total() int { return it.Price }\n"), 0o644)
	eng, _ := NewEngine(cfg, &llm.MockProvider{}, reg, nil)
	res := TaskResult{ToolTrace: []ToolTraceItem{{Tool: "edit_file", Args: `{"path":"cart/cart.go"}`, Output: "replaced"}}}
	if got := eng.editGuard(context.Background(), res); !strings.Contains(got, "cart.go:3") || !strings.Contains(got, "undefined: it") {
		t.Fatalf("the compile error in the edited file must be reported: %q", got)
	}
	_ = os.WriteFile(filepath.Join(root, "cart", "cart.go"), []byte("package cart\n\nfunc Total() int { return 1 }\n"), 0o644)
	if got := eng.editGuard(context.Background(), res); got != "" {
		t.Fatalf("a good edit passes: %q", got)
	}
}

func TestPassingCheckCommandMeetsDespiteImaginedOutput(t *testing.T) {
	cfg, reg := setupTestEnv(t)
	mock := &llm.MockProvider{}
	eng, _ := NewEngine(cfg, mock, reg, nil)
	ledger, _ := budget.NewLedger(budget.Limits{MaxTotalTokens: 100000, MaxTaskContextTokens: 16000, MaxMicroTasks: 4, MaxStepsPerTask: 4})
	task := MicroTask{ID: "t4", Goal: "Run the Go test suite", DoneWhen: "The terminal output shows all tests passing (e.g., 'ok  .../shop 0.003s')", Tools: []string{"workspace_terminal"}}
	res := TaskResult{Task: task, Status: "completed", ToolCalls: 1, ToolTrace: []ToolTraceItem{{Tool: "workspace_terminal", Args: `{"command":"cd /x && go test ./..."}`, Output: "Exit code: 0\n?   \texample.com/shop/cmd/shop\t[no test files]\nok  \texample.com/shop/internal/cart\t(cached)"}}}
	if got := eng.checkStep(context.Background(), ledger, task, res); got.Status != "completed" || len(mock.Requests) != 0 {
		t.Fatalf("go test exiting 0 means the tests pass: %+v", got)
	}
	if fixable(TaskResult{ToolTrace: []ToolTraceItem{{Tool: "workspace_terminal", Output: "Exit code: 0\nok"}}}) {
		t.Fatal("a judge-only failure must not send the code to the fix loop")
	}
}
