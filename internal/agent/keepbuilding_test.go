package agent

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/semay-cli/minig-v0/internal/llm"
)

func TestMissingSettingsAreRead(t *testing.T) {
	keyErr := "Traceback (most recent call last):\n  File \"/p/app/config.py\", line 4, in <module>\n    DATABASE_URL = os.environ[\"DATABASE_URL\"]\n                   ~~~~~~~~~~^^^^^^^^^^^^^^^^\n  File \"<frozen os>\", line 717, in __getitem__\nKeyError: 'DATABASE_URL'\n"
	if got := missingSettings(keyErr); len(got) != 1 || got[0] != "DATABASE_URL" {
		t.Errorf("KeyError: %v", got)
	}
	pydantic := "pydantic_core._pydantic_core.ValidationError: 2 validation errors for Settings\ndatabase_url\n  Field required [type=missing, input_value={}, input_type=dict]\nsecret_key\n  Field required [type=missing, input_value={}, input_type=dict]\n"
	if got := strings.Join(missingSettings(pydantic), ","); got != "DATABASE_URL,SECRET_KEY" {
		t.Errorf("pydantic: %s", got)
	}
	// A KeyError from a dict in the code is a bug, not a setting.
	if got := missingSettings("  File \"/p/app/x.py\", line 2\n    v = table[\"k\"]\nKeyError: 'k'\n"); len(got) != 0 {
		t.Errorf("dict KeyError: %v", got)
	}
	if checkValue("DATABASE_URL") != "postgresql://load-check@127.0.0.1:9/load_check" || checkValue("JWT_EXPIRE_MINUTES") != "1" || checkValue("AUTH_SERVICE_URL") != "http://127.0.0.1:9/" {
		t.Error("check values")
	}
}

// A module that needs its settings from the environment loads; the settings
// are named for the person, and a real error still fails.
func TestModuleThatNeedsSettingsLoads(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("no python3")
	}
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, ".venv/bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(python, filepath.Join(root, ".venv/bin/python")); err != nil {
		t.Fatal(err)
	}
	write := func(rel, text string) {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(root, rel)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, rel), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("app/__init__.py", "")
	write("app/config.py", "import os\nMINIG_TEST_DATABASE_URL = os.environ[\"MINIG_TEST_DATABASE_URL\"]\nMINIG_TEST_MINUTES = int(os.environ[\"MINIG_TEST_MINUTES\"])\n")
	b := &planBuild{root: root, bp: &blueprint{}}
	if why := b.loadFailure(context.Background(), planFile{Path: "app/config.py"}); why != "" {
		t.Fatalf("a module that only needs settings is not broken: %s", why)
	}
	if got := strings.Join(b.bp.Settings, ","); got != "MINIG_TEST_DATABASE_URL,MINIG_TEST_MINUTES" {
		t.Fatalf("settings = %s", got)
	}
	if strings.Contains(readFile(t, root, "app/config.py"), "load-check") {
		t.Fatal("no stand-in value goes into the code")
	}
	write("app/broken.py", "import os\nX = os.environ[\"MINIG_TEST_X\"]\nY = 1 / 0\n")
	if why := b.loadFailure(context.Background(), planFile{Path: "app/broken.py"}); !strings.Contains(why, "ZeroDivisionError") {
		t.Fatalf("a real error still fails the file: %q", why)
	}
	finished := b.settingsNote()
	if !strings.Contains(finished, "MINIG_TEST_DATABASE_URL") {
		t.Fatalf("the answer names the settings: %q", finished)
	}
}

