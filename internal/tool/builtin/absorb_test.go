package builtin

import (
	"context"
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
