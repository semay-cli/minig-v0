package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDefaultConfigIsValid(t *testing.T) {
	cfg := Default()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Default().Validate() failed: %v", err)
	}
	if cfg.LlamaURL != "http://127.0.0.1:8080" {
		t.Errorf("LlamaURL = %q, want http://127.0.0.1:8080", cfg.LlamaURL)
	}
	if cfg.WorkspaceMode != "local" {
		t.Errorf("WorkspaceMode = %q, want local", cfg.WorkspaceMode)
	}
}

func TestValidateRejectsRemoteURLByDefault(t *testing.T) {
	cfg := Default()
	cfg.LlamaURL = "http://192.168.1.50:8080"
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected remote URL to be rejected when AllowRemoteLLM is false")
	}

	cfg.AllowRemoteLLM = true
	if err := cfg.Validate(); err != nil {
		t.Fatalf("expected remote URL to pass when AllowRemoteLLM is true: %v", err)
	}
}

func TestWorkspaceModeValidation(t *testing.T) {
	cfg := Default()
	cfg.WorkspaceMode = "none"
	cfg.WorkspaceRoot = ""
	if err := cfg.Validate(); err != nil {
		t.Fatalf("workspace_mode 'none' should not require workspace root: %v", err)
	}

	cfg.WorkspaceMode = "invalid_mode"
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected error for invalid workspace mode")
	}
}

func TestLoadFromEnvAppliesOverrides(t *testing.T) {
	t.Setenv("LLAMA_CPP_URL", "http://localhost:11434/")
	t.Setenv("LLAMA_CPP_API_KEY", "secret-token")
	t.Setenv("MINIG_MODEL", "qwen3-4b")
	t.Setenv("MINIG_WORKSPACE_MODE", "none")
	t.Setenv("MINIG_API_KEY", "minig-secret")
	t.Setenv("MINIG_SERVER_PORT", "9090")
	t.Setenv("MINIG_MAX_MICRO_TASKS", "8")
	t.Setenv("MINIG_LLM_TIMEOUT", "30s")
	t.Setenv("MINIG_ALLOW_WRITE", "true")

	cfg, err := LoadFromEnv()
	if err != nil {
		t.Fatalf("LoadFromEnv() failed: %v", err)
	}
	if cfg.LlamaURL != "http://localhost:11434" {
		t.Errorf("LlamaURL = %q", cfg.LlamaURL)
	}
	if cfg.LlamaAPIKey != "secret-token" {
		t.Errorf("LlamaAPIKey = %q", cfg.LlamaAPIKey)
	}
	if cfg.APIKey != "minig-secret" {
		t.Errorf("APIKey = %q", cfg.APIKey)
	}
	if cfg.WorkspaceMode != "none" {
		t.Errorf("WorkspaceMode = %q", cfg.WorkspaceMode)
	}
	if cfg.ServerPort != 9090 {
		t.Errorf("ServerPort = %d", cfg.ServerPort)
	}
	if cfg.Model != "qwen3-4b" || cfg.MaxMicroTasks != 8 || cfg.LLMTimeout != 30*time.Second || !cfg.AllowWrite {
		t.Errorf("unexpected config values: %+v", cfg)
	}
}

func TestValidateRejectsInvalidBounds(t *testing.T) {
	cases := []func(*Config){
		func(c *Config) { c.Model = "" },
		func(c *Config) { c.MaxMicroTasks = 0 },
		func(c *Config) { c.TaskContextTokens = 128 },
		func(c *Config) { c.TotalRunTokens = 1024; c.TaskContextTokens = 2048 },
		func(c *Config) { c.Temperature = 2.5 },
	}
	for i, mutate := range cases {
		cfg := Default()
		mutate(&cfg)
		if err := cfg.Validate(); err == nil {
			t.Errorf("case %d: expected validation error", i)
		}
	}
}

