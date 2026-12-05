package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Config holds bounded runtime settings for a micro-task agent run.
type Config struct {
	LlamaURL      string `json:"llama_url"`
	LlamaAPIKey   string `json:"llama_api_key"`
	Model         string `json:"model"`
	WorkspaceRoot string `json:"workspace_root"`
	WorkspaceMode string `json:"workspace_mode"` // "none" | "ephemeral" | "local"
	ServerHost    string `json:"server_host"`
	ServerPort    int    `json:"server_port"`
	APIKey        string `json:"api_key"`
	// AuthEnabled switches the HTTP API's authorization (API key and
	// Keycloak) as a whole. nil: on when a key or Keycloak is configured.
	// false: off, every request is accepted. true: required, and serve
	// refuses to start without a key or Keycloak.
	AuthEnabled *bool `json:"auth_enabled,omitempty"`
	// CORSOrigins are the browser origins (scheme://host[:port]) allowed to
	// call the HTTP API directly, such as a Next.js app on
	// http://localhost:3000. Empty means no cross-origin access.
	CORSOrigins         []string      `json:"cors_origins"`
	MCPServers          []string      `json:"mcp_servers"`
	MaxMicroTasks       int           `json:"max_micro_tasks"`
	MaxStepsPerTask     int           `json:"max_steps_per_task"`
	TaskContextTokens   int           `json:"task_context_tokens"`
	TotalRunTokens      int           `json:"total_run_tokens"`
	MaxToolOutputBytes  int           `json:"max_tool_output_bytes"`
	LLMTimeout          time.Duration `json:"llm_timeout"`
	ToolTimeout         time.Duration `json:"tool_timeout"`
	Temperature         float64       `json:"temperature"`
	MaxCompletionTokens int           `json:"max_completion_tokens"`
	AllowWrite          bool          `json:"allow_write"`
	AllowRemoteLLM      bool          `json:"allow_remote_llm"`
	MaxRetries          int           `json:"max_retries"`
	// Keycloak protects the HTTP API (minig serve) with OAuth2 bearer
	// tokens, read from the same KEYCLOAK_* variables as db-introspect.
	Keycloak KeycloakConfig `json:"keycloak"`
	// MaxAuthorPasses bounds how many passes a planned build runs before it
	// returns. 0 keeps going until the plan is finished or the client cancels.
	MaxAuthorPasses int `json:"max_author_passes"`
	// WorkspaceModeChosen is true when the config file or MINIG_WORKSPACE_MODE
	// names the workspace mode, so minig serve keeps it instead of its
	// headless default.
	WorkspaceModeChosen bool `json:"-"`
}

// KeycloakConfig is the realm and client whose tokens the HTTP API accepts.
type KeycloakConfig struct {
	Enabled           bool          `json:"enabled"`
	CertificateURL    string        `json:"certificate_url"`
	Issuer            string        `json:"issuer"`
	ClientID          string        `json:"client_id"`
	RequiredRole      string        `json:"required_role,omitempty"`
	JWKSRefresh       time.Duration `json:"jwks_refresh_interval,omitempty"`
	AllowInsecureHTTP bool          `json:"allow_insecure_http,omitempty"`
}

// Check is why Keycloak protection cannot start, or nil. It is only checked
// for the HTTP server, so the other modes are not stopped by these settings.
func (k KeycloakConfig) Check() error {
	if k.Enabled && (strings.TrimSpace(k.CertificateURL) == "" || strings.TrimSpace(k.Issuer) == "" || strings.TrimSpace(k.ClientID) == "") {
		return errors.New("KEYCLOAK_CERTIFICATE_URL, KEYCLOAK_ISSUER, and KEYCLOAK_CLIENT_ID are required when Keycloak authentication is enabled")
	}
	return nil
}

// Default returns conservative, resource-efficient defaults tuned for local GGUF models.
func Default() Config {
	return Config{
		LlamaURL:           "http://127.0.0.1:8080",
		LlamaAPIKey:        "",
		Model:              "local",
		WorkspaceRoot:      ".",
		WorkspaceMode:      "local",
		ServerHost:         "0.0.0.0",
		ServerPort:         8080,
		APIKey:             "",
		MaxMicroTasks:      40,
		MaxStepsPerTask:    16,
		TaskContextTokens:  16384,
		TotalRunTokens:     262144,
		MaxToolOutputBytes: 8 * 1024,
		LLMTimeout:         45 * time.Second,
		ToolTimeout:        10 * time.Second,
		Temperature:        0.1,
		AllowWrite:         false,
		AllowRemoteLLM:     false,
		MaxRetries:         2,
	}
}