// A file that cannot be written does not stop the build: the other files are
// written, the failed one is tried again at the end, and only then does the
// run stop on it.
func TestFailedFileDoesNotStopTheOthers(t *testing.T) {
	noWeb(t)
	cfg, reg := writableEnv(t)
	broken := "def broken(:\n"
	p := &planner{files: map[string][]string{
		"bad.py":   {broken, broken, broken, broken, broken, broken, broken, broken},
		"first.py": {"A = 1"},
		"last.py":  {"B = 2"},
	}}
	eng, err := NewEngine(cfg, p.mock(), reg, nil)
	if err != nil {
		t.Fatal(err)
	}
	ledger, err := eng.newLedger()
	if err != nil {
		t.Fatal(err)
	}
	bp := &blueprint{Scope: scopeProject, Approved: true, Goal: "three modules", Files: []planFile{
		{Path: "first.py", Purpose: "defines A"}, {Path: "bad.py", Purpose: "defines broken()"}, {Path: "last.py", Purpose: "defines B"},
	}}
	b := &planBuild{e: eng, ledger: ledger, bp: bp, root: cfg.WorkspaceRoot, fixed: &FixedPrompt{Goal: "three modules"}, attempts: map[string]int{}, tried: map[string]bool{}}
	if err := b.buildUnits(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !fileExists(cfg.WorkspaceRoot, "last.py") || bp.Files[2].Status != "done" {
		t.Fatalf("the file after the failed one is written: %+v", bp.Files)
	}
	writes := strings.Count(strings.Join(p.calls, " "), "write bad.py")
	if writes != maxFileAttempts+retryFileAttempts || bp.Files[1].Status != statusSkipped || !strings.Contains(bp.Files[1].Skipped, "does not parse") {
		t.Fatalf("bad.py: %d writes, status %s (%s); calls %v", writes, bp.Files[1].Status, bp.Files[1].Skipped, p.calls)
	}
	if b.blocked != "" {
		t.Fatalf("a skipped file does not stop the run before its checks: %q", b.blocked)
	}
	if answer := b.finish().Answer; !strings.Contains(answer, "Skipped, so the rest could be built:\n- bad.py") || !strings.Contains(answer, "move on") {
		t.Fatalf("the answer names what was skipped:\n%s", answer)
	}
}

// A setup command that is refused or keeps failing is set aside, and the
// steps after it still run in the same run.
func TestFailedSetupCommandIsSkipped(t *testing.T) {
	noWeb(t)
	cfg, reg := writableEnv(t)
	p := &planner{files: map[string][]string{"after.py": {"A = 1"}}}
	eng, err := NewEngine(cfg, p.mock(), reg, nil)
	if err != nil {
		t.Fatal(err)
	}
	ledger, err := eng.newLedger()
	if err != nil {
		t.Fatal(err)
	}
	bp := &blueprint{Scope: scopeProject, Approved: true, Goal: "g",
		Setup: []planCommand{{Command: `.venv/bin/psql -c "CREATE DATABASE app;"`, Purpose: "make the database"}, {Command: "mkdir -p data"}},
		Files: []planFile{{Path: "after.py", Purpose: "defines A"}}}
	b := &planBuild{e: eng, ledger: ledger, bp: bp, root: cfg.WorkspaceRoot, fixed: &FixedPrompt{Goal: "g"}, attempts: map[string]int{}, tried: map[string]bool{}}
	if err := b.buildUnits(context.Background()); err != nil {
		t.Fatal(err)
	}
	if bp.Setup[0].Status != statusSkipped || !strings.Contains(bp.Setup[0].Skipped, "never changes it") {
		t.Fatalf("setup 1 = %+v", bp.Setup[0])
	}
	if bp.Setup[1].Status != "done" || bp.Files[0].Status != "done" || b.blocked != "" {
		t.Fatalf("the rest runs: %+v %+v blocked %q", bp.Setup[1], bp.Files[0], b.blocked)
	}
	if strings.Contains(strings.Join(p.calls, " "), "repair") {
		t.Fatal("a refused command is not repaired")
	}
}

func TestDatabaseIsNeverChangedBySetup(t *testing.T) {
	for cmd, refused := range map[string]bool{
		`.venv/bin/psql -c "CREATE DATABASE blue_admin_db;"`:                 true,
		`psql -U postgres -c "GRANT ALL PRIVILEGES ON DATABASE x TO y"`:      true,
		".venv/bin/alembic upgrade head":                                     true,
		".venv/bin/python manage.py migrate":                                 true,
		`.venv/bin/python -c "print('CREATE TABLE is SQL')"`:                 true,
		"python3 -m venv .venv && .venv/bin/pip install -r requirements.txt": false,
		"mkdir -p app/routes":                                                false,
		".venv/bin/python -m pytest -q":                                      false,
		".venv/bin/python -c \"import app.main\"":                            false,
	} {
		if got := changesDatabase.MatchString(cmd); got != refused {
			t.Errorf("%s: refused = %v", cmd, got)
		}
	}
	if !blockingIssue.MatchString("setup command 3 is not allowed: " + commandProblem(`.venv/bin/psql -c "CREATE USER u"`)) {
		t.Error("a plan that changes the database is not offered for confirmation")
	}
}

func TestMoveOnLeavesFailedStepsOut(t *testing.T) {
	bp := &blueprint{Files: []planFile{{Path: "a.py", Status: "done"}, {Path: "b.py", Status: "failed"}, {Path: "c.py", Status: statusSkipped, Skipped: "x"}},
		Setup: []planCommand{{Command: "psql", Status: "failed"}, {Command: "mkdir -p x"}}}
	if got := strings.Join(bp.resumeFailed(true), ","); got != "b.py,setup `psql`" || bp.Files[1].Status != statusSkipped || bp.Setup[0].Status != statusSkipped {
		t.Fatalf("move on: %s, %+v", got, bp)
	}
	if got := strings.Join(bp.resumeFailed(false), ","); got != "b.py,c.py,setup `psql`" || bp.Files[2].Status != "" || bp.Setup[0].Skipped != "" {
		t.Fatalf("continue tries them again: %s, %+v", got, bp)
	}
	for prompt, moveOn := range map[string]bool{
		"meant continue to the next step of the plan that does not involve psql commands": true,
		"you can move on to other task": true,
		"skip it":                       true,
		"continue":                      false,
		"please carry on":               false,
	} {
		if moveOnPrompt.MatchString(prompt) != moveOn || !(moveOnPrompt.MatchString(prompt) || resumeWords.MatchString(prompt)) {
			t.Errorf("%q: moveOn %v", prompt, moveOnPrompt.MatchString(prompt))
		}
	}
}

// The approved plan, not the general per-run default, bounds the build.
func TestBuildBudgetComesFromThePlan(t *testing.T) {
	cfg, reg := writableEnv(t)
	eng, err := NewEngine(cfg, &llm.MockProvider{}, reg, nil)
	if err != nil {
		t.Fatal(err)
	}
	ledger, err := eng.newLedger()
	if err != nil {
		t.Fatal(err)
	}
	bp := &blueprint{Files: make([]planFile, 16), Setup: make([]planCommand, 3), Checks: make([]planCheck, 2)}
	ledger.AtLeast(bp.buildSteps(), 1)
	if ledger.MaxMicroTasks() < 16*(maxFileAttempts+retryFileAttempts) || ledger.MaxMicroTasks() <= cfg.MaxMicroTasks {
		t.Fatalf("limit %d", ledger.MaxMicroTasks())
	}
}

func readFile(t *testing.T, root, rel string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, rel))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// The person's words after a stopped build go back to that build, with the
// failed step left out, instead of becoming a new task.
func TestMoveOnWordsResumeThePlan(t *testing.T) {
	cfg, reg := writableEnv(t)
	root := cfg.WorkspaceRoot
	seedHistory(t, root, taskHistory{Active: "task-1", Tasks: []TaskRecord{
		{ID: "task-1", Request: "build the backend", Status: "incomplete", Open: []string{"setup failed"}, Steps: []StepRecord{{ID: "setup3", Status: "failed"}}},
	}})
	bp := &blueprint{TaskID: "task-1", Scope: scopeProject, Approved: true, Goal: "backend", Files: []planFile{{Path: "a.py"}}}
	if err := bp.save(root); err != nil {
		t.Fatal(err)
	}
	eng, err := NewEngine(cfg, &llm.MockProvider{}, reg, nil)
	if err != nil {
		t.Fatal(err)
	}
	ledger, err := eng.newLedger()
	if err != nil {
		t.Fatal(err)
	}
	for prompt, moveOn := range map[string]bool{
		"meant continue to the next step of the plan that does not involve psql commands": true,
		"you can move on to other task": true,
		"continue":                      false,
	} {
		r := eng.routeSession(context.Background(), ledger, eng.history(), prompt)
		if r.kind != "continue" || r.resume == nil || r.resume.ID != "task-1" || r.moveOn != moveOn {
			t.Errorf("%q: %+v", prompt, r)
		}
	}
}

