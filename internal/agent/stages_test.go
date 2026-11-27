package agent

import (
	"context"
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
		{Content: `{"fixed":{"goal":"deploy the app","type":"build","done_when":"the deploy URL answers"},"more":false,"tasks":[{"id":"t1","goal":"Describe deploying","tools":[]}]}`},
		{Content: "You would deploy it with a script."},
		{Content: `{"done":false,"missing":"Actually run the deploy"}`},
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
	if res.Status == "completed" || !strings.Contains(res.Answer, "Not done yet: Actually run the deploy") {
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
