package agent

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDiscoverAPIBaseFindsPrefix(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/blue_admin/app" && r.URL.Query().Get("page") == "1" && r.URL.Query().Get("size") == "10" {
			_, _ = w.Write([]byte(`{"success":true,"data":[]}`))
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"success":false}`))
	}))
	defer srv.Close()
	root := t.TempDir()
	spec := `{"swagger":"2.0","paths":{"/blue_admin/app":{"get":{"parameters":[{"name":"page","in":"query","required":true},{"name":"size","in":"query","required":true}]}},"/blue_admin/app/{id}":{"get":{}}}}`
	if err := os.MkdirAll(filepath.Join(root, "spec"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "spec", "doc.json"), []byte(spec), 0o644); err != nil {
		t.Fatal(err)
	}
	base, note := discoverAPIBase(context.Background(), root, srv.URL+"/blue_admin/docs/doc.json")
	if base != srv.URL+"/api/v1" {
		t.Fatalf("base = %q (%s)", base, note)
	}
	if !strings.Contains(note, "HTTP 500") || !strings.Contains(note, "HTTP 200") {
		t.Fatalf("note = %s", note)
	}
}
