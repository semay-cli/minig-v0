package builtin

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestConsoleErrorsTellsErrorsFromOtherMessages(t *testing.T) {
	if ChromePath() == "" {
		t.Skip("no Chrome installed")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		switch r.URL.Path {
		case "/clean":
			fmt.Fprint(w, `<link rel="icon" href="data:,">ok<script>console.log("note");console.warn("careful")</script>`)
		case "/bad":
			fmt.Fprint(w, `<link rel="icon" href="data:,">bad<script>console.error("broken thing")</script><script src="/missing.js"></script><script>throw new Error("boom")</script>`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	got, err := ConsoleErrors(context.Background(), srv.URL+"/clean", time.Second)
	if err != nil || len(got) != 0 {
		t.Fatalf("logs and warnings are not errors: %v %v", got, err)
	}
	got, err = ConsoleErrors(context.Background(), srv.URL+"/bad", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	all := strings.Join(got, "\n")
	for _, want := range []string{"console.error: broken thing", "missing.js", "boom"} {
		if !strings.Contains(all, want) {
			t.Errorf("missing %q in:\n%s", want, all)
		}
	}
	if _, err := ConsoleErrors(context.Background(), "http://127.0.0.1:1/", time.Second); err == nil {
		t.Error("a page that cannot be opened is an error, not a clean console")
	}
}
