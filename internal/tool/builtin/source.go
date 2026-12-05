package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/semay-cli/minig-v0/internal/tlsconf"
)

// source is one read-only HTTP service: GitLab, Grafana, Loki, Tempo, or
// Mimir. The address and the credential come from the environment, never
// from the model. The only method is GET, redirects are not followed, and
// the credential is removed from every result.
type source struct {
	name    string // for messages: "GitLab", "Loki"
	base    string // no trailing slash
	headers map[string]string
	secrets []string // removed from results and errors
	setting string   // the variable to check when access is refused
	client  *http.Client
}

const maxSourceBytes = 4 << 20

// newSource checks an address from the environment.
func newSource(name, base, setting string) (*source, error) {
	u, err := url.Parse(strings.TrimSpace(base))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("the %s address must be an http(s) URL without a query", name)
	}
	if u.User != nil {
		return nil, fmt.Errorf("the %s address must not contain a user name or password; use the token setting", name)
	}
	// GitLab and the observability stack each have their own TLS settings
	// (MINIG_GITLAB_TLS_*, MINIG_LGTM_TLS_*).
	prefix := tlsconf.LGTM
	if name == "GitLab" {
		prefix = tlsconf.GitLab
	}
	client, err := tlsconf.Client(prefix, 30*time.Second, true)
	if err != nil {
		return nil, err
	}
	return &source{name: name, base: strings.TrimRight(u.String(), "/"), headers: map[string]string{}, setting: setting, client: client}, nil
}

// header adds a header. Its value is treated as a credential.
func (s *source) header(name, value string) {
	if value = strings.TrimSpace(value); value == "" {
		return
	}
	s.headers[name] = value
	s.secrets = append(s.secrets, value)
	if _, token, ok := strings.Cut(value, " "); ok {
		s.secrets = append(s.secrets, token)
	}
}

func (s *source) clean(text string) string {
	for _, secret := range s.secrets {
		if len(secret) >= 4 {
			text = strings.ReplaceAll(text, secret, masked)
		}
	}
	return text
}

// get reads one path under the base address. Path segments must already be
// escaped. cut is true when the response was longer than maxSourceBytes.
func (s *source) get(ctx context.Context, path string, query url.Values) (body []byte, header http.Header, cut bool, err error) {
	target := s.base + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, nil, false, fmt.Errorf("%s: the request could not be built", s.name)
	}
	req.Header.Set("Accept", "application/json, text/plain;q=0.5")
	for name, value := range s.headers {
		req.Header.Set(name, value)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil, false, ctx.Err()
		}
		// The error holds the whole URL, which can hold what was searched for.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, nil, false, fmt.Errorf("%s is not reachable: %s", s.name, s.clean(err.Error()))
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxSourceBytes+1))
	if err != nil {
		return nil, nil, false, fmt.Errorf("%s: the response could not be read: %s", s.name, s.clean(err.Error()))
	}
	if cut = len(raw) > maxSourceBytes; cut {
		raw = raw[:maxSourceBytes]
	}
	switch code := resp.StatusCode; {
	case code == http.StatusUnauthorized || code == http.StatusForbidden:
		return nil, nil, false, fmt.Errorf("%s refused access (HTTP %d); check %s and its read permissions", s.name, code, s.setting)
	case code == http.StatusNotFound:
		return nil, nil, false, fmt.Errorf("%s has no such item, or the token cannot see it (HTTP 404)", s.name)
	case code == http.StatusTooManyRequests:
		return nil, nil, false, fmt.Errorf("%s is limiting requests (HTTP 429); try again later", s.name)
	case code >= 300 && code < 400:
		return nil, nil, false, fmt.Errorf("%s redirected (HTTP %d); redirects are not followed, so set its final address", s.name, code)
	case code < 200 || code >= 300:
		return nil, nil, false, fmt.Errorf("%s returned HTTP %d: %s", s.name, code, clipText(MaskSecrets(s.clean(string(raw))), 300))
	}
	return raw, resp.Header, cut, nil
}

// getJSON reads a path and decodes its JSON.
func (s *source) getJSON(ctx context.Context, path string, query url.Values, out any) (http.Header, error) {
	raw, header, cut, err := s.get(ctx, path, query)
	if err != nil {
		return nil, err
	}
	if cut {
		return nil, fmt.Errorf("%s returned more than %d MB; ask for less", s.name, maxSourceBytes>>20)
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return nil, fmt.Errorf("%s did not answer with the expected JSON; check its address", s.name)
	}
	return header, nil
}

func envValue(name string) string { return strings.TrimSpace(os.Getenv(name)) }
