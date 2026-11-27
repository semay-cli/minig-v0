package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/semay-cli/minig-v0/internal/llm"
)

// Stage 1 restates the request inside the first planner call; stage 3 checks
// the results against its completion check and plans what is missing instead
// of reporting the first plausible output as done.
func TestThreeStagesFixPlanExecuteToCompletion(t *testing.T) {
	cfg, reg := setupTestEnv(t)
	cfg.MaxMicroTasks = 8
	mock := &llm.MockProvider{Responses: []llm.ChatResponse{
		{Content: `{"fixed":{"goal":"report the version and its release notes","type":"question","done_when":"both the version and the notes are stated","constraints":["read only"],"missing":["no notes file named; assume NOTES.md"]},"more":false,"tasks":[{"id":"t1","goal":"State the version","tools":[]}]}`},
		{Content: "The version is v0.1.0."},
		{Content: `{"done":false,"missing":"State the release notes"}`},
		{Content: `{"more":false,"tasks":[{"id":"t2","goal":"State the release notes","tools":[]}]}`},
		{Content: "There are no release notes."},
		{Content: `{"done":true,"missing":""}`},
		{Content: "Version v0.1.0; no release notes."},
	}}
	var events []string
	eng, err := NewEngine(cfg, mock, reg, ObserverFunc(func(ev Event) { events = append(events, ev.Message) }))
	if err != nil {
		t.Fatal(err)
	}
	res, err := eng.Run(context.Background(), "whats the version + notes")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Tasks) != 2 || !strings.Contains(res.Tasks[1].Task.Goal, "release notes") {
		t.Fatalf("the missing part was not planned and run: %+v", res.Tasks)
	}
	if res.Status != "completed" {
		t.Fatalf("status %s", res.Status)
	}
	if !strings.Contains(res.Answer, "Assumptions made: no notes file named") {
		t.Fatalf("assumptions must be reported: %q", res.Answer)
	}
	if !strings.Contains(strings.Join(events, "\n"), "understood as (question): report the version") {
		t.Fatalf("the fixed prompt must be shown: %v", events)
	}
	// Later stages work from the fixed prompt, not the raw wording.
	if p := mock.Requests[3].Messages[1].Content; !strings.Contains(p, "Done when: both the version and the notes are stated") {
		t.Fatalf("re-planning did not use the fixed prompt: %s", p)
	}
}

func TestUnmetCompletionCheckIsNotReportedDone(t *testing.T) {
	cfg, reg := setupTestEnv(t)
	cfg.MaxMicroTasks = 2
	mock := &llm.MockProvider{Responses: []llm.ChatResponse{
		{Content: `{"fixed":{"goal":"say how the app is deployed","type":"question","done_when":"the deploy command is named"},"more":false,"tasks":[{"id":"t1","goal":"Describe deploying","tools":[]}]}`},
		{Content: "You would deploy it with a script."},
		{Content: `{"done":false,"missing":"Name the actual deploy command"}`},
		{Content: `{"more":false,"tasks":[]}`},
		// The planner gave nothing new, so the missing work runs as a step.
		{Content: "There is no deploy target configured."},
		{Content: "There is no deploy target configured."}, // after the nudge to use a bound tool
		{Content: `{"more":false,"tasks":[]}`},             // split attempt for the failed step
		{Content: "Not deployed."},
	}}
	eng, err := NewEngine(cfg, mock, reg, nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := eng.Run(context.Background(), "deploy it")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Tasks) != 2 || res.Tasks[1].Task.ID != "gap1" {
		t.Fatalf("the missing work must run as a step: %+v", res.Tasks)
	}
	if res.Status == "completed" || !strings.Contains(res.Answer, "Not done yet: Name the actual deploy command") {
		t.Fatalf("an unmet completion check must not read as done: %s %q", res.Status, res.Answer)
	}
}

func TestUngroundedPaths(t *testing.T) {
	results := []TaskResult{{ToolTrace: []ToolTraceItem{{Tool: "glob_files", Output: "internal/agent/author.go\ninternal/agent/engine.go"}}}}
	got := ungroundedPaths("The largest is internal/agent/author.go, not cmd/agent/main.go.", results)
	if len(got) != 1 || got[0] != "cmd/agent/main.go" {
		t.Fatalf("got %v", got)
	}
}

