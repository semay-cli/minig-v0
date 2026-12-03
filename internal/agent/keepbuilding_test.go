package agent

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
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
	if writes != maxFileAttempts+retryFileAttempts || bp.Files[1].Status != "failed" {
		t.Fatalf("bad.py: %d writes, status %s; calls %v", writes, bp.Files[1].Status, p.calls)
	}
	if !strings.HasPrefix(b.blocked, "bad.py could not be written: ") {
		t.Fatalf("blocked = %q", b.blocked)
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
