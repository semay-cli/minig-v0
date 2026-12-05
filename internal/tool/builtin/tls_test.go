package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Model-chosen URLs follow MINIG_WEB_TLS_* too.
func TestWebFetchTLSSettings(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		fmt.Fprint(w, "internal docs page")
	}))
	defer srv.Close()
	t.Setenv("MINIG_TLS_INSECURE_SKIP_VERIFY", "")
	t.Setenv("MINIG_WEB_TLS_INSECURE_SKIP_VERIFY", "")
	fetch := &webFetchTool{}
	args := json.RawMessage(fmt.Sprintf(`{"url":%q}`, srv.URL))
	if _, err := fetch.Execute(context.Background(), args); err == nil || !strings.Contains(err.Error(), "certificate") {
		t.Fatalf("a self-signed site is refused by default: %v", err)
	}
	t.Setenv("MINIG_WEB_TLS_INSECURE_SKIP_VERIFY", "true")
	out, err := fetch.Execute(context.Background(), args)
	if err != nil || !strings.Contains(out, "internal docs page") {
		t.Fatalf("verification off: %q %v", out, err)
	}
}
