package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCoverServicesPlacesAssociationsWithParent(t *testing.T) {
	r := &authorRun{spec: &apiSpec{Services: []apiService{
		{Tag: "Apps", Kind: "resource"},
		{Tag: "AppClients", Kind: "relation", Parent: "Apps"},
		{Tag: "JwtSalts", Kind: "resource"},
	}}}
	ms := []milestone{
		{Title: "Setup"},
		{Title: "Apps", Services: []string{"Apps"}},
		{Title: "Docs"},
	}
	out := r.coverServices(ms, []string{"AppClients", "JwtSalts"})
	if len(out) != 4 {
		t.Fatalf("milestones = %+v", out)
	}
	if got := out[1].Services; len(got) != 2 || got[1] != "AppClients" {
		t.Fatalf("association not placed with parent: %v", got)
	}
	if out[2].Services[0] != "JwtSalts" || out[3].Title != "Docs" || out[3].ID != "m4" {
		t.Fatalf("orphan placement = %+v", out)
	}
}

func TestParseStepsRejectsEscapingPaths(t *testing.T) {
	steps, _, ok := parseSteps(`{"steps":[{"type":"file","path":"../x.ts","purpose":"p"},{"type":"file","path":"./src/a.ts","purpose":"p","deps":["src/b.ts"]},{"type":"command","command":"npm i x"}]}`, "m1")
	if !ok || len(steps) != 2 || steps[0].Path != "src/a.ts" || steps[1].Command != "npm i x" || steps[0].ID != "m1.s1" {
		t.Fatalf("steps = %+v", steps)
	}
}

