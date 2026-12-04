package auth

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Test fixture: a local token endpoint with a throwaway client.
func tokenServer(t *testing.T, life int) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var issued atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		id, secret := r.PostForm.Get("client_id"), r.PostForm.Get("client_secret")
		w.Header().Set("Content-Type", "application/json")
		if id != "minig-svc" || secret != "s3cret+/=" || r.PostForm.Get("grant_type") != "client_credentials" {
			w.WriteHeader(http.StatusUnauthorized)
			fmt.Fprint(w, `{"error":"unauthorized_client","error_description":"Invalid client or Invalid client credentials"}`)
			return
		}
		n := issued.Add(1)
		fmt.Fprintf(w, `{"access_token":"tok-%d","token_type":"Bearer","expires_in":%d,"scope":%q}`, n, life, r.PostForm.Get("scope"))
	}))
	t.Cleanup(srv.Close)
	return srv, &issued
}

func TestClientCredentialsTokenIsKeptUntilItExpires(t *testing.T) {
	srv, issued := tokenServer(t, 300)
	now := time.Now()
	cc := &ClientCredentials{TokenURL: srv.URL + "/token", ClientID: "minig-svc", ClientSecret: "s3cret+/=", Scope: "openid", now: func() time.Time { return now }}

	tok, err := cc.Token(context.Background())
	if err != nil || tok != "tok-1" {
		t.Fatalf("first token %q %v", tok, err)
	}
	now = now.Add(4 * time.Minute)
	if tok, _ = cc.Token(context.Background()); tok != "tok-1" || issued.Load() != 1 {
		t.Fatalf("a valid token is reused: %q after %d fetches", tok, issued.Load())
	}
	now = now.Add(31 * time.Second) // 30 s before expiry
	if tok, _ = cc.Token(context.Background()); tok != "tok-2" {
		t.Fatalf("a token about to expire is replaced: %q", tok)
	}
	cc.Invalidate("tok-1") // an old token does not drop the new one
	if tok, _ = cc.Token(context.Background()); tok != "tok-2" {
		t.Fatalf("stale invalidate: %q", tok)
	}
	cc.Invalidate("tok-2")
	if tok, _ = cc.Token(context.Background()); tok != "tok-3" {
		t.Fatalf("after a 401 a new token is fetched: %q", tok)
	}
}

func TestClientCredentialsShareOneFetch(t *testing.T) {
	srv, issued := tokenServer(t, 300)
	cc := &ClientCredentials{TokenURL: srv.URL, ClientID: "minig-svc", ClientSecret: "s3cret+/="}
	var wg sync.WaitGroup
	for range 10 {
		wg.Add(1)
		go func() { defer wg.Done(); _, _ = cc.Token(context.Background()) }()
	}
	wg.Wait()
	if issued.Load() != 1 {
		t.Fatalf("%d fetches for concurrent callers", issued.Load())
	}
}

func TestClientCredentialsFailures(t *testing.T) {
	srv, _ := tokenServer(t, 300)
	_, err := (&ClientCredentials{TokenURL: srv.URL, ClientID: "minig-svc", ClientSecret: "wrong-secret"}).Token(context.Background())
	if err == nil || !strings.Contains(err.Error(), "Invalid client credentials") || strings.Contains(err.Error(), "wrong-secret") {
		t.Fatalf("refused client: %v", err)
	}

	for name, cc := range map[string]*ClientCredentials{
		"no secret":         {TokenURL: srv.URL, ClientID: "minig-svc"},
		"plain http remote": {TokenURL: "http://keycloak.test/token", ClientID: "a", ClientSecret: "b"},
		"not a url":         {TokenURL: "keycloak/token", ClientID: "a", ClientSecret: "b"},
	} {
		if err := cc.Check(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if err := (&ClientCredentials{TokenURL: "http://keycloak.test/token", ClientID: "a", ClientSecret: "b", AllowInsecureHTTP: true}).Check(); err != nil {
		t.Errorf("opted-in http: %v", err)
	}

	odd := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"access_token":"x","token_type":"mac"}`)
	}))
	defer odd.Close()
	if _, err := (&ClientCredentials{TokenURL: odd.URL, ClientID: "a", ClientSecret: "b"}).Token(context.Background()); err == nil {
		t.Error("a non-bearer token was accepted")
	}
	followed := false
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { followed = true }))
	defer other.Close()
	hop := httptest.NewServer(http.RedirectHandler(other.URL, http.StatusTemporaryRedirect))
	defer hop.Close()
	if _, err := (&ClientCredentials{TokenURL: hop.URL, ClientID: "a", ClientSecret: "b"}).Token(context.Background()); err == nil || followed {
		t.Errorf("redirect followed=%v err=%v", followed, err)
	}
}
