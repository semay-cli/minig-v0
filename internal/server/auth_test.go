package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/semay-cli/minig-v0/internal/auth"
	"github.com/semay-cli/minig-v0/internal/llm"
)

// fakeVerifier accepts one token; the real checks are tested in internal/auth.
type fakeVerifier struct{}

func (fakeVerifier) Verify(_ context.Context, raw string) (*auth.Principal, error) {
	if raw == "good-token" {
		return &auth.Principal{Subject: "user-1"}, nil
	}
	return nil, errors.New("invalid")
}

func TestBearerTokensProtectTheAPI(t *testing.T) {
	var seen *auth.Principal
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = auth.PrincipalFrom(r.Context())
		w.WriteHeader(http.StatusOK)
	})
	h := authMiddleware("static-key", fakeVerifier{}, next)
	for _, tc := range []struct {
		method, path, header string
		want                 int
		challenge            string
	}{
		{"GET", "/v1/health", "", 200, ""},
		{"POST", "/v1/agent/run", "", 401, `Bearer realm="minig"`},
		{"POST", "/v1/agent/run", "Basic abc", 401, `Bearer realm="minig"`},
		{"POST", "/v1/agent/run", "Bearer bad-token", 401, `Bearer error="invalid_token"`},
		{"GET", "/v1/tools", "Bearer good-token", 200, ""},
		{"GET", "/v1/tools", "bearer good-token", 200, ""},
		{"GET", "/v1/tools", "Bearer static-key", 200, ""},
	} {
		seen = nil
		req := httptest.NewRequest(tc.method, tc.path, nil)
		if tc.header != "" {
			req.Header.Set("Authorization", tc.header)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != tc.want || rec.Header().Get("WWW-Authenticate") != tc.challenge {
			t.Errorf("%s %s %q: %d %q", tc.method, tc.path, tc.header, rec.Code, rec.Header().Get("WWW-Authenticate"))
		}
		if tc.header == "Bearer good-token" && (seen == nil || seen.Subject != "user-1") {
			t.Errorf("the token's owner reaches the handler: %+v", seen)
		}
	}
	// Without a key or a verifier, nothing is required.
	if h := authMiddleware("", nil, next); h == nil {
		t.Fatal("handler")
	}
}

func TestDisableAuthAcceptsEveryRequest(t *testing.T) {
	srv, _ := setupTestServer(t, &llm.MockProvider{})
	srv.cfg.APIKey = "static-key"
	srv.RequireTokens(fakeVerifier{})

	get := func() int {
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/tools", nil))
		return rec.Code
	}
	if code := get(); code != http.StatusUnauthorized {
		t.Fatalf("auth on: want 401, got %d", code)
	}
	srv.DisableAuth()
	if code := get(); code != http.StatusOK {
		t.Fatalf("auth off: want 200, got %d", code)
	}
}
