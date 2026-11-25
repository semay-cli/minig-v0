package command

import (
	"strings"
	"testing"

	"github.com/semay-cli/minig-v0/internal/checkpoint"
)

func TestStateCommands(t *testing.T) {
	root := t.TempDir()
	env := Env{Workspace: root}
	if out := Execute("/plan", env); !strings.Contains(out, "No saved run") {
		t.Fatalf("empty plan: %s", out)
	}
	st := checkpoint.State{
		PromptHash:   checkpoint.Hash("add a health handler"),
		Goal:         "add a health handler",
		Completed:    []checkpoint.Milestone{{ID: "t1", Goal: "Read main.go", Tool: "read_range"}},
		Pending:      []checkpoint.Milestone{{ID: "t2", Goal: "Edit handler.go", Tool: "edit_file"}},
		Verification: &checkpoint.Verification{Confirmed: false, Check: "go test ./...", Evidence: "FAIL TestHealth"},
	}
	if err := checkpoint.Save(root, st); err != nil {
		t.Fatal(err)
	}
	plan := Execute("/plan", env)
	if !strings.Contains(plan, "[x] Read main.go (read_range)") || !strings.Contains(plan, "[ ] Edit handler.go") {
		t.Fatalf("plan: %s", plan)
	}
	verify := Execute("/verify", env)
	if !strings.Contains(verify, "NOT confirmed") || !strings.Contains(verify, "FAIL TestHealth") {
		t.Fatalf("verify: %s", verify)
	}
	resume := Execute("/resume", env)
	if !strings.Contains(resume, "Edit handler.go") || !strings.Contains(resume, `minig --write "add a health handler"`) {
		t.Fatalf("resume: %s", resume)
	}
}
