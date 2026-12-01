package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/semay-cli/minig-v0/internal/checkpoint"
	"github.com/semay-cli/minig-v0/internal/config"
	"github.com/semay-cli/minig-v0/internal/llm"
	"github.com/semay-cli/minig-v0/internal/safety"
	"github.com/semay-cli/minig-v0/internal/tool"
	"github.com/semay-cli/minig-v0/internal/tool/builtin"
)

func writableEnv(t *testing.T) (config.Config, *tool.Registry) {
	t.Helper()
	cfg := config.Default()
	cfg.WorkspaceRoot = t.TempDir()
	cfg.AllowWrite = true
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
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

func writeThenJudge(verdict string, extra ...llm.ChatResponse) []llm.ChatResponse {
	out := []llm.ChatResponse{
		{Content: `{"more":false,"tasks":[{"id":"t1","goal":"Write notes.txt","tools":["write_file"]}]}`},
		{ToolCalls: []llm.ToolCall{{ID: "c1", Name: "write_file", Arguments: json.RawMessage(`{"path":"notes.txt","content":"hello\n"}`)}}},
		{Content: `{"status":"ok","summary":"Wrote notes.txt.","artifact":"notes.txt"}`},
		// The end-to-end step observes the file, and the completion check passes.
		{ToolCalls: []llm.ToolCall{{ID: "v1", Name: "workspace_terminal", Arguments: json.RawMessage(`{"command":"cat notes.txt"}`)}}},
		{Content: `{"status":"ok","summary":"met: notes.txt reads hello"}`},
		{Content: `{"done":true,"missing":""}`},
		{Content: verdict},
	}
	return append(out, extra...)
}

func TestVerifierConfirmsWritesAndCheckpoints(t *testing.T) {
	cfg, reg := writableEnv(t)
	mock := &llm.MockProvider{Responses: writeThenJudge(
		`{"confirmed":true,"evidence":"line 1 reads hello"}`,
		llm.ChatResponse{Content: "notes.txt now contains hello."},
	)}
	answerPlanning(mock)
	eng, err := NewEngine(cfg, mock, reg, nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := eng.Run(context.Background(), "create notes.txt containing hello")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(mock.Requests[0].Messages[1].Content, "[RUNTIME: tasks_remaining=40/40 | tokens_remaining=") || !strings.Contains(mock.Requests[0].Messages[1].Content, "/262144 | write=true]") {
		t.Fatalf("planner header missing: %s", mock.Requests[0].Messages[1].Content)
	}
	if res.Verification == nil || !res.Verification.Confirmed || res.Verification.Tool != "read_range" {
		t.Fatalf("verification = %+v", res.Verification)
	}
	if !strings.Contains(mock.Requests[6].Messages[0].Content, "You are the verifier") {
		t.Fatalf("judge prompt = %s", mock.Requests[6].Messages[0].Content)
	}
	if res.Status != "completed" {
		t.Fatalf("status = %s", res.Status)
	}
	st := checkpoint.Load(cfg.WorkspaceRoot)
	if len(st.Completed) != 2 || st.Completed[0].ID != "t1" || len(st.Pending) != 0 || st.Verification == nil || !st.Verification.Confirmed {
		t.Fatalf("state = %+v", st)
	}
	if note := eng.resumeNote("create notes.txt containing hello"); !strings.Contains(note, "Done (2)") {
		t.Fatalf("resume note = %q", note)
	}
}

func TestVerifierRejectionMarksRunUnverified(t *testing.T) {
	cfg, reg := writableEnv(t)
	mock := &llm.MockProvider{Responses: writeThenJudge(
		`{"confirmed":false,"evidence":"file does not contain the requested text"}`,
		llm.ChatResponse{Content: `{"more":false,"tasks":[]}`},
		llm.ChatResponse{Content: "notes.txt was written but not confirmed."},
	)}
	answerPlanning(mock)
	eng, err := NewEngine(cfg, mock, reg, nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := eng.Run(context.Background(), "create notes.txt containing goodbye")
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != "unverified" || res.Verification == nil || res.Verification.Confirmed {
		t.Fatalf("status = %s verification = %+v", res.Status, res.Verification)
	}
	st := checkpoint.Load(cfg.WorkspaceRoot)
	if len(st.Pending) != 1 || st.Pending[0].ID != "verify" {
		t.Fatalf("pending = %+v", st.Pending)
	}
}

func TestReadOnlyRunSkipsVerifierAndCheckpoint(t *testing.T) {
	cfg, reg := setupTestEnv(t)
	mock := &llm.MockProvider{Responses: []llm.ChatResponse{
		{Content: `{"more":false,"tasks":[{"id":"t1","goal":"Read version.txt","tools":["read_range"]}]}`},
		{ToolCalls: []llm.ToolCall{{ID: "c1", Name: "read_range", Arguments: json.RawMessage(`{"path":"version.txt"}`)}}},
		{Content: "version.txt contains v0.1.0."},
	}}
	eng, err := NewEngine(cfg, mock, reg, nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := eng.Run(context.Background(), "what version is this")
	if err != nil {
		t.Fatal(err)
	}
	if res.Verification != nil {
		t.Fatalf("read-only run was verified: %+v", res.Verification)
	}
	if st := checkpoint.Load(cfg.WorkspaceRoot); st.PromptHash != "" {
		t.Fatalf("read-only run wrote state: %+v", st)
	}
}

func TestParseVerdictNeedsEvidence(t *testing.T) {
	if ok, _ := parseVerdict(`{"confirmed":true}`); ok {
		t.Fatal("confirmed without evidence")
	}
	if ok, ev := parseVerdict(`{"confirmed":true,"evidence":"PASS"}`); !ok || ev != "PASS" {
		t.Fatal("valid verdict rejected")
	}
}