func TestKeycloakSettingsUseDBIntrospectNames(t *testing.T) {
	t.Setenv("KEYCLOAK_CERTIFICATE_URL", "https://kc.test/realms/r/protocol/openid-connect/certs")
	t.Setenv("KEYCLOAK_ISSUER", "https://kc.test/realms/r")
	t.Setenv("KEYCLOAK_CLIENT_ID", "minig")
	t.Setenv("KEYCLOAK_JWKS_REFRESH_INTERVAL", "5m")
	cfg, err := LoadFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	k := cfg.Keycloak
	if !k.Enabled || k.ClientID != "minig" || k.JWKSRefresh.Minutes() != 5 || k.Check() != nil {
		t.Fatalf("keycloak = %+v", k)
	}
	t.Setenv("KEYCLOAK_ENABLED", "false")
	if cfg, err = LoadFromEnv(); err != nil || cfg.Keycloak.Enabled {
		t.Fatalf("an explicit false turns it off: %+v %v", cfg.Keycloak, err)
	}
	if (KeycloakConfig{Enabled: true, Issuer: "x"}).Check() == nil {
		t.Fatal("missing settings are an error when enabled")
	}
}

func TestCORSOriginsAreChecked(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("MINIG_CORS_ORIGINS", " http://localhost:3000/ , https://App.Example.com ")
	cfg, err := LoadFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(cfg.CORSOrigins, ",") != "http://localhost:3000,https://app.example.com" {
		t.Fatalf("origins %q", cfg.CORSOrigins)
	}
	for _, bad := range []string{"localhost:3000", "http://localhost:3000/app", "ftp://x.test"} {
		t.Setenv("MINIG_CORS_ORIGINS", bad)
		if _, err := LoadFromEnv(); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestWorkspaceModeFromTheConfigFileIsKept(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("MINIG_WORKSPACE_MODE", "")
	if err := os.MkdirAll(filepath.Join(home, ".config", "minig"), 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(body string) {
		if err := os.WriteFile(filepath.Join(home, ".config", "minig", "config.json"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(`{"workspace_mode":"local","workspace_root":"` + home + `"}`)
	if cfg, err := LoadFromEnv(); err != nil || !cfg.WorkspaceModeChosen || cfg.WorkspaceMode != "local" {
		t.Fatalf("file mode: %+v %v", cfg.WorkspaceMode, err)
	}
	write(`{"model":"local"}`)
	if cfg, err := LoadFromEnv(); err != nil || cfg.WorkspaceModeChosen {
		t.Fatalf("no mode in the file: %v %v", cfg.WorkspaceModeChosen, err)
	}
	t.Setenv("MINIG_WORKSPACE_MODE", "none")
	if cfg, err := LoadFromEnv(); err != nil || !cfg.WorkspaceModeChosen {
		t.Fatalf("env mode: %v %v", cfg.WorkspaceModeChosen, err)
	}
}

func TestAuthEnabledSwitch(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("MINIG_API_KEY", "")
	t.Setenv("KEYCLOAK_CERTIFICATE_URL", "")

	t.Setenv("MINIG_AUTH_ENABLED", "")
	cfg, err := LoadFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AuthEnabled != nil || cfg.AuthOff() || cfg.CheckAuth() != nil {
		t.Fatalf("unset: want automatic, got %v", cfg.AuthEnabled)
	}

	t.Setenv("MINIG_AUTH_ENABLED", "true")
	if cfg, err = LoadFromEnv(); err != nil {
		t.Fatal(err)
	}
	if cfg.CheckAuth() == nil {
		t.Fatal("true without key or Keycloak: want an error")
	}
	cfg.APIKey = "k"
	if cfg.CheckAuth() != nil {
		t.Fatal("true with a key: want no error")
	}

	t.Setenv("MINIG_AUTH_ENABLED", "false")
	t.Setenv("MINIG_API_KEY", "k")
	if cfg, err = LoadFromEnv(); err != nil {
		t.Fatal(err)
	}
	if !cfg.AuthOff() || cfg.CheckAuth() != nil {
		t.Fatal("false: want auth off even with a key set")
	}

	t.Setenv("MINIG_AUTH_ENABLED", "maybe")
	if _, err = LoadFromEnv(); err == nil {
		t.Fatal("bad value: want an error")
	}

	// config.json alone switches it too.
	t.Setenv("MINIG_AUTH_ENABLED", "")
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.MkdirAll(filepath.Join(home, ".config", "minig"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".config", "minig", "config.json"), []byte(`{"auth_enabled": false}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if cfg, err = LoadFromEnv(); err != nil {
		t.Fatal(err)
	}
	if !cfg.AuthOff() {
		t.Fatal("config.json auth_enabled=false: want auth off")
	}
}
