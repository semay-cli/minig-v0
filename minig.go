// Package minig is the minig local agent as a Go library: the same HTTP API,
// editor (ACP) and MCP servers, and agent runs as the minig binary, built
// into your own program.
//
// Install:
//
//	go get github.com/semay-cli/minig-v0
//
// The whole command line in your binary (minig serve, acp, mcp, goals):
//
//	func main() { minig.Main() }
//
// The HTTP API as a service you control:
//
//	cfg, err := minig.LoadConfig() // defaults, ~/.config/minig/config.json, env
//	if err != nil { log.Fatal(err) }
//	srv, err := minig.NewServer(ctx, cfg,
//		minig.WithAddr("127.0.0.1", 8090),
//		minig.WithWorkspace("/home/me/projects"),
//		minig.WithAPIKey(os.Getenv("MINIG_API_KEY")),
//	)
//	if err != nil { log.Fatal(err) }
//	defer srv.Close()
//	log.Fatal(srv.ListenAndServe(ctx))
//
// Settings that are not fields of Config (the database service, GitLab,
// LGTM, TLS, debug output) are read from the environment, as for the
// binary. Set them in the process environment or with WithEnv.
package minig

import (
	"io"
	"os"
	"runtime/debug"
	"strings"

	"github.com/semay-cli/minig-v0/internal/agent"
	"github.com/semay-cli/minig-v0/internal/budget"
	"github.com/semay-cli/minig-v0/internal/checkpoint"
	"github.com/semay-cli/minig-v0/internal/config"
)

// ModulePath is the import path of this module.
const ModulePath = "github.com/semay-cli/minig-v0"

const fallbackVersion = "v0.1.0"

// Config holds every setting the agent and its servers use. Start from
// DefaultConfig or LoadConfig, then change fields or pass Options.
type Config = config.Config

// KeycloakConfig is the realm and client whose OAuth2 tokens the HTTP API
// accepts (Config.Keycloak).
type KeycloakConfig = config.KeycloakConfig

// Result is the outcome of an agent run.
type Result = agent.RunResult

// TaskResult is one step of a run (Result.Tasks).
type TaskResult = agent.TaskResult

// ToolTraceItem is one tool call of a run (Result.ToolTrace).
type ToolTraceItem = agent.ToolTraceItem

// Stats are the token and tool-call counts of a run (Result.Stats).
type Stats = budget.Stats

// Verification is the check of a run that changed files (Result.Verification).
type Verification = checkpoint.Verification

// Event is a progress event of a run (WithObserver).
type Event = agent.Event

// EventKind names the kind of an Event.
type EventKind = agent.EventKind

// Event kinds.
const (
	EventPlanReady    = agent.EventPlanReady
	EventTaskStart    = agent.EventTaskStart
	EventToolCall     = agent.EventToolCall
	EventToolResult   = agent.EventToolResult
	EventToken        = agent.EventToken
	EventTaskDone     = agent.EventTaskDone
	EventSynthesizing = agent.EventSynthesizing
	EventError        = agent.EventError
)

// DefaultConfig returns the built-in defaults, without reading the config
// file or the environment.
func DefaultConfig() Config { return config.Default() }

// LoadConfig returns the defaults, overridden by ~/.config/minig/config.json
// and then by the LLAMA_CPP_*, MINIG_* and KEYCLOAK_* environment variables,
// as the binary reads them.
func LoadConfig() (Config, error) { return config.LoadFromEnv() }

// Version is the version of minig in this build: the module version when
// minig is a dependency, or the version the binary was built at.
func Version() string {
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return fallbackVersion
	}
	usable := func(v string) bool { return v != "" && v != "(devel)" }
	if bi.Main.Path == ModulePath && usable(bi.Main.Version) {
		return bi.Main.Version
	}
	for _, d := range bi.Deps {
		if d.Path != ModulePath {
			continue
		}
		if d.Replace != nil {
			if usable(d.Replace.Version) {
				return d.Replace.Version
			}
			return fallbackVersion + " (local " + d.Replace.Path + ")"
		}
		if usable(d.Version) {
			return d.Version
		}
	}
	return fallbackVersion
}

// Option changes the Config, or how a server or run is set up.
type Option func(*options)

type options struct {
	cfg          *Config
	env          map[string]string
	logOut       io.Writer
	accessLog    io.Writer
	accessLogSet bool
	observer     func(Event)
}