// LoadFromEnv starts from Default(), loads optional config file, and applies environment overrides.
func LoadFromEnv() (Config, error) {
	cfg := Default()

	// Load file config from ~/.config/minig/config.json if present
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		cfgPath := filepath.Join(home, ".config", "minig", "config.json")
		if data, err := os.ReadFile(cfgPath); err == nil {
			_ = json.Unmarshal(data, &cfg)
			var keys map[string]json.RawMessage
			if json.Unmarshal(data, &keys) == nil {
				_, cfg.WorkspaceModeChosen = keys["workspace_mode"]
			}
		}
	}

	// Environment variable overrides: LLAMA_CPP_* and MINIG_*
	if v := strings.TrimSpace(os.Getenv("LLAMA_CPP_URL")); v != "" {
		cfg.LlamaURL = v
	}
	if v := strings.TrimSpace(os.Getenv("MINIG_LLAMA_URL")); v != "" {
		cfg.LlamaURL = v
	}

	if v := strings.TrimSpace(os.Getenv("LLAMA_CPP_API_KEY")); v != "" {
		cfg.LlamaAPIKey = v
	}
	if v := strings.TrimSpace(os.Getenv("MINIG_LLAMA_API_KEY")); v != "" {
		cfg.LlamaAPIKey = v
	}

	if v := strings.TrimSpace(os.Getenv("LLAMA_CPP_MODEL")); v != "" {
		cfg.Model = v
	}
	if v := strings.TrimSpace(os.Getenv("MINIG_MODEL")); v != "" {
		cfg.Model = v
	}

	if v := strings.TrimSpace(os.Getenv("MINIG_WORKSPACE")); v != "" {
		cfg.WorkspaceRoot = v
	}
	if v := strings.TrimSpace(os.Getenv("MINIG_WORKSPACE_MODE")); v != "" {
		cfg.WorkspaceMode = v
		cfg.WorkspaceModeChosen = true
	}

	if v := strings.TrimSpace(os.Getenv("MINIG_API_KEY")); v != "" {
		cfg.APIKey = v
	}

	if v, ok := os.LookupEnv("MINIG_CORS_ORIGINS"); ok {
		cfg.CORSOrigins = nil
		for _, o := range strings.Split(v, ",") {
			if o = strings.TrimSpace(o); o != "" {
				cfg.CORSOrigins = append(cfg.CORSOrigins, o)
			}
		}
	}

	if raw := strings.TrimSpace(os.Getenv("MINIG_AUTH_ENABLED")); raw != "" {
		v, err := strconv.ParseBool(raw)
		if err != nil {
			return Config{}, fmt.Errorf("MINIG_AUTH_ENABLED must be a boolean: %w", err)
		}
		cfg.AuthEnabled = &v
	}

	if err := loadKeycloak(&cfg.Keycloak); err != nil {
		return Config{}, err
	}

	if v := strings.TrimSpace(os.Getenv("MINIG_SERVER_HOST")); v != "" {
		cfg.ServerHost = v
	}
	var err error
	if cfg.ServerPort, err = envInt("MINIG_SERVER_PORT", cfg.ServerPort); err != nil {
		return Config{}, err
	}

	if v := strings.TrimSpace(os.Getenv("MINIG_MCP_SERVERS")); v != "" {
		for item := range strings.SplitSeq(v, ";") {
			if trimmed := strings.TrimSpace(item); trimmed != "" {
				cfg.MCPServers = append(cfg.MCPServers, trimmed)
			}
		}
	}

	if cfg.MaxMicroTasks, err = envInt("MINIG_MAX_MICRO_TASKS", cfg.MaxMicroTasks); err != nil {
		return Config{}, err
	}
	if cfg.MaxStepsPerTask, err = envInt("MINIG_MAX_STEPS_PER_TASK", cfg.MaxStepsPerTask); err != nil {
		return Config{}, err
	}
	if cfg.MaxAuthorPasses, err = envInt("MINIG_MAX_AUTHOR_PASSES", cfg.MaxAuthorPasses); err != nil {
		return Config{}, err
	}
	if cfg.TaskContextTokens, err = envInt("MINIG_TASK_CONTEXT_TOKENS", cfg.TaskContextTokens); err != nil {
		return Config{}, err
	}
	if cfg.TotalRunTokens, err = envInt("MINIG_TOTAL_RUN_TOKENS", cfg.TotalRunTokens); err != nil {
		return Config{}, err
	}
	if cfg.MaxToolOutputBytes, err = envInt("MINIG_MAX_TOOL_OUTPUT_BYTES", cfg.MaxToolOutputBytes); err != nil {
		return Config{}, err
	}
	if cfg.LLMTimeout, err = envDuration("MINIG_LLM_TIMEOUT", cfg.LLMTimeout); err != nil {
		return Config{}, err
	}
	if cfg.ToolTimeout, err = envDuration("MINIG_TOOL_TIMEOUT", cfg.ToolTimeout); err != nil {
		return Config{}, err
	}
	if cfg.AllowWrite, err = envBool("MINIG_ALLOW_WRITE", cfg.AllowWrite); err != nil {
		return Config{}, err
	}
	if cfg.AllowRemoteLLM, err = envBool("MINIG_ALLOW_REMOTE_LLM", cfg.AllowRemoteLLM); err != nil {
		return Config{}, err
	}
	if cfg.MaxRetries, err = envInt("MINIG_MAX_RETRIES", cfg.MaxRetries); err != nil {
		return Config{}, err
	}

	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// Validate verifies bounds and normalizes URL/path fields.
