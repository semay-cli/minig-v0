// Package tlsconf builds the TLS settings for every outbound connection
// minig makes. Each kind of connection has a prefix:
// <PREFIX>_TLS_INSECURE_SKIP_VERIFY turns certificate verification off for
// it, and <PREFIX>_TLS_CA_FILE adds a PEM bundle of trusted CAs (for a
// private CA, which keeps verification on). MINIG_TLS_INSECURE_SKIP_VERIFY
// and MINIG_TLS_CA_FILE apply to every connection that does not set its own
// value.
package tlsconf

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Connection prefixes.
const (
	Keycloak  = "KEYCLOAK"         // the realm's keys, for minig serve
	DBGraphQL = "MINIG_DB_GRAPHQL" // the database service and its token endpoint
	GitLab    = "MINIG_GITLAB"     // GitLab servers
	LGTM      = "MINIG_LGTM"       // Grafana, Loki, Tempo, Mimir
	Llama     = "LLAMA_CPP"        // the model server
	Web       = "MINIG_WEB"        // web_fetch, doc_extract, web_search
	HTTP      = "MINIG_HTTP"       // observability_http
	GraphQL   = "MINIG_GRAPHQL"    // the generic graphql tool
	Alert     = "MINIG_ALERT"      // alert_dispatch webhooks
	Local     = "MINIG_LOCAL"      // checks of local services the agent runs
	Browser   = "MINIG_BROWSER"    // headless Chrome (only the skip switch applies)
	global    = "MINIG"
)

// Prefixes lists every connection prefix, for documentation and checks.
var Prefixes = []string{Keycloak, DBGraphQL, GitLab, LGTM, Llama, Web, HTTP, GraphQL, Alert, Local, Browser}

// Warnings go to stderr, which editors show as the agent's log; stdout is
// reserved for ACP and MCP messages.
var (
	Warnings io.Writer = os.Stderr
	warned   sync.Map
)

func value(prefix, name string) (string, string) {
	key := prefix + "_TLS_" + name
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v, key
	}
	key = global + "_TLS_" + name
	return strings.TrimSpace(os.Getenv(key)), key
}

// SkipVerify reports whether certificate verification is off for a service.
func SkipVerify(prefix string) (bool, error) {
	raw, key := value(prefix, "INSECURE_SKIP_VERIFY")
	if raw == "" {
		return false, nil
	}
	skip, err := strconv.ParseBool(raw)
	if err != nil {
		return false, fmt.Errorf("%s must be true or false, got %q", key, raw)
	}
	return skip, nil
}

// Config is the TLS configuration for a service.
func Config(prefix string) (*tls.Config, error) {
	skip, err := SkipVerify(prefix)
	if err != nil {
		return nil, err
	}
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if file, key := value(prefix, "CA_FILE"); file != "" {
		pem, err := os.ReadFile(file)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", key, err)
		}
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("%s: %s holds no PEM certificates", key, file)
		}
		cfg.RootCAs = pool
	}
	if skip {
		cfg.InsecureSkipVerify = true // asked for by the operator, and announced below
		if _, seen := warned.LoadOrStore(prefix, true); !seen && Warnings != nil {
			fmt.Fprintf(Warnings, "minig: TLS certificate verification is OFF for %s connections; anyone on the network path can read and change them, including credentials\n", strings.ToLower(strings.TrimPrefix(prefix, "MINIG_")))
		}
	}
	return cfg, nil
}

// Apply sets a transport's TLS configuration for a service.
func Apply(t *http.Transport, prefix string) error {
	cfg, err := Config(prefix)
	if err != nil {
		return err
	}
	t.TLSClientConfig = cfg
	return nil
}

var transports sync.Map // settings -> *http.Transport

// Transport is the shared transport for a connection kind with its current
// settings, so tools built for each prompt reuse connections.
func Transport(prefix string) (*http.Transport, error) {
	skip, err := SkipVerify(prefix)
	if err != nil {
		return nil, err
	}
	ca, _ := value(prefix, "CA_FILE")
	key := prefix + "\x00" + strconv.FormatBool(skip) + "\x00" + ca
	if t, ok := transports.Load(key); ok {
		return t.(*http.Transport), nil
	}
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return nil, errors.New("unexpected default HTTP transport")
	}
	t := base.Clone()
	if err := Apply(t, prefix); err != nil {
		return nil, err
	}
	actual, _ := transports.LoadOrStore(key, t)
	return actual.(*http.Transport), nil
}

// Client is an HTTP client for a connection kind. With noRedirect,
// redirects are not followed, so credentials stay with the configured host.
func Client(prefix string, timeout time.Duration, noRedirect bool) (*http.Client, error) {
	t, err := Transport(prefix)
	if err != nil {
		return nil, err
	}
	c := &http.Client{Timeout: timeout, Transport: t}
	if noRedirect {
		c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	}
	return c, nil
}

// BrowserArgs are the extra Chrome flags for headless page checks. Chrome
// keeps its own certificate store, so only the skip switch applies.
func BrowserArgs() ([]string, error) {
	skip, err := SkipVerify(Browser)
	if err != nil || !skip {
		return nil, err
	}
	if _, seen := warned.LoadOrStore(Browser, true); !seen && Warnings != nil {
		fmt.Fprintln(Warnings, "minig: TLS certificate verification is OFF for browser checks")
	}
	return []string{"--ignore-certificate-errors"}, nil
}