func applyOptions(cfg *Config, opts []Option) (*options, error) {
	o := &options{cfg: cfg, logOut: os.Stderr}
	for _, opt := range opts {
		if opt != nil {
			opt(o)
		}
	}
	for k, v := range o.env {
		if err := os.Setenv(k, v); err != nil {
			return nil, err
		}
	}
	return o, nil
}

// WithLlamaURL sets the llama.cpp server (LLAMA_CPP_URL).
func WithLlamaURL(url string) Option { return func(o *options) { o.cfg.LlamaURL = url } }

// WithLlamaAPIKey sets the llama.cpp API key (LLAMA_CPP_API_KEY).
func WithLlamaAPIKey(key string) Option { return func(o *options) { o.cfg.LlamaAPIKey = key } }

// WithModel sets the model name sent to llama.cpp (LLAMA_CPP_MODEL).
func WithModel(model string) Option { return func(o *options) { o.cfg.Model = model } }

// WithWorkspace makes root the projects folder, in local mode: the agent
// reads (and with WithAllowWrite, builds) projects inside it, and HTTP
// requests may pick any folder inside it with "workspace".
func WithWorkspace(root string) Option {
	return func(o *options) {
		o.cfg.WorkspaceRoot = root
		o.cfg.WorkspaceMode = "local"
		o.cfg.WorkspaceModeChosen = true
	}
}

// WithWorkspaceMode sets the mode: "local" (a projects folder), "none" (no
// project files), or "ephemeral" (a temporary folder per run).
func WithWorkspaceMode(mode string) Option {
	return func(o *options) {
		o.cfg.WorkspaceMode = mode
		o.cfg.WorkspaceModeChosen = true
	}
}

// WithAllowWrite lets the agent write files in the workspace.
func WithAllowWrite(allow bool) Option { return func(o *options) { o.cfg.AllowWrite = allow } }

// WithAddr sets where Server.ListenAndServe listens.
func WithAddr(host string, port int) Option {
	return func(o *options) {
		o.cfg.ServerHost = host
		o.cfg.ServerPort = port
	}
}

// WithAPIKey sets the static key HTTP callers send as a Bearer token.
func WithAPIKey(key string) Option { return func(o *options) { o.cfg.APIKey = strings.TrimSpace(key) } }

// WithAuth switches the HTTP API's authorization as a whole (auth_enabled):
// false accepts every request even when a key or Keycloak is set; true
// makes NewServer fail when neither is set.
func WithAuth(enabled bool) Option {
	return func(o *options) {
		v := enabled
		o.cfg.AuthEnabled = &v
	}
}

// WithKeycloak protects the HTTP API with OAuth2 tokens from a Keycloak
// realm. k.Enabled is set to true.
func WithKeycloak(k KeycloakConfig) Option {
	return func(o *options) {
		k.Enabled = true
		o.cfg.Keycloak = k
	}
}

// WithCORSOrigins lets these browser origins (such as
// http://localhost:3000) call the HTTP API directly.
func WithCORSOrigins(origins ...string) Option {
	return func(o *options) { o.cfg.CORSOrigins = append([]string(nil), origins...) }
}

// WithMCPServers adds external stdio MCP servers, as name='command args'.
func WithMCPServers(specs ...string) Option {
	return func(o *options) { o.cfg.MCPServers = append(o.cfg.MCPServers, specs...) }
}

// WithEnv sets environment variables before the server or run is built,
// for the settings that are read from the environment only, such as
// MINIG_DB_GRAPHQL_URL, MINIG_DB_GRAPHQL_CLIENT_ID, MINIG_GITLAB_URL or
// MINIG_TLS_CA_FILE. They are set for the whole process.
func WithEnv(vars map[string]string) Option {
	return func(o *options) {
		if o.env == nil {
			o.env = make(map[string]string, len(vars))
		}
		for k, v := range vars {
			o.env[k] = v
		}
	}
}

// WithLogOutput sets where the server writes its startup, warning and
// request lines (default os.Stderr). Debug output (MINIG_DEBUG_*) and TLS
// warnings still go to os.Stderr.
func WithLogOutput(w io.Writer) Option { return func(o *options) { o.logOut = w } }

// WithAccessLog sets where the one-line-per-request log goes; nil turns it
// off. Without it, the log goes to the log output unless
// MINIG_ACCESS_LOG=false.
func WithAccessLog(w io.Writer) Option {
	return func(o *options) {
		o.accessLog = w
		o.accessLogSet = true
	}
}

// WithObserver receives the progress events of RunGoal.
func WithObserver(fn func(Event)) Option { return func(o *options) { o.observer = fn } }