func (c *Config) Validate() error {
	normalizedURL, err := validateLlamaURL(c.LlamaURL, c.AllowRemoteLLM)
	if err != nil {
		return err
	}
	c.LlamaURL = normalizedURL

	if strings.TrimSpace(c.Model) == "" {
		return errors.New("model must not be empty")
	}

	if strings.TrimSpace(c.WorkspaceMode) == "" {
		c.WorkspaceMode = "local"
	}
	c.WorkspaceMode = strings.ToLower(strings.TrimSpace(c.WorkspaceMode))
	switch c.WorkspaceMode {
	case "none", "ephemeral", "local":
		// valid
	default:
		return fmt.Errorf("invalid workspace mode %q: expected 'none', 'ephemeral', or 'local'", c.WorkspaceMode)
	}

	if c.WorkspaceMode != "none" {
		if strings.TrimSpace(c.WorkspaceRoot) == "" {
			return errors.New("workspace root must not be empty when workspace mode is not none")
		}
		absRoot, err := filepath.Abs(c.WorkspaceRoot)
		if err != nil {
			return fmt.Errorf("resolve workspace root: %w", err)
		}
		c.WorkspaceRoot = absRoot
	}

	if c.MaxMicroTasks < 1 || c.MaxMicroTasks > 80 {
		return fmt.Errorf("max micro-tasks must be between 1 and 80, got %d", c.MaxMicroTasks)
	}
	if c.MaxStepsPerTask < 1 || c.MaxStepsPerTask > 48 {
		return fmt.Errorf("max steps per task must be between 1 and 48, got %d", c.MaxStepsPerTask)
	}
	if c.TaskContextTokens < 256 {
		return fmt.Errorf("task context tokens must be at least 256, got %d", c.TaskContextTokens)
	}
	if c.TotalRunTokens < c.TaskContextTokens {
		return fmt.Errorf("total run tokens (%d) must be >= task context tokens (%d)", c.TotalRunTokens, c.TaskContextTokens)
	}
	if c.MaxToolOutputBytes < 256 || c.MaxToolOutputBytes > 1<<20 {
		return fmt.Errorf("max tool output bytes must be between 256 and 1048576, got %d", c.MaxToolOutputBytes)
	}
	if c.LLMTimeout <= 0 {
		return errors.New("LLM timeout must be greater than zero")
	}
	if c.ToolTimeout <= 0 {
		return errors.New("tool timeout must be greater than zero")
	}
	if c.Temperature < 0 || c.Temperature > 2 {
		return fmt.Errorf("temperature must be between 0 and 2, got %v", c.Temperature)
	}
	if c.MaxCompletionTokens != 0 && (c.MaxCompletionTokens < 16 || c.MaxCompletionTokens > 4096) {
		return fmt.Errorf("max completion tokens must be 0 or between 16 and 4096, got %d", c.MaxCompletionTokens)
	}
	if c.MaxRetries < 0 || c.MaxRetries > 5 {
		return fmt.Errorf("max retries must be between 0 and 5, got %d", c.MaxRetries)
	}
	for i, o := range c.CORSOrigins {
		origin, err := normalizeOrigin(o)
		if err != nil {
			return err
		}
		c.CORSOrigins[i] = origin
	}
	return nil
}

