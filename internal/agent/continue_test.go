package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/semay-cli/minig-v0/internal/checkpoint"
)

func seventeen() []milestone {
	ms := make([]milestone, 17)
	for i := range ms {
		ms[i] = milestone{ID: fmt.Sprintf("m%d", i+1)}
	}
	return ms
}

func TestParseFocus(t *testing.T) {
	ms := seventeen()
	cases := map[string][]string{
		"run the last milestone 17 standalone":              {"m17"},
		"Read the Todo.md and rerun the last 17 miltestone": nil, // all 17
		"rerun milestones 3-5":                              {"m3", "m4", "m5"},
		"continue m12":                                      {"m12"},
		"finish the last milestone":                         {"m17"},
		"rerun the last 2 milestones":                       {"m16", "m17"},
		"continue where we left off":                        nil,
		"milestone 40":                                      nil, // out of range
		"run the last mile stone again and auto fix errors": {"m17"},
	}
	for prompt, want := range cases {
		if got := parseFocus(prompt, ms); !reflect.DeepEqual(got, want) {
			t.Errorf("%q: got %v want %v", prompt, got, want)
		}
	}
}

func writePlan(t *testing.T, dir string, p agentPlan) {
	t.Helper()
	if err := saveAgentPlan(dir, &p); err != nil {
		t.Fatal(err)
	}
}

func TestContinuationUsesStoredGoal(t *testing.T) {
	root := t.TempDir()
	goal := "Build a vite tailwind app from http://localhost:7500/docs/doc.json"
	ms := seventeen()
	writePlan(t, root, agentPlan{GoalHash: checkpoint.Hash(goal), Milestones: ms})
	// Older plans have no goal; the checkpoint supplies it when hashes agree.
	if err := checkpoint.Save(root, checkpoint.State{Goal: goal, PromptHash: checkpoint.Hash(goal)}); err != nil {
		t.Fatal(err)
	}
	e := &Engine{}
	e.cfg.WorkspaceRoot = root
	e.cfg.AllowWrite = true
	e.cfg.WorkspaceMode = "local"
	got, focus, ok := e.continuation(context.Background(), nil, "run the last milestone 17 standalone")
	if !ok || got != goal || !reflect.DeepEqual(focus, []string{"m17"}) {
		t.Fatalf("got %q %v %v", got, focus, ok)
	}
	if _, _, ok := e.continuation(context.Background(), nil, "explain how the api client works"); ok {
		t.Fatal("an unrelated question must not resume the build")
	}
}

func TestResolveWorkspace(t *testing.T) {
	parent := t.TempDir()
	proj := filepath.Join(parent, "pg-v0")
	other := filepath.Join(parent, "notes")
	for _, d := range []string{filepath.Join(proj, "src"), other, filepath.Join(proj, "node_modules", "x")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writePlan(t, proj, agentPlan{GoalHash: "x", Milestones: []milestone{{ID: "m1"}}})

	if got := ResolveWorkspace(parent, "rerun milestone 17"); got != proj {
		t.Errorf("subfolder plan: got %s", got)
	}
	if got := ResolveWorkspace(filepath.Join(proj, "src"), "continue"); got != proj {
		t.Errorf("parent plan: got %s", got)
	}
	if got := ResolveWorkspace(parent, "look at "+other+" please"); got != other {
		t.Errorf("explicit path: got %s", got)
	}
	if got := ResolveWorkspace(parent, "build a vite tailwind app from http://x/doc.json"); got != parent {
		t.Errorf("new build stays in the client folder: got %s", got)
	}
}

func TestIsCheckCommand(t *testing.T) {
	for cmd, want := range map[string]bool{
		"npx tsc -p tsconfig.app.json --noEmit": true,
		"npm run lint && npm run build":         true,
		"npm run build":                         true,
		"npm install axios":                     false,
		"npm run build && npm install x":        false,
		"npx shadcn add button":                 false,
	} {
		if got := isCheckCommand(cmd); got != want {
			t.Errorf("%q: got %v", cmd, got)
		}
	}
}

func TestOutcomeCheckOnlyForActionWithoutWork(t *testing.T) {
	listing := []TaskResult{{ToolTrace: []ToolTraceItem{{Tool: "list_dir"}}}}
	if !needsOutcomeCheck("run the last mile stone again and auto fix errors", listing) {
		t.Fatal("an action request answered by a listing must be checked")
	}
	if needsOutcomeCheck("what is in this folder", listing) {
		t.Fatal("a question needs no outcome check")
	}
	ran := []TaskResult{{ToolTrace: []ToolTraceItem{{Tool: "workspace_terminal"}}}}
	if needsOutcomeCheck("fix the errors", ran) {
		t.Fatal("work was done; the verifier covers it")
	}
}
