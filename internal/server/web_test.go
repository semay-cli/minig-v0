package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/semay-cli/minig-v0/internal/config"
)

func TestBrowserOriginsMayCallTheAPI(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	h := corsMiddleware([]string{"http://localhost:3000"}, authMiddleware("key", nil, ok))
	send := func(method, origin, auth string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/v1/agent/stream", nil)
		req.Header.Set("Origin", origin)
		if method == http.MethodOptions {
			req.Header.Set("Access-Control-Request-Method", "POST")
			req.Header.Set("Access-Control-Request-Headers", "authorization, content-type")
		}
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}

	// The preflight carries no token, so it is answered before auth.
	w := send(http.MethodOptions, "http://localhost:3000", "")
	if w.Code != http.StatusNoContent || w.Header().Get("Access-Control-Allow-Origin") != "http://localhost:3000" || w.Header().Get("Access-Control-Allow-Headers") == "" {
		t.Fatalf("preflight: %d %v", w.Code, w.Header())
	}
	// Another origin gets no CORS headers, so the browser blocks it.
	w = send(http.MethodOptions, "http://evil.test", "")
	if w.Code == http.StatusNoContent || w.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("other origin: %d %v", w.Code, w.Header())
	}
	// The real request still needs its token.
	if w = send(http.MethodPost, "http://localhost:3000", ""); w.Code != http.StatusUnauthorized || w.Header().Get("Access-Control-Allow-Origin") == "" {
		t.Fatalf("no token: %d %v", w.Code, w.Header())
	}
	if w = send(http.MethodPost, "http://localhost:3000", "Bearer key"); w.Code != http.StatusOK || w.Header().Get("Access-Control-Allow-Origin") != "http://localhost:3000" {
		t.Fatalf("with token: %d %v", w.Code, w.Header())
	}
	// Without configured origins nothing changes.
	if corsMiddleware(nil, ok) == nil {
		t.Fatal("nil handler")
	}
}

func TestSessionIDs(t *testing.T) {
	id, err := sessionID("")
	if err != nil || !sessionName.MatchString(id) {
		t.Fatalf("new session %q: %v", id, err)
	}
	if got, err := sessionID("chat-42abc"); err != nil || got != "chat-42abc" {
		t.Fatalf("kept session %q: %v", got, err)
	}
	for _, bad := range []string{"abc", "../../etc", "has space x", "-leading"} {
		if _, err := sessionID(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

// A new message in a session stops the turn still running there.
func TestNewMessageStopsTheRunningTurn(t *testing.T) {
	s := &Server{sessions: map[string]*httpSession{}}
	first, endFirst := s.startTurn(context.Background(), "chat-1")
	go func() { <-first.Done(); endFirst() }()
	second, endSecond := s.startTurn(context.Background(), "chat-1")
	defer endSecond()
	select {
	case <-first.Done():
	case <-time.After(time.Second):
		t.Fatal("first turn still running")
	}
	if second.Err() != nil {
		t.Fatal("second turn was stopped")
	}
}

func TestProjectDirStaysInsideWorkspace(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "shop"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "escape")); err != nil {
		t.Fatal(err)
	}
	s := &Server{cfg: config.Config{WorkspaceRoot: root}}
	realRoot, _ := filepath.EvalSymlinks(root)

	if dir, err := s.projectDir("", "hello"); err != nil || dir != realRoot {
		t.Errorf("default: %q %v", dir, err)
	}
	if dir, err := s.projectDir("shop", "hello"); err != nil || dir != filepath.Join(realRoot, "shop") {
		t.Errorf("relative: %q %v", dir, err)
	}
	if dir, err := s.projectDir(filepath.Join(root, "shop"), "hello"); err != nil || dir != filepath.Join(realRoot, "shop") {
		t.Errorf("absolute: %q %v", dir, err)
	}
	for _, bad := range []string{outside, "../", "escape", "missing"} {
		if dir, err := s.projectDir(bad, "hello"); err == nil {
			t.Errorf("%q accepted as %q", bad, dir)
		}
	}
	// A path in the prompt outside the workspace does not move the run.
	if dir, err := s.projectDir("", "look at "+outside); err != nil || dir != realRoot {
		t.Errorf("prompt path: %q %v", dir, err)
	}
}
