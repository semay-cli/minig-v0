package server

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAccessLogLine(t *testing.T) {
	var buf bytes.Buffer
	h := accessLogMiddleware(&buf, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/health":
			w.WriteHeader(http.StatusOK)
		case "/v1/agent/stream":
			noteRun(r.Context(), "web 1\nfake", "run-abc")
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			noteResult(r.Context(), "error")
		default:
			http.Error(w, "nope", http.StatusUnauthorized)
		}
	}))

	for _, p := range []string{"/v1/health", "/v1/agent/stream?key=secret", "/v1/tools"} {
		req := httptest.NewRequest(http.MethodPost, p, nil)
		req.Header.Set("Authorization", "Bearer secret")
		h.ServeHTTP(httptest.NewRecorder(), req)
	}

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("want 2 lines (health skipped), got %d:\n%s", len(lines), buf.String())
	}
	if !strings.Contains(lines[0], "POST /v1/agent/stream 200 ") ||
		!strings.Contains(lines[0], "session=web_1_fake run=run-abc result=error") {
		t.Errorf("stream line: %q", lines[0])
	}
	if !strings.Contains(lines[1], "POST /v1/tools 401 ") {
		t.Errorf("401 line: %q", lines[1])
	}
	if strings.Contains(buf.String(), "secret") {
		t.Errorf("log leaks query or header: %s", buf.String())
	}
}

func TestRunResult(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	if got := runResult(ctx, nil); got != "ok" {
		t.Errorf("nil err: %s", got)
	}
	if got := runResult(ctx, errors.New("x")); got != "error" {
		t.Errorf("err: %s", got)
	}
	cancel()
	if got := runResult(ctx, context.Canceled); got != "canceled" {
		t.Errorf("canceled: %s", got)
	}
}