func TestNextStepSeesPreviousToolOutput(t *testing.T) {
	done := []TaskResult{{Task: MicroTask{ID: "t1"}, Output: "Found 96 files.", ToolTrace: []ToolTraceItem{{Tool: "glob_files", Output: "internal/agent/author.go"}}}}
	p := renderTaskPrompt("/w", "g", MicroTask{ID: "t2", Goal: "find the largest"}, done, "", "", "", "")
	if !strings.Contains(p, "internal/agent/author.go") {
		t.Fatalf("the file list from the previous step is missing:\n%s", p)
	}
	// A dependency on a step from an earlier slice still shows its output.
	p = renderTaskPrompt("/w", "g", MicroTask{ID: "x", Uses: []string{"t1"}, DependsOn: nil}, done, "", "", "", "")
	if !strings.Contains(p, "glob_files: internal/agent/author.go") {
		t.Fatalf("cross-slice evidence missing:\n%s", p)
	}
}

// Phase 2: an actionable plan ends with an end-to-end verification that
// observes the success criteria with a tool; the completion check judges that
// evidence, a fix is planned, and verification runs again.
func TestActionablePlanEndsWithRealVerification(t *testing.T) {
	cfg, reg := setupTestEnv(t)
	cfg.MaxMicroTasks = 4
	mock := &llm.MockProvider{Responses: []llm.ChatResponse{
		{Content: `{"fixed":{"goal":"set the version to v0.2.0","type":"coding","done_when":"version.txt contains v0.2.0","success_criteria":["version.txt contains v0.2.0"]},"more":false,"tasks":[{"id":"t1","goal":"Describe the change","tools":[]}]}`},
		{Content: "Described the change."},
		{ToolCalls: []llm.ToolCall{{ID: "v1", Name: "read_range", Arguments: json.RawMessage(`{"path":"version.txt"}`)}}},
		{Content: "Not met: version.txt contains v0.1.0."},
		{Content: `{"done":false,"missing":"Change version.txt to v0.2.0"}`},
		{Content: `{"more":false,"tasks":[{"id":"t2","goal":"Explain the remaining edit","tools":[]}]}`},
		{Content: "Explained."},
		{ToolCalls: []llm.ToolCall{{ID: "v2", Name: "read_range", Arguments: json.RawMessage(`{"path":"version.txt"}`)}}},
		{Content: "Not met: still v0.1.0."},
		{Content: "The version is still v0.1.0."},
	}}
	eng, err := NewEngine(cfg, mock, reg, nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := eng.Run(context.Background(), "bump the version to v0.2.0")
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, r := range res.Tasks {
		ids = append(ids, r.Task.ID)
	}
	if len(ids) != 4 || ids[0] != "t1" || ids[1] != "verify1" || !strings.HasSuffix(ids[2], "t2") || ids[3] != "verify2" {
		t.Fatalf("steps %v", ids)
	}
	v := res.Tasks[1]
	if len(v.ToolTrace) == 0 || v.ToolTrace[0].Tool != "read_range" || !strings.Contains(v.ToolTrace[0].Output, "v0.1.0") {
		t.Fatalf("verification must observe real output: %+v", v.ToolTrace)
	}
	if !strings.Contains(v.Task.Goal, "version.txt contains v0.2.0") {
		t.Fatalf("verification must check the success criteria: %s", v.Task.Goal)
	}
	if res.Status == "completed" || !strings.Contains(res.Answer, "Not done yet: Change version.txt to v0.2.0") {
		t.Fatalf("unverified work must not read as done: %s %q", res.Status, res.Answer)
	}
}

func TestOldChecklistIsIgnoredUnlessAsked(t *testing.T) {
	if mentionsChecklist.MatchString("fix the login page error") {
		t.Fatal("a new task must not pull in TODO.md")
	}
	for _, p := range []string{"continue the TODO.md", "resume milestone 3", "pick up where we left off"} {
		if !mentionsChecklist.MatchString(p) {
			t.Fatalf("%q asks for the checklist", p)
		}
	}
}

func TestChunkRequestKeepsEveryPart(t *testing.T) {
	var parts []string
	for i := 0; i < 12; i++ {
		parts = append(parts, fmt.Sprintf("Section %d\nRequirement %d: %s", i, i, strings.Repeat("detail ", 60)))
	}
	text := strings.Join(parts, "\n\n")
	chunks := chunkRequest(text)
	if len(chunks) < 3 {
		t.Fatalf("a long request must be split: %d", len(chunks))
	}
	joined := strings.Join(chunks, "\n")
	for i := 0; i < 12; i++ {
		if !strings.Contains(joined, fmt.Sprintf("Requirement %d:", i)) {
			t.Fatalf("requirement %d was dropped", i)
		}
	}
	for _, c := range chunks {
		if len(c) > ingestChunkBytes+10 {
			t.Fatalf("chunk too long: %d", len(c))
		}
	}
}

func TestProjectSnapshotHidesEnvValues(t *testing.T) {
	root := t.TempDir()
	_ = os.WriteFile(filepath.Join(root, ".env"), []byte("DB_PASSWORD=hunter2\nexport API_URL=http://x\n"), 0o644)
	_ = os.WriteFile(filepath.Join(root, "package.json"), []byte(`{"name":"web","scripts":{"dev":"vite","build":"vite build"},"dependencies":{"react":"19"}}`), 0o644)
	snap := projectSnapshot(root)
	if strings.Contains(snap, "hunter2") || !strings.Contains(snap, "DB_PASSWORD, API_URL") || !strings.Contains(snap, "scripts: build, dev") || !strings.Contains(snap, "deps: react") {
		t.Fatalf("snapshot:\n%s", snap)
	}
}

func TestPickToolsByWhatTheStepIsAbout(t *testing.T) {
	avail := []string{"read_range", "workspace_terminal", "browser_check", "observability_http", "log_analyze", "git_insights"}
	got := pickTools("the login page renders with no console errors", avail, nil)
	if len(got) == 0 || got[0] != "browser_check" {
		t.Fatalf("a UI criterion needs the browser: %v", got)
	}
	got = pickTools("GET /api/v1/users returns status 200", avail, nil)
	if !contains(got, "observability_http") {
		t.Fatalf("an endpoint criterion needs HTTP: %v", got)
	}
	if got := pickTools("x", avail, []string{"workspace_terminal", "read_range"}); len(got) != 2 {
		t.Fatalf("fallbacks: %v", got)
	}
}

func TestUIClaimsNeedABrowser(t *testing.T) {
	avail := []string{"browser_check", "web_fetch"}
	fetched := []TaskResult{{ToolTrace: []ToolTraceItem{{Tool: "web_fetch", Output: "<h1>Hello</h1>"}}}}
	if requiredEvidence("check the page shows the heading and has no JavaScript errors", fetched, avail) == "" {
		t.Fatal("raw HTML cannot prove what renders")
	}
	rendered := []TaskResult{{ToolTrace: []ToolTraceItem{{Tool: "browser_check", Error: "page check failed: uncaught exception"}}}}
	if requiredEvidence("check the page shows the heading", rendered, avail) != "" {
		t.Fatal("a browser render is the evidence, even when it found a problem")
	}
	if requiredEvidence("how many go files are there", fetched, avail) != "" {
		t.Fatal("not a UI question")
	}
}

func TestRepeatsEvidence(t *testing.T) {
	a := TaskResult{ToolTrace: []ToolTraceItem{{Tool: "browser_check", Output: "RESULT: FAIL: uncaught"}}}
	b := TaskResult{ToolTrace: []ToolTraceItem{{Tool: "browser_check", Output: "RESULT: FAIL: uncaught"}}}
	c := TaskResult{ToolTrace: []ToolTraceItem{{Tool: "browser_check", Output: "RESULT: PASS"}}}
	if !repeatsEvidence([]TaskResult{a, b}) || repeatsEvidence([]TaskResult{a, c}) || repeatsEvidence([]TaskResult{a}) {
		t.Fatal("repeat detection")
	}
}
