package minig

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeLlama answers the health check, so NewServer and /v1/health work
// without a model.
func fakeLlama(t *testing.T) string {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok","data":[{"id":"local"}]}`))
	}))
	t.Cleanup(ts.Close)
	return ts.URL
}

func TestNewServerHandlerAuthAndMount(t *testing.T) {
	var access bytes.Buffer
	srv, err := NewServer(context.Background(), DefaultConfig(),
		WithLlamaURL(fakeLlama(t)),
		WithAPIKey("lib-key"),
		WithLogOutput(&bytes.Buffer{}),
		WithAccessLog(&access),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	if got := srv.Config().WorkspaceMode; got != "none" {
		t.Fatalf("no workspace chosen: want mode none like minig serve, got %q", got)
	}

	mux := http.NewServeMux()
	mux.Handle("/minig/", http.StripPrefix("/minig", srv.Handler()))
	ts := httptest.NewServer(mux)
	defer ts.Close()

	get := func(path, key string) int {
		req, _ := http.NewRequest(http.MethodGet, ts.URL+path, nil)
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if code := get("/minig/v1/tools", ""); code != http.StatusUnauthorized {
		t.Errorf("tools without key: want 401, got %d", code)
	}
	if code := get("/minig/v1/tools", "lib-key"); code != http.StatusOK {
		t.Errorf("tools with key: want 200, got %d", code)
	}
	if code := get("/minig/v1/health", ""); code == http.StatusUnauthorized {
		t.Errorf("health must stay public under a prefix, got 401")
	}
	if !strings.Contains(access.String(), "GET /v1/tools 401") {
		t.Errorf("access log: %q", access.String())
	}
}

func TestNewServerOptions(t *testing.T) {
	llama := fakeLlama(t)
	dir := t.TempDir()

	srv, err := NewServer(context.Background(), DefaultConfig(), WithLlamaURL(llama), WithWorkspace(dir), WithLogOutput(&bytes.Buffer{}), WithAccessLog(nil))
	if err != nil {
		t.Fatal(err)
	}
	cfg := srv.Config()
	srv.Close()
	if want, _ := filepath.Abs(dir); cfg.WorkspaceMode != "local" || cfg.WorkspaceRoot != want {
		t.Fatalf("WithWorkspace: got mode %q root %q", cfg.WorkspaceMode, cfg.WorkspaceRoot)
	}

	if _, err := NewServer(context.Background(), DefaultConfig(), WithLlamaURL(llama), WithAuth(true), WithLogOutput(&bytes.Buffer{})); err == nil {
		t.Fatal("WithAuth(true) without key or Keycloak: want an error")
	}

	var logs bytes.Buffer
	srv, err = NewServer(context.Background(), DefaultConfig(), WithLlamaURL(llama), WithAPIKey("k"), WithAuth(false), WithLogOutput(&logs), WithAccessLog(nil))
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/tools", nil))
	if rec.Code != http.StatusOK || !strings.Contains(logs.String(), "authorization is OFF") {
		t.Fatalf("WithAuth(false): code %d, log %q", rec.Code, logs.String())
	}
}

func TestServerServeStopsWithContext(t *testing.T) {
	var logs bytes.Buffer
	srv, err := NewServer(context.Background(), DefaultConfig(), WithLlamaURL(fakeLlama(t)), WithLogOutput(&logs), WithAccessLog(nil))
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx, ln) }()

	deadline := time.Now().Add(3 * time.Second)
	for {
		resp, err := http.Get("http://" + ln.Addr().String() + "/v1/tools")
		if err == nil {
			resp.Body.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatal(err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve after cancel: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not stop")
	}
	if !strings.Contains(logs.String(), "minig API server listening on http://127.0.0.1:") {
		t.Errorf("startup line: %q", logs.String())
	}
}

func TestWithEnvSetsProcessEnv(t *testing.T) {
	t.Setenv("MINIG_LIBRARY_TEST_VAR", "")
	cfg := DefaultConfig()
	if _, err := applyOptions(&cfg, []Option{WithEnv(map[string]string{"MINIG_LIBRARY_TEST_VAR": "set"})}); err != nil {
		t.Fatal(err)
	}
	if got := os.Getenv("MINIG_LIBRARY_TEST_VAR"); got != "set" {
		t.Fatalf("got %q", got)
	}
}

func TestVersionIsSet(t *testing.T) {
	if v := Version(); !strings.HasPrefix(v, "v") {
		t.Fatalf("Version() = %q", v)
	}
}