func TestLockWorkspaceRefusesLiveHolder(t *testing.T) {
	root := t.TempDir()
	unlock, err := lockWorkspace(root)
	if err != nil {
		t.Fatal(err)
	}
	// Same process may re-enter; a live foreign pid may not.
	if err := os.WriteFile(filepath.Join(root, ".minig", "build.lock"), []byte("1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := lockWorkspace(root); err == nil || !strings.Contains(err.Error(), "pid 1") {
		t.Fatalf("lock held by pid 1 was ignored: %v", err)
	}
	unlock()
}

func TestExtractJSONClosesMissingBrackets(t *testing.T) {
	got, ok := extractJSONObject(`{"notes":"x","milestones":[{"title":"a \"q\" ]","goal":"g"}]`)
	if !ok || got != `{"notes":"x","milestones":[{"title":"a \"q\" ]","goal":"g"}]}` {
		t.Fatalf("got %q %v", got, ok)
	}
	if _, ok := extractJSONObject(`{"a":[1,2]]`); ok {
		t.Fatal("mismatched brackets accepted")
	}
	if _, ok := extractJSONObject(`{"a":"unterminated`); ok {
		t.Fatal("unterminated string accepted")
	}
}

func TestShellWritesFile(t *testing.T) {
	for cmd, want := range map[string]string{
		`echo "@import 'tailwindcss';" > src/index.css`: "src/index.css",
		`echo "x" >> src/vite.config.ts && echo y`:      "src/vite.config.ts",
		`cat <<EOF | tee src/a.tsx`:                     "src/a.tsx",
		`sed -i 's/a/b/' vite.config.ts`:                "vite.config.ts",
		`npm install axios`:                             "",
		`npm run build > /dev/null 2>&1`:                "",
	} {
		got, ok := shellWritesFile(cmd)
		if (want == "") == ok || got != want {
			t.Errorf("%q: got %q %v, want %q", cmd, got, ok, want)
		}
	}
	if !isScaffold("npm create vite@latest .scaffold -- --template react-ts") || isScaffold("npm install vite") {
		t.Fatal("scaffold detection")
	}
}

func TestNormalizeStepTranslatesShadcnCLI(t *testing.T) {
	st, keep := normalizeStep(agentStep{Type: "command", Command: "npx shadcn@latest add dropdown-menu"})
	if !keep || st.Type != "file" || st.Path != "src/components/ui/dropdown-menu.tsx" {
		t.Fatalf("add: %+v %v", st, keep)
	}
	for _, cmd := range []string{"npx shadcn@latest init -y", "npm install shadcn/ui"} {
		if _, keep := normalizeStep(agentStep{Type: "command", Command: cmd}); keep {
			t.Fatalf("%q kept", cmd)
		}
	}
	if st, keep := normalizeStep(agentStep{Type: "command", Command: "npm install axios"}); !keep || st.Command != "npm install axios" {
		t.Fatal("ordinary install changed")
	}
}

func TestResolveLocalModuleAndImportedNames(t *testing.T) {
	if p, ok := resolveLocalModule("src/components/ui/badge.tsx", "../../lib/utils"); !ok || p != "src/lib/utils" {
		t.Fatalf("relative: %q %v", p, ok)
	}
	if p, ok := resolveLocalModule("src/a.tsx", "@/lib/utils"); !ok || p != "src/lib/utils" {
		t.Fatalf("alias: %q %v", p, ok)
	}
	if _, ok := resolveLocalModule("src/a.tsx", "react"); ok {
		t.Fatal("package treated as local")
	}
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "src", "ui"), 0o755); err != nil {
		t.Fatal(err)
	}
	src := "import { cn, type Foo as F } from \"../lib/utils\"\nimport x from \"react\"\n"
	if err := os.WriteFile(filepath.Join(root, "src", "ui", "b.tsx"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := importedNames(root, "src/ui/b.tsx", "../lib/utils"); len(got) != 2 || got[0] != "cn" || got[1] != "Foo" {
		t.Fatalf("names = %v", got)
	}
	if got := unknownNames([]string{"line 1 col 2 TS2304: Cannot find name 'cn'."}); len(got) != 1 || got[0] != "cn" {
		t.Fatalf("unknown = %v", got)
	}
}

func TestAnnotateErrorsShowsSourceLine(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "src", "a.tsx"), []byte("one\ntwo bad\nthree\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got := annotateErrors(root, "src/a.tsx", []string{"line 2 col 5 TS2322: wrong"})
	if len(got) != 1 || !strings.Contains(got[0], ">> 2| two bad") || !strings.Contains(got[0], "   1| one") {
		t.Fatalf("got %q", got)
	}
}

func TestPlaceModuleUsesExistingFolder(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "src", "components", "ui"), 0o755); err != nil {
		t.Fatal(err)
	}
	r := &authorRun{root: root}
	if got := r.placeModule("src/features/components/ui/page-header"); got != "src/components/ui/page-header" {
		t.Fatalf("got %q", got)
	}
	if got := r.placeModule("src/components/ui/x"); got != "src/components/ui/x" {
		t.Fatalf("existing dir moved: %q", got)
	}
}

func TestSyntaxErrorFiles(t *testing.T) {
	out := "src/a.tsx(98,5): error TS1005: '}' expected.\nsrc/b.ts(1,1): error TS2322: x\n"
	if got := syntaxErrorFiles(out); len(got) != 1 || got[0] != "src/a.tsx" {
		t.Fatalf("got %v", got)
	}
}

func TestFitMessage(t *testing.T) {
	long := strings.Repeat("a", 50000) + "END"
	got := fitMessage(long)
	if len(got) > maxMessageBytes+100 || !strings.HasSuffix(got, "END") || !strings.Contains(got, "trimmed") {
		t.Fatalf("len=%d", len(got))
	}
	if fitMessage("short") != "short" {
		t.Fatal("short changed")
	}
}

func TestErrorHintAndCounts(t *testing.T) {
	if h := errorHint("line 8 col 5 TS2322: Type 'Promise<X>' is not assignable to type 'MutationFunction<unknown, void>'."); !strings.Contains(h, "mutationFn") {
		t.Fatalf("hint = %q", h)
	}
	if errorHint("line 1 col 1 TS9999: other") != "" {
		t.Fatal("unexpected hint")
	}
	out := "src/a.ts(1,1): error TS2322: x\nsrc/a.ts(2,1): error TS2322: y\nsrc/b.ts(1,1): error TS2322: z\n"
	c := countErrorsByFile(out)
	if c["src/a.ts"] != 2 || c["src/b.ts"] != 1 {
		t.Fatalf("counts = %v", c)
	}
}
