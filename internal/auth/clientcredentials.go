package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// ClientCredentials gets access tokens with the OAuth2 client credentials
// grant (RFC 6749 §4.4), as a Keycloak service-account client does, and
// keeps each token until shortly before it expires.
type ClientCredentials struct {
	TokenURL     string
	ClientID     string
	ClientSecret string
	Scope        string
	// AllowInsecureHTTP permits a plain http token URL on a host other than
	// localhost. The secret is sent in that request.
	AllowInsecureHTTP bool
	HTTPClient        *http.Client

	mu      sync.Mutex
	token   string
	expires time.Time
	now     func() time.Time
}

const (
	// tokenEarly is how long before its expiry a token is replaced, so a
	// request never leaves with a token that expires on the way.
	tokenEarly = 30 * time.Second
	// tokenDefaultLife is assumed when the server sends no expires_in.
	tokenDefaultLife = 60 * time.Second
)

// Check reports what is missing or unsafe in the settings.
func (c *ClientCredentials) Check() error {
	if strings.TrimSpace(c.TokenURL) == "" || strings.TrimSpace(c.ClientID) == "" || c.ClientSecret == "" {
		return errors.New("the token URL, client ID and client secret are all required for the client credentials grant")
	}
	u, err := url.Parse(strings.TrimSpace(c.TokenURL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.Fragment != "" {
		return errors.New("the token URL must be an http(s) URL without credentials, such as https://keycloak.example.com/realms/<realm>/protocol/openid-connect/token")
	}
	if u.Scheme == "http" && !c.AllowInsecureHTTP && !loopbackHost(u.Hostname()) {
		return errors.New("the token URL must use HTTPS because the client secret is sent to it; allow plain HTTP only for a trusted internal network")
	}
	return nil
}

func loopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// Token is a valid access token, fetched again when the kept one is about
// to expire. Concurrent callers share one fetch.
func (c *ClientCredentials) Token(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.clock()
	if c.token != "" && now.Before(c.expires) {
		return c.token, nil
	}
	token, life, err := c.fetch(ctx)
	if err != nil {
		return "", err
	}
	early := tokenEarly
	if life <= 2*early {
		early = life / 4 // a very short-lived token is still used
	}
	c.token, c.expires = token, now.Add(life-early)
	return token, nil
}

// Invalidate drops the kept token, for example after the service answered
// 401 because Keycloak revoked it or rotated its keys.
func (c *ClientCredentials) Invalidate(token string) {
	c.mu.Lock()
	if c.token == token {
		c.token = ""
	}
	c.mu.Unlock()
}

// Current is the kept token, or "", for redacting it from messages.
func (c *ClientCredentials) Current() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.token
}

func (c *ClientCredentials) clock() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *ClientCredentials) fetch(ctx context.Context) (string, time.Duration, error) {
	if err := c.Check(); err != nil {
		return "", 0, err
	}
	// client_secret_post: the form carries the client, so no encoding rules
	// for the Basic header can differ between servers. Keycloak's default
	// client authenticator accepts it.
	form := url.Values{"grant_type": {"client_credentials"}, "client_id": {c.ClientID}, "client_secret": {c.ClientSecret}}
	if s := strings.TrimSpace(c.Scope); s != "" {
		form.Set("scope", s)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSpace(c.TokenURL), strings.NewReader(form.Encode()))
	if err != nil {
		return "", 0, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	client := c.HTTPClient
	if client == nil {
		client = &http.Client{
			Timeout: 15 * time.Second,
			// The secret stays with the configured host.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", 0, fmt.Errorf("token request failed: %s", c.hide(err.Error()))
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", 0, fmt.Errorf("read token response: %w", err)
	}
	var body struct {
		AccessToken      string      `json:"access_token"`
		TokenType        string      `json:"token_type"`
		ExpiresIn        json.Number `json:"expires_in"`
		Error            string      `json:"error"`
		ErrorDescription string      `json:"error_description"`
	}
	decodeErr := json.Unmarshal(raw, &body)
	if resp.StatusCode != http.StatusOK {
		if body.Error != "" {
			msg := body.Error
			if body.ErrorDescription != "" {
				msg += ": " + body.ErrorDescription
			}
			return "", 0, fmt.Errorf("the token endpoint refused the client (HTTP %d, %s)", resp.StatusCode, c.hide(clip(msg, 200)))
		}
		return "", 0, fmt.Errorf("the token endpoint answered HTTP %d", resp.StatusCode)
	}
	if decodeErr != nil || strings.TrimSpace(body.AccessToken) == "" {
		return "", 0, errors.New("the token endpoint answered without an access_token")
	}
	if body.TokenType != "" && !strings.EqualFold(body.TokenType, "bearer") {
		return "", 0, fmt.Errorf("the token endpoint gave a %q token; only bearer tokens are supported", body.TokenType)
	}
	life := tokenDefaultLife
	if secs, err := body.ExpiresIn.Int64(); err == nil && secs > 0 {
		life = time.Duration(secs) * time.Second
	}
	return body.AccessToken, life, nil
}

// hide removes the secret from a message, in case a server echoes it.
func (c *ClientCredentials) hide(s string) string {
	if len(c.ClientSecret) >= 4 {
		s = strings.ReplaceAll(s, c.ClientSecret, "[redacted]")
	}
	return s
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
