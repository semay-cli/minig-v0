package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/semay-cli/minig-v0/internal/llm"
)

func TestOnlyAcceptableProblemsAreLeftToThePerson(t *testing.T) {
	bp := goodPlan()
	if !confirmable(bp, []string{"29 files is more than one run can build (28 at most); keep the files the request needs", "no check proves requirement R2"}) {
		t.Error("size and missing checks may be accepted")
	}
	for _, issue := range []string{
		"setup command 1 is not allowed: it writes, copies, or downloads files; plan each file in files so its content is checked: cat > swagger.json << 'END'",
		"setup command 2 installs packages system-wide; create a virtual environment and use its pip: pip install x",
		`setup command 1 installs "left-pad" by name; list packages in dependencies`,
		`file path "../x.py" is not a source file inside the project`,
	} {
		if confirmable(bp, []string{"29 files is more than one run can build", issue}) {
			t.Errorf("never left to a confirmation: %s", issue)
		}
	}
	if confirmable(nil, nil) || confirmable(&blueprint{Scope: scopeProject}, nil) {
		t.Error("no plan, nothing to confirm")
	}
}

func TestConfirmationWords(t *testing.T) {
	for _, yes := range []string{"yes", "Yes, build it", "ok go ahead", "approve", "build it please", "y", "looks good, proceed", "go"} {
		if !confirms(yes) {
			t.Errorf("%q accepts the plan", yes)
		}
	}
	for _, no := range []string{"no", "yes but use postgres 16", "build a todo app", "use fewer files", "okay so what is wrong"} {
		if confirms(no) {
			t.Errorf("%q does not accept the plan as it is", no)
		}
	}
}

func TestConfirmedPlanIsApprovedAndResumed(t *testing.T) {
	cfg, reg := setupTestEnv(t)
	cfg.AllowWrite = true
	root := cfg.WorkspaceRoot
	seedHistory(t, root, taskHistory{Active: "task-1", Tasks: []TaskRecord{{
		ID: "task-1", Request: "build the service", Status: "incomplete", Open: []string{"your confirmation of the plan"},
	}}})
	eng, err := NewEngine(cfg, &llm.MockProvider{}, reg, nil)
	if err != nil {
		t.Fatal(err)
	}
	bp := goodPlan()
	bp.TaskID, bp.Rounds = "task-1", 13
	answer := eng.askToConfirm(bp, []string{"29 files is more than one run can build (28 at most)"})
	for _, want := range []string{"Nothing is written yet", "main.py", "29 files is more than one run can build", `Reply "yes" to build this plan as it is`} {
		if !strings.Contains(answer, want) {
			t.Errorf("the question lacks %q:\n%s", want, answer)
		}
	}
	if doc, _ := os.ReadFile(filepath.Join(root, ".minig", planDocName)); !strings.Contains(string(doc), "waiting for your confirmation") {
		t.Error("PLAN.md says it waits for confirmation")
	}
	if _, ok := loadBlueprint(root, "task-1"); ok {
		t.Fatal("a waiting plan is not approved")
	}

	h := eng.history()
	if rec := eng.confirmedPlan(h, "", "use fewer files"); rec != nil {
		t.Fatal("a change is not a confirmation")
	}
	rec := eng.confirmedPlan(h, "", "yes, build it")
	if rec == nil || rec.ID != "task-1" {
		t.Fatalf("rec = %+v", rec)
	}
	if plan, ok := loadBlueprint(root, "task-1"); !ok || plan.Pending {
		t.Fatal("the confirmed plan is approved, so the continue route builds it")
	}
	if eng.confirmedPlan(h, "", "yes") != nil {
		t.Fatal("an approved plan waits for nothing")
	}
}

func TestCarriedOverRequestGetsItsSpecBack(t *testing.T) {
	cfg, _ := writableEnv(t)
	e := &Engine{cfg: cfg}
	rest, ctx := e.liftSpec(context.Background(), fixtureSwagger+"\nbuild it")
	if apiSpecFrom(ctx) == "" {
		t.Fatal("the spec is found")
	}
	merged := rest + "\n\nAdded by the user afterwards: only the Items endpoints"
	again, ctx := e.liftSpec(context.Background(), merged)
	if again != merged || !strings.Contains(apiSpecFrom(ctx), "GET /items") {
		t.Fatalf("the saved spec comes back: %q", again)
	}
}
