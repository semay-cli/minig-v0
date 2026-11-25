package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/semay-cli/minig-v0/internal/tool/builtin"
)

func TestChecklistAmendsWithPromptAndResumes(t *testing.T) {
	root := t.TempDir()
	ctx := context.Background()
	simple := "Build a responsive page with Vite and Tailwind"
	writeChecklist(root, ctx, simple)
	text := readChecklist(root)
	if !strings.Contains(text, "continuation: new") || !strings.Contains(text, "Download doc.json") {
		t.Fatalf("simple checklist: %s", text)
	}
	if strings.Contains(text, "Authentication") || strings.Contains(text, "Dashboard") {
		t.Fatalf("simple prompt grew a complex plan: %s", text)
	}
	if promptProfile(simple) != "base" {
		t.Fatal("simple prompt should stay on the base profile")
	}

	if err := os.MkdirAll(filepath.Join(root, "spec"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "spec", "doc.json"), []byte(`{"paths":{}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	writeChecklist(root, ctx, simple)
	text = readChecklist(root)
	if !strings.Contains(text, "continuation: resumed") || !strings.Contains(text, "[x] Download doc.json") {
		t.Fatalf("completed spec was not kept: %s", text)
	}

	complex := "Build a Vite Tailwind shadcn React Query app with React Router, Zod, Axios, React Hook Form, Recharts, authentication, a dashboard, dark mode, CRUD for every service, an environment example, and a README"
	if promptProfile(complex) != "enterprise" {
		t.Fatal("complex prompt should select the enterprise profile")
	}
	writeChecklist(root, ctx, complex)
	text = readChecklist(root)
	for _, want := range []string{
		"continuation: amended",
		"[x] Download doc.json",
		"Authentication from the documented login API",
		"Dashboard from documented API data",
		"Application shell, routing, and theme",
		"README with run instructions",
		"Environment example",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("amended checklist missing %q\n%s", want, text)
		}
	}
}

func TestVerificationResumesWhenSourcesMatch(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "src")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	app := filepath.Join(src, "App.tsx")
	if err := os.WriteFile(app, []byte("export function App() { return null }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx := builtin.WithScratchpadSession(context.Background(), "resume-saved")
	t.Cleanup(func() { builtin.CleanupVerify("resume-saved") })
	builtin.MarkVerified(ctx, "tsc")
	builtin.MarkVerified(ctx, "build")
	writeChecklist(root, ctx, "Build a Vite Tailwind page")

	next := builtin.WithScratchpadSession(context.Background(), "resume-next")
	t.Cleanup(func() { builtin.CleanupVerify("resume-next") })
	restoreVerification(root, next)
	if !builtin.HasVerified(next, "tsc") || !builtin.HasVerified(next, "build") {
		t.Fatal("verification was not restored for unchanged sources")
	}

	if err := os.WriteFile(app, []byte("export function App() { return null }\n\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	changed := builtin.WithScratchpadSession(context.Background(), "resume-changed")
	t.Cleanup(func() { builtin.CleanupVerify("resume-changed") })
	restoreVerification(root, changed)
	if builtin.HasVerified(changed, "tsc") || builtin.HasVerified(changed, "build") {
		t.Fatal("stale verification was restored after the source changed")
	}
}