// normalizeOrigin checks a CORS origin: "*" or scheme://host[:port] with
// nothing after it, as browsers send it in the Origin header.
func normalizeOrigin(raw string) (string, error) {
	raw = strings.TrimRight(strings.TrimSpace(raw), "/")
	if raw == "*" {
		return raw, nil
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("CORS origin %q must be * or scheme://host[:port], such as http://localhost:3000", raw)
	}
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host), nil
}

func validateLlamaURL(raw string, allowRemote bool) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", fmt.Errorf("parse llama URL: %w", err)
	}
	if (parsed.Scheme != "http" && parsed.Scheme != "https") ||
		parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", errors.New("llama URL must be http/https with a host and no credentials, query, or fragment")
	}
	if !allowRemote {
		host := parsed.Hostname()
		if !strings.EqualFold(host, "localhost") {
			ip := net.ParseIP(host)
			if ip == nil || !ip.IsLoopback() {
				return "", errors.New("llama URL must use localhost or a loopback IP unless AllowRemoteLLM is enabled")
			}
		}
	}
	parsed.Path = strings.TrimRight(parsed.Path, "/")
	return strings.TrimRight(parsed.String(), "/"), nil
}

// loadKeycloak reads the KEYCLOAK_* variables db-introspect uses. Setting
// the certificate URL turns protection on unless KEYCLOAK_ENABLED says no.
func loadKeycloak(k *KeycloakConfig) error {
	for name, field := range map[string]*string{
		"KEYCLOAK_CERTIFICATE_URL": &k.CertificateURL,
		"KEYCLOAK_ISSUER":          &k.Issuer,
		"KEYCLOAK_CLIENT_ID":       &k.ClientID,
		"KEYCLOAK_REQUIRED_ROLE":   &k.RequiredRole,
	} {
		if v := strings.TrimSpace(os.Getenv(name)); v != "" {
			*field = v
		}
	}
	_, explicit := os.LookupEnv("KEYCLOAK_ENABLED")
	if strings.TrimSpace(os.Getenv("KEYCLOAK_CERTIFICATE_URL")) != "" && !explicit {
		k.Enabled = true
	}
	var err error
	if k.Enabled, err = envBool("KEYCLOAK_ENABLED", k.Enabled); err != nil {
		return err
	}
	if k.AllowInsecureHTTP, err = envBool("KEYCLOAK_ALLOW_INSECURE_HTTP", k.AllowInsecureHTTP); err != nil {
		return err
	}
	if k.JWKSRefresh, err = envDuration("KEYCLOAK_JWKS_REFRESH_INTERVAL", k.JWKSRefresh); err != nil {
		return err
	}
	return nil
}

// AuthOff reports whether authorization of the HTTP API is switched off
// (auth_enabled / MINIG_AUTH_ENABLED = false).
func (c Config) AuthOff() bool {
	return c.AuthEnabled != nil && !*c.AuthEnabled
}

// CheckAuth is why serve cannot start with the authorization settings, or
// nil: auth switched on explicitly needs an API key or Keycloak.
func (c Config) CheckAuth() error {
	if c.AuthEnabled != nil && *c.AuthEnabled && strings.TrimSpace(c.APIKey) == "" && !c.Keycloak.Enabled {
		return errors.New("authorization is enabled (MINIG_AUTH_ENABLED / auth_enabled) but neither MINIG_API_KEY nor Keycloak (KEYCLOAK_CERTIFICATE_URL) is set")
	}
	return nil
}

func envInt(key string, fallback int) (int, error) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback, nil
	}
	val, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("%s must be an integer: %w", key, err)
	}
	return val, nil
}

func envDuration(key string, fallback time.Duration) (time.Duration, error) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback, nil
	}
	val, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("%s must be a valid duration: %w", key, err)
	}
	return val, nil
}

func envBool(key string, fallback bool) (bool, error) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback, nil
	}
	val, err := strconv.ParseBool(raw)
	if err != nil {
		return false, fmt.Errorf("%s must be a boolean: %w", key, err)
	}
	return val, nil
}
