package server

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/semay-cli/minig-v0/internal/auth"
)

// LLMOverride captures per-request LLM backend configuration.
type LLMOverride struct {
	BaseURL     string   `json:"base_url,omitempty"`
	APIKey      string   `json:"api_key,omitempty"`
	Model       string   `json:"model,omitempty"`
	Temperature *float64 `json:"temperature,omitempty"`
	MaxTokens   int      `json:"max_tokens,omitempty"`
}

// extractLLMConfig extracts LLM overrides from HTTP headers, with fallback to body fields.
func extractLLMConfig(r *http.Request, bodyCfg *LLMOverride) LLMOverride {
	out := LLMOverride{}
	if bodyCfg != nil {
		out = *bodyCfg
	}

	// HTTP headers take highest precedence
	if h := strings.TrimSpace(r.Header.Get("X-LLM-Base-URL")); h != "" {
		out.BaseURL = h
	}
	if h := strings.TrimSpace(r.Header.Get("X-LLM-API-Key")); h != "" {
		out.APIKey = h
	}
	if h := strings.TrimSpace(r.Header.Get("X-LLM-Model")); h != "" {
		out.Model = h
	}

	return out
}

// tokenVerifier checks an OAuth2 bearer token (auth.Verifier).
type tokenVerifier interface {
	Verify(ctx context.Context, raw string) (*auth.Principal, error)
}

// authMiddleware enforces bearer authentication when an API key or a token
// verifier is configured. With a verifier, the bearer is an OAuth2 access
// token checked against the Keycloak realm; a configured API key is still
// accepted as well. GET /v1/health is always permitted for liveness probes.
func authMiddleware(apiKey string, verifier tokenVerifier, next http.Handler) http.Handler {
	requiredKey := strings.TrimSpace(apiKey)
	if requiredKey == "" && verifier == nil {
		return next
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Allow health check without credentials
		if r.Method == http.MethodGet && r.URL.Path == "/v1/health" {
			next.ServeHTTP(w, r)
			return
		}

		parts := strings.Fields(r.Header.Get("Authorization"))
		if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
			unauthorized(w, `Bearer realm="minig"`, "unauthorized: invalid or missing Bearer token")
			return
		}
		token := parts[1]
		if requiredKey != "" && subtle.ConstantTimeCompare([]byte(token), []byte(requiredKey)) == 1 {
			next.ServeHTTP(w, r)
			return
		}
		if verifier == nil {
			unauthorized(w, `Bearer realm="minig"`, "unauthorized: invalid or missing Bearer token")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		principal, err := verifier.Verify(ctx, token)
		cancel()
		if err != nil {
			unauthorized(w, `Bearer error="invalid_token"`, "unauthorized: invalid bearer token")
			return
		}
		next.ServeHTTP(w, r.WithContext(auth.WithPrincipal(r.Context(), principal)))
	})
}

// corsMiddleware lets the listed browser origins call the API. It answers
// preflight requests before authentication, since browsers send them
// without the Authorization header. Origins not listed get no CORS headers,
// so the browser blocks their requests.
func corsMiddleware(origins []string, next http.Handler) http.Handler {
	if len(origins) == 0 {
		return next
	}
	anyOrigin := slices.Contains(origins, "*")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		if !anyOrigin {
			h.Add("Vary", "Origin")
		}
		origin := r.Header.Get("Origin")
		if origin != "" && (anyOrigin || slices.Contains(origins, strings.ToLower(origin))) {
			if anyOrigin {
				h.Set("Access-Control-Allow-Origin", "*")
			} else {
				h.Set("Access-Control-Allow-Origin", origin)
			}
			if r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != "" {
				h.Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
				h.Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Accept, Last-Event-ID")
				h.Set("Access-Control-Max-Age", "600")
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func unauthorized(w http.ResponseWriter, challenge, message string) {
	w.Header().Set("WWW-Authenticate", challenge)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusUnauthorized)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": message})
}

// generateRunID produces a unique 16-byte hex identifier for request tracing.
func generateRunID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "run-fallback"
	}
	return "run-" + hex.EncodeToString(b)
}
