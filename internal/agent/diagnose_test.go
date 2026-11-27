package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/semay-cli/minig-v0/internal/config"
	"github.com/semay-cli/minig-v0/internal/llm"
	"github.com/semay-cli/minig-v0/internal/safety"
	"github.com/semay-cli/minig-v0/internal/tool"
	"github.com/semay-cli/minig-v0/internal/tool/builtin"
)

// A pass that ends the way the previous one did is diagnosed, and the
// model's fix runs before the next pass; a first failure is only recorded.
func TestRepeatedStopIsDiagnosedAndFixed(t *testing.T) {
	root := t.TempDir()
	cfg := config.Default()
	cfg.WorkspaceRoot = root
	cfg.AllowWrite = true
	cfg.TotalRunTokens = 200000
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	ws, _ := safety.NewWorkspace(root)
	reg, _ := tool.NewRegistry(cfg.MaxToolOutputBytes, cfg.ToolTimeout)
	if err := builtin.RegisterAll(reg, ws, true); err != nil {
		t.Fatal(err)
	}
	mock := &llm.MockProvider{Responses: []llm.ChatResponse{
		{Content: `{"cause":"the preview port is taken by an old server","fix":{"type":"command","command":"mkdir fixed"}}`},
	}}
	e, err := NewEngine(cfg, mock, reg, nil)
	if err != nil {
		t.Fatal(err)
	}
	ledger, _ := e.newLedger()
	r := &authorRun{e: e, ledger: ledger, root: root, goal: "g", plan: &agentPlan{Milestones: []milestone{{ID: "m1"}}}}
	ctx := context.Background()

	r.noteStop(ctx, false, "Start vite preview failed")
	if len(mock.Requests) != 0 {
		t.Fatal("a first failure must not be diagnosed")
	}
	r.noteStop(ctx, false, "Start vite preview failed")
	if _, err := os.Stat(filepath.Join(root, "fixed")); err != nil {
		t.Fatalf("the diagnosed fix did not run: %v", err)
	}
	if len(r.plan.Tried) != 1 || !strings.Contains(r.plan.Tried[0], "mkdir fixed") {
		t.Fatalf("the fix must be remembered so it is not repeated: %v", r.plan.Tried)
	}
	r.noteStop(ctx, true, "")
	if r.plan.LastStop != "" || r.plan.Tried != nil {
		t.Fatal("success clears the failure record")
	}
}
