package builtin

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/semay-cli/minig-v0/internal/safety"
)

func TestEmitEnterpriseUI(t *testing.T) {
	spec := os.Getenv("MINIG_SPEC")
	out := os.Getenv("MINIG_UI_OUT")
	if spec == "" || out == "" {
		t.Skip("set MINIG_SPEC and MINIG_UI_OUT to emit the enterprise UI")
	}
	if err := os.MkdirAll(filepath.Join(out, "spec"), 0o755); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(spec)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(out, "spec", "doc.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	ws, err := safety.NewWorkspace(out)
	if err != nil {
		t.Fatal(err)
	}
	args, err := json.Marshal(map[string]string{"spec_path": "spec/doc.json", "profile": "enterprise"})
	if err != nil {
		t.Fatal(err)
	}
	summary, err := (&generateUITool{ws: ws}).Execute(context.Background(), args)
	if err != nil {
		t.Fatal(err)
	}
	t.Log(summary)
	for _, rel := range []string{"src/App.tsx", "src/lib/api-client.ts", "src/features/services/ServicePage.tsx", ".env.example", "README.md", ".minig/ui-profile"} {
		if _, err := os.Stat(filepath.Join(out, rel)); err != nil {
			t.Fatalf("missing %s: %v", rel, err)
		}
	}
}
