package builtin

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAbsorbOutputPagesLargeText(t *testing.T) {
	ctx := WithScratchpadSession(context.Background(), "absorb-test")
	defer CleanupDocs("absorb-test")
	if _, ok := AbsorbOutput(ctx, "mcp__x__y", "small"); ok {
		t.Fatal("small output was paged")
	}
	big := strings.Repeat("log line with some detail\n", 1000)
	manifest, ok := AbsorbOutput(ctx, "mcp__x__y", big)
	if !ok || !strings.Contains(manifest, "(text,") || !strings.Contains(manifest, "json_doc") {
		t.Fatalf("manifest = %q", manifest)
	}
	id, ok := TakePendingDoc(ctx)
	if !ok || DocPageCount(ctx, id) < 4 {
		t.Fatalf("pages = %d", DocPageCount(ctx, id))
	}
	if page := DocPage(ctx, id, 1); len(page) > PageThreshold || !strings.HasPrefix(page, "log line") {
		t.Fatalf("page 1 = %d bytes", len(page))
	}
}

func TestPersistAPIDocWritesInventory(t *testing.T) {
	ctx := WithScratchpadSession(context.Background(), "persist-test")
	defer CleanupDocs("persist-test")
	ops := []string{}
	for i := 0; i < 80; i++ {
		ops = append(ops, `"/items`+fmt.Sprint(i)+`":{"get":{"tags":["Items"],"summary":"List items with a long enough summary to fill pages quickly and more"}}`)
	}
	raw := `{"swagger":"2.0","basePath":"/api","paths":{` + strings.Join(ops, ",") + `}}`
	if _, ok := AbsorbJSON(ctx, "http://x/doc.json", []byte(raw)); !ok {
		t.Fatal("not absorbed")
	}
	id, ok := TakePendingDoc(ctx)
	if !ok || DocKind(ctx, id) != "openapi" {
		t.Fatalf("kind = %q", DocKind(ctx, id))
	}
	root := t.TempDir()
	msg, err := PersistAPIDoc(ctx, id, root)
	if err != nil || !strings.Contains(msg, "80 operations") {
		t.Fatalf("msg=%q err=%v", msg, err)
	}
	md, _ := os.ReadFile(filepath.Join(root, "spec", "API.md"))
	if !strings.Contains(string(md), "auth: none declared") || !strings.Contains(string(md), "[tag Items]") {
		t.Fatalf("API.md = %.300s", md)
	}
	if _, _, rem := DocRemainder(ctx); rem {
		t.Fatal("persisted doc still has a remainder")
	}
}
