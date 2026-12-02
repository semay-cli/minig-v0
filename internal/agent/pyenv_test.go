package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func setupCommands(bp *blueprint) string {
	var out []string
	for _, c := range bp.Setup {
		out = append(out, c.Command)
	}
	return strings.Join(out, " | ")
}

func TestPythonProjectGetsItsOwnEnvironment(t *testing.T) {
	root := t.TempDir()

	// A plan that forgot the environment and calls programs by name.
	bp := goodPlan()
	bp.Setup = nil
	bp.Run.Command = "uvicorn app.main:app --port 7500"
	bp.Checks[1].Target = "python --version"
	added := bp.pythonEnv(root)
	if got := setupCommands(bp); got != "python3 -m venv .venv | .venv/bin/pip install -r requirements.txt" {
		t.Fatalf("setup = %s", got)
	}
	if len(added) != 2 || bp.Run.Command != ".venv/bin/uvicorn app.main:app --port 7500" || bp.Checks[1].Target != ".venv/bin/python --version" {
		t.Fatalf("added %v, run %q, check %q", added, bp.Run.Command, bp.Checks[1].Target)
	}
	if issues := bp.validate(root); len(issues) != 0 {
		t.Fatalf("the completed plan is accepted: %v", issues)
	}
	if again := bp.pythonEnv(root); len(again) != 0 {
		t.Fatalf("a second pass adds nothing: %v", again)
	}

	// A sound plan is left as it is.
	bp = goodPlan()
	if added := bp.pythonEnv(root); len(added) != 0 || setupCommands(bp) != "python3 -m venv .venv | .venv/bin/pip install -r requirements.txt" {
		t.Fatalf("added %v to a sound plan: %s", added, setupCommands(bp))
	}

	// Packages without a dependency file get requirements.txt.
	bp = goodPlan()
	bp.Files = bp.Files[:3]
	bp.Setup = []planCommand{{Command: "python3 -m venv .venv && pip install -r requirements.txt"}}
	bp.pythonEnv(root)
	if got := setupCommands(bp); got != "python3 -m venv .venv && .venv/bin/pip install -r requirements.txt" {
		t.Fatalf("setup = %s", got)
	}
	if last := bp.Files[len(bp.Files)-1]; last.Path != "requirements.txt" {
		t.Fatalf("files = %+v", bp.Files)
	}

	// An install of planned packages by name is the install from the file;
	// a package the plan does not list stays a problem.
	bp = goodPlan()
	bp.Setup = []planCommand{{Command: "python3 -m venv .venv && .venv/bin/pip install fastapi uvicorn[standard]"}}
	bp.pythonEnv(root)
	if got := setupCommands(bp); got != "python3 -m venv .venv | .venv/bin/pip install -r requirements.txt" {
		t.Fatalf("setup = %s", got)
	}
	bp = goodPlan()
	bp.Setup = []planCommand{{Command: "python3 -m venv .venv"}, {Command: "pip install made-up"}}
	bp.pythonEnv(root)
	if got := setupCommands(bp); !strings.Contains(got, ".venv/bin/pip install made-up") {
		t.Fatalf("setup = %s", got)
	}

	// An environment on disk is used, not made again.
	if err := os.MkdirAll(filepath.Join(root, ".venv/bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".venv/bin/python"), nil, 0o755); err != nil {
		t.Fatal(err)
	}
	bp = goodPlan()
	bp.Setup = []planCommand{{Command: "mkdir -p app/static"}}
	bp.pythonEnv(root)
	if got := setupCommands(bp); got != ".venv/bin/pip install -r requirements.txt | mkdir -p app/static" {
		t.Fatalf("setup = %s", got)
	}

	// A command that changes folder keeps its programs; other projects
	// are not touched.
	if got := inVenv(".venv", "cd app && python x.py"); got != "cd app && python x.py" {
		t.Errorf("cd command = %q", got)
	}
	if got := inVenv(".venv", "PORT=1 python -m app && pytest -q"); got != "PORT=1 .venv/bin/python -m app && .venv/bin/pytest -q" {
		t.Errorf("rewrite = %q", got)
	}
	node := &blueprint{Scope: scopeProject, Files: []planFile{{Path: "index.js"}}, Run: planRun{Command: "node index.js"}}
	if added := node.pythonEnv(root); len(added) != 0 || len(node.Setup) != 0 {
		t.Errorf("a Node project got %v", added)
	}
}

func TestChangedDependencyFileIsInstalledAgain(t *testing.T) {
	bp := &blueprint{Setup: []planCommand{
		{Command: "python3 -m venv .venv"},
		{Command: ".venv/bin/pip install -r requirements.txt"},
		{Command: "npm install"},
	}}
	if got := strings.Join(bp.reinstalls([]string{"requirements.txt"}, nil), " | "); got != ".venv/bin/pip install -r requirements.txt" {
		t.Errorf("requirements.txt: %s", got)
	}
	if got := bp.reinstalls([]string{"requirements.txt"}, []string{".venv/bin/pip install -r requirements.txt"}); len(got) != 0 {
		t.Errorf("an install the repair already runs is not repeated: %v", got)
	}
	if got := strings.Join(bp.reinstalls([]string{"package.json"}, nil), " | "); got != "npm install" {
		t.Errorf("package.json: %s", got)
	}
	if got := bp.reinstalls(nil, nil); len(got) != 0 {
		t.Errorf("nothing changed: %v", got)
	}
}

func TestOutputCheckRunsTheProgram(t *testing.T) {
	bp := &blueprint{Run: planRun{Command: ".venv/bin/python today.py"}}
	checks := []planCheck{{Type: "command", Target: "stdout", Expect: textList{"Date"}}, {Type: "command", Target: ".venv/bin/python -c 'import rich'"}}
	bp.outputChecks(checks)
	if checks[0].Target != ".venv/bin/python today.py" || checks[1].Target != ".venv/bin/python -c 'import rich'" {
		t.Fatalf("checks = %+v", checks)
	}
	bp.Files = []planFile{{Path: "today.py"}}
	checks = []planCheck{{Type: "command", Target: "today.py"}, {Type: "command", Target: "./today.py"}}
	bp.outputChecks(checks)
	if checks[0].Target != bp.Run.Command || checks[1].Target != bp.Run.Command {
		t.Fatalf("a script named alone runs the program: %+v", checks)
	}
	reqs := []requirement{{ID: "R1"}, {ID: "R2"}, {ID: "R3"}}
	found := parseChecks(`{"R1":{"type":"command","target":"x","expect":["Date"]},"R2":{"type":"command","target":"x","expect":["Day"]},"R3":{"type":"command","target":"x","expect":["Day"]}}`, reqs)
	if len(found) != 2 || len(found[1].Requirements) != 2 {
		t.Fatalf("checks with different text stay apart: %+v", found)
	}
	server := &blueprint{Run: planRun{Command: "x", URL: "http://127.0.0.1:8000/"}}
	checks = []planCheck{{Type: "command", Target: "stdout"}}
	server.outputChecks(checks)
	if checks[0].Target != "stdout" {
		t.Fatal("a server's output is not a check")
	}
}

func TestPackagesTheUserNamedArePlanned(t *testing.T) {
	for request, want := range map[string]string{
		"Create a tool that prints today's date in a table using the rich library.": "rich",
		"Use the requests package and the standard library json module":             "requests",
		"Build it with the FastAPI framework and a Python library of your choice":   "fastapi",
		"A web framework with no external package":                                  "",
		"read it with the csv module and the sqlite3 library":                       "",
	} {
		if got := strings.Join(requestedPackages(request), ","); got != want {
			t.Errorf("%q: got %q, want %q", request, got, want)
		}
	}
	bp := goodPlan()
	bp.Request = "Print the date with the rich library."
	bp.Dependencies = textList{"fastapi: web", "uvicorn: server"}
	bp.pythonEnv(t.TempDir())
	if !contains(bp.Dependencies, "rich: named in the request") {
		t.Fatalf("dependencies = %v", bp.Dependencies)
	}
	if again := bp.pythonEnv(t.TempDir()); len(again) != 0 {
		t.Fatalf("added twice: %v", again)
	}
}
