package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/semay-cli/minig-v0/internal/checkpoint"
	"github.com/semay-cli/minig-v0/internal/llm"
)

func TestMilestoneReplayIgnoresEmptyFileAndOldState(t *testing.T) {
	cfg, reg := setupTestEnv(t)
	if err := os.MkdirAll(filepath.Join(cfg.WorkspaceRoot, ".minig"), 0o755); err != nil {
		t.Fatal(err)
	}
	state := checkpoint.State{
		PromptHash: checkpoint.Hash("Read the Todo.md and rerun the last 17 milestones"),
		Completed:  []checkpoint.Milestone{{ID: "t1", Goal: "Read Todo.md", Summary: "Todo.md was not found"}},
		Pending:    []checkpoint.Milestone{{ID: "next", Goal: "locate Todo.md and read it again"}},
	}
	if err := checkpoint.Save(cfg.WorkspaceRoot, state); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg.WorkspaceRoot, "Todo.md"), []byte("\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mock := &llm.MockProvider{}
	eng, err := NewEngine(cfg, mock, reg, nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := eng.Run(context.Background(), "Read the Todo.md and rerun the last 17 milestones")
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != "failed" {
		t.Fatalf("status = %s answer = %s", res.Status, res.Answer)
	}
	if strings.Contains(strings.ToLower(res.Answer), "have been rerun") || strings.Contains(res.Answer, "state.json") && strings.Contains(res.Answer, "next step") {
		t.Fatalf("answer treated the old checkpoint as the milestone list: %s", res.Answer)
	}
	if !strings.Contains(res.Answer, "empty") || !strings.Contains(res.Answer, cfg.WorkspaceRoot) {
		t.Fatalf("answer = %s", res.Answer)
	}
	if len(mock.Requests) != 0 {
		t.Fatalf("model was called %d times for an empty milestone file", len(mock.Requests))
	}
}

func TestMilestoneReplayUsesLastItemsFromFile(t *testing.T) {
	cfg, reg := setupTestEnv(t)
	var body strings.Builder
	for i := 1; i <= 20; i++ {
		body.WriteString("- milestone " + string(rune('0'+(i%10))) + "\n")
	}
	// Number the lines explicitly so the last two are unambiguous.
	body.Reset()
	for i := 1; i <= 20; i++ {
		body.WriteString("- milestone item " + itoa(i) + "\n")
	}
	if err := os.WriteFile(filepath.Join(cfg.WorkspaceRoot, "Todo.md"), []byte(body.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	mock := &llm.MockProvider{Responses: []llm.ChatResponse{
		{ToolCalls: []llm.ToolCall{{ID: "c1", Name: "read_range", Arguments: json.RawMessage(`{"path":"Todo.md"}`)}}},
		{Content: `{"status":"ok","summary":"carried out milestone item 19","artifact":"item 19 done"}`},
		{ToolCalls: []llm.ToolCall{{ID: "c2", Name: "read_range", Arguments: json.RawMessage(`{"path":"Todo.md"}`)}}},
		{Content: `{"status":"ok","summary":"carried out milestone item 20","artifact":"item 20 done"}`},
		{Content: "Carried out milestone item 19 and milestone item 20 from Todo.md."},
	}}
	eng, err := NewEngine(cfg, mock, reg, nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := eng.Run(context.Background(), "Read the Todo.md and rerun the last 2 milestones")
	if err != nil {
		t.Fatal(err)
	}
	if len(mock.Requests) == 0 || strings.Contains(mock.Requests[0].Messages[0].Content, "Plan only the next") {
		t.Fatal("replay went through the planner")
	}
	joined := mock.Requests[0].Messages[1].Content
	if !strings.Contains(joined, "milestone item 19") {
		t.Fatalf("first task = %s", joined)
	}
	if strings.Contains(joined, "Read .minig/state.json") {
		t.Fatalf("task points at the checkpoint: %s", joined)
	}
	if !strings.Contains(res.Answer, "item 19") || !strings.Contains(res.Answer, "item 20") {
		t.Fatalf("answer = %s", res.Answer)
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var digits []byte
	for n > 0 {
		digits = append([]byte{byte('0' + n%10)}, digits...)
		n /= 10
	}
	return string(digits)
}
