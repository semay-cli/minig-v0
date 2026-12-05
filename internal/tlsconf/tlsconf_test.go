package tlsconf

import (
	"bytes"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A local HTTPS server with a self-signed certificate, as an internal
// Keycloak or GraphQL service with a private CA would have.
func selfSigned(t *testing.T) (*httptest.Server, string) {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }))
	t.Cleanup(srv.Close)
	ca := filepath.Join(t.TempDir(), "ca.pem")
	block := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	if err := os.WriteFile(ca, block, 0o600); err != nil {
		t.Fatal(err)
	}
	return srv, ca
}

func get(t *testing.T, prefix, url string) error {
	t.Helper()
	c, err := Client(prefix, 5*time.Second, true)
	if err != nil {
		return err
	}
	resp, err := c.Get(url)
	if err == nil {
		resp.Body.Close()
	}
	return err
}

func clearEnv(t *testing.T) {
	for _, k := range []string{"MINIG_TLS_INSECURE_SKIP_VERIFY", "MINIG_TLS_CA_FILE", "KEYCLOAK_TLS_INSECURE_SKIP_VERIFY", "KEYCLOAK_TLS_CA_FILE"} {
		t.Setenv(k, "")
	}
}

func TestCertificatesAreVerifiedByDefault(t *testing.T) {
	clearEnv(t)
	srv, _ := selfSigned(t)
	if err := get(t, Keycloak, srv.URL); err == nil || !strings.Contains(err.Error(), "certificate") {
		t.Fatalf("an unknown certificate must be refused: %v", err)
	}
}

func TestPrivateCAKeepsVerificationOn(t *testing.T) {
	clearEnv(t)
	srv, ca := selfSigned(t)
	t.Setenv("KEYCLOAK_TLS_CA_FILE", ca)
	if err := get(t, Keycloak, srv.URL); err != nil {
		t.Fatalf("trusted CA: %v", err)
	}
	if err := get(t, GitLab, srv.URL); err == nil {
		t.Fatal("the CA of one service must not be trusted by another")
	}
	t.Setenv("KEYCLOAK_TLS_CA_FILE", "")
	t.Setenv("MINIG_TLS_CA_FILE", ca)
	if err := get(t, GitLab, srv.URL); err != nil {
		t.Fatalf("global CA: %v", err)
	}
	bad := filepath.Join(t.TempDir(), "bad.pem")
	_ = os.WriteFile(bad, []byte("not a certificate"), 0o600)
	t.Setenv("MINIG_TLS_CA_FILE", bad)
	if _, err := Client(GitLab, time.Second, true); err == nil || !strings.Contains(err.Error(), "MINIG_TLS_CA_FILE") {
		t.Fatalf("a file without certificates: %v", err)
	}
}

func TestVerificationCanBeTurnedOff(t *testing.T) {
	clearEnv(t)
	srv, _ := selfSigned(t)
	var log bytes.Buffer
	Warnings = &log
	t.Cleanup(func() { Warnings = os.Stderr })
	warned.Delete(Keycloak)

	t.Setenv("KEYCLOAK_TLS_INSECURE_SKIP_VERIFY", "true")
	if err := get(t, Keycloak, srv.URL); err != nil {
		t.Fatalf("skip verify: %v", err)
	}
	_ = get(t, Keycloak, srv.URL)
	if strings.Count(log.String(), "verification is OFF for keycloak") != 1 {
		t.Fatalf("warned once: %q", log.String())
	}
	if err := get(t, DBGraphQL, srv.URL); err == nil {
		t.Fatal("turning it off for Keycloak must not turn it off for other services")
	}

	// Global off, one service back on.
	t.Setenv("KEYCLOAK_TLS_INSECURE_SKIP_VERIFY", "")
	t.Setenv("MINIG_TLS_INSECURE_SKIP_VERIFY", "true")
	t.Setenv("MINIG_DB_GRAPHQL_TLS_INSECURE_SKIP_VERIFY", "false")
	if err := get(t, Keycloak, srv.URL); err != nil {
		t.Fatalf("global skip: %v", err)
	}
	if err := get(t, DBGraphQL, srv.URL); err == nil {
		t.Fatal("a service's own false wins over the global setting")
	}

	t.Setenv("MINIG_TLS_INSECURE_SKIP_VERIFY", "maybe")
	if _, err := Client(Keycloak, time.Second, true); err == nil || !strings.Contains(err.Error(), "MINIG_TLS_INSECURE_SKIP_VERIFY") {
		t.Fatalf("invalid value: %v", err)
	}
}

func TestEveryConnectionIsConfigurable(t *testing.T) {
	clearEnv(t)
	srv, ca := selfSigned(t)
	for _, p := range Prefixes {
		t.Setenv(p+"_TLS_INSECURE_SKIP_VERIFY", "")
		t.Setenv(p+"_TLS_CA_FILE", "")
	}
	for _, p := range Prefixes {
		if p == Browser {
			continue
		}
		if err := get(t, p, srv.URL); err == nil {
			t.Errorf("%s: verified by default", p)
		}
	}
	t.Setenv("MINIG_TLS_CA_FILE", ca)
	for _, p := range Prefixes {
		if p == Browser {
			continue
		}
		if err := get(t, p, srv.URL); err != nil {
			t.Errorf("%s: global CA: %v", p, err)
		}
	}
	t.Setenv("MINIG_TLS_CA_FILE", "")
	t.Setenv("MINIG_WEB_TLS_INSECURE_SKIP_VERIFY", "true")
	if err := get(t, Web, srv.URL); err != nil {
		t.Errorf("web skip: %v", err)
	}
	if err := get(t, Alert, srv.URL); err == nil {
		t.Error("the web switch must not change alert webhooks")
	}
}

func TestTransportsAreShared(t *testing.T) {
	clearEnv(t)
	a, _ := Transport(GitLab)
	b, _ := Transport(GitLab)
	if a != b {
		t.Fatal("the same settings reuse one transport")
	}
	t.Setenv("MINIG_GITLAB_TLS_INSECURE_SKIP_VERIFY", "true")
	Warnings = nil
	t.Cleanup(func() { Warnings = os.Stderr })
	c, _ := Transport(GitLab)
	if c == a || !c.TLSClientConfig.InsecureSkipVerify {
		t.Fatal("changed settings give a new transport")
	}
}

func TestBrowserSwitch(t *testing.T) {
	clearEnv(t)
	t.Setenv("MINIG_BROWSER_TLS_INSECURE_SKIP_VERIFY", "")
	if args, err := BrowserArgs(); err != nil || len(args) != 0 {
		t.Fatalf("default: %v %v", args, err)
	}
	Warnings = nil
	t.Cleanup(func() { Warnings = os.Stderr })
	t.Setenv("MINIG_BROWSER_TLS_INSECURE_SKIP_VERIFY", "true")
	if args, err := BrowserArgs(); err != nil || len(args) != 1 || args[0] != "--ignore-certificate-errors" {
		t.Fatalf("skip: %v %v", args, err)
	}
}