// A Swagger UI page is followed to the spec it loads.
func TestDocsPageLeadsToItsSpec(t *testing.T) {
	page := `<!DOCTYPE html><html><head><title>Swagger UI</title></head><body><div id="swagger-ui"></div><script>
      window.ui = SwaggerUIBundle({
        url: "/api/docs/doc.json",
        dom_id: "#swagger-ui",
        validatorUrl: null,
      });</script></body></html>`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/docs/index.html":
			_, _ = w.Write([]byte(page))
		case "/api/docs/doc.json":
			_, _ = w.Write([]byte(fixtureSwagger))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	if got := specLinks(srv.URL+"/api/docs/index.html", page); len(got) != 1 || got[0] != srv.URL+"/api/docs/doc.json" {
		t.Fatalf("links = %v", got)
	}
	cfg, _ := writableEnv(t)
	e := &Engine{cfg: cfg}
	rest, ctx := e.liftSpec(context.Background(), srv.URL+"/api/docs/index.html\nbuild a backend for the spec above")
	if sum := apiSpecFrom(ctx); !strings.Contains(sum, "read from "+srv.URL+"/api/docs/doc.json") || !strings.Contains(sum, "GET /items") {
		t.Fatalf("summary = %q", sum)
	}
	if !strings.Contains(rest, "the new service runs on a free port") {
		t.Fatalf("rest = %q", rest)
	}

	// A plan that runs on the busy port of that program is not approved.
	bp := goodPlan()
	bp.Facts = "Machine facts:\n- port 7500 is IN USE by another program, which must not be stopped\n"
	bp.Run.URL = "http://localhost:7500/blue_admin/docs/index.html"
	if issues := bp.validate(t.TempDir()); !strings.Contains(strings.Join(issues, "\n"), "run.url uses port 7500, where another program already runs") {
		t.Fatalf("issues = %v", issues)
	}
}
