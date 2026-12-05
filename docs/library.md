# minig as a Go package

minig can be installed with `go get` and compiled into another Go project, the same way as [`github.com/semay-cli/flyway`](https://github.com/semay-cli/flyway). Your binary then contains all of minig: the HTTP API, the editor (ACP) and MCP servers, the tools, Keycloak, client credentials, TLS settings and the request log.

```go
import "github.com/semay-cli/minig-v0" // package minig
```

| You want | Use |
|---|---|
| The `minig` binary, built in your repository | [`minig.Main()`](#1-the-whole-minig-binary-in-your-repository) |
| The HTTP API as a service you start, on its own port or inside your own server | [`minig.NewServer`](#2-the-http-api-in-your-own-service) |
| One agent run from Go code | [`minig.RunGoal`](#3-agent-runs-from-code) |
| The editor or MCP server on your own streams | [`minig.ServeACP`, `minig.ServeMCP`](#4-acp-and-mcp) |

The package has **no dependencies** besides the Go standard library. A build needs only this module.

---

## 0. Getting the package

### Requirements

- **Go 1.27.4 or newer**, the version in minig's `go.mod`. With an older Go, `go` tries to download a newer toolchain. Where that is blocked, the build stops with `go.mod requires go >= 1.27.4`. Install Go 1.27.4+ first, and set `GOTOOLCHAIN=local` so `go` never tries to download one.
- llama.cpp, and whatever services you use (db-introspect, Keycloak), exactly as for the binary.

### Publish a version (in this repository)

Consumers ask for a tagged version:

```bash
git tag v0.1.0
git push origin v0.1.0
```

Tags `v0.x.y` and `v1.x.y` work with the current module path. A `v2.0.0` or later would need the module path changed to `github.com/semay-cli/minig-v0/v2`.

### Install it in your repository

**a) Through the company's Go proxy** (Artifactory, Nexus, Athens, or similar), or with direct access to GitHub:

```bash
go get github.com/semay-cli/minig-v0@v0.1.0
```

If your company uses its own proxy, it is usually already in `GOPROXY`. Check with `go env GOPROXY`.

**b) The GitHub repository is private.** `go` must then fetch it with git, not through a public proxy or the public checksum database:

```bash
go env -w GOPRIVATE=github.com/semay-cli/*
# git must be able to clone it: a credential helper, ~/.netrc, or SSH:
git config --global url."git@github.com:".insteadOf "https://github.com/"
go get github.com/semay-cli/minig-v0@v0.1.0
```

`GOPRIVATE` also turns off the public checksum check for these modules, so nothing about them is sent to `sum.golang.org`.

**c) No access at all from the build machine.** Bring the source in once (a git mirror inside the company, or a copied folder), then point at it:

```go
// go.mod of your repository
require github.com/semay-cli/minig-v0 v0.1.0

replace github.com/semay-cli/minig-v0 => ../minig-v0
```

Or vendor it, so the source sits in your repository and every later build is offline:

```bash
go mod vendor            # copies minig into ./vendor
git add vendor
go build -mod=vendor ./...
```

Since minig has no dependencies of its own, the vendor folder holds only minig.

---

## 1. The whole minig binary in your repository

```go
// cmd/minig/main.go in your repository
package main

import "github.com/semay-cli/minig-v0"

func main() { minig.Main() }
```

```bash
go build -o bin/minig ./cmd/minig
bin/minig --version          # minig v0.1.0
bin/minig serve              # same settings, flags and behaviour as before
```

This works exactly like minig's own binary: `serve`, `acp`, `mcp`, `minig "<goal>"`, every flag, `~/.config/minig/config.json`, and the environment. Everything in [running-as-a-service.md](./running-as-a-service.md) applies unchanged. Point `MINIG_BIN` (for `minig-serve.sh` and `minigctl`) or `ExecStart` (systemd) at your binary. In Zed, use your binary as `"command"`.

`minig.RunCLI(ctx, args, stdin, stdout, stderr)` does the same without `os.Args` and `os.Exit`, if you want to choose the arguments yourself.

---

## 2. The HTTP API in your own service

```go
package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/semay-cli/minig-v0"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cfg, err := minig.LoadConfig() // defaults, then ~/.config/minig/config.json, then env
	if err != nil {
		log.Fatal(err)
	}
	srv, err := minig.NewServer(ctx, cfg,
		minig.WithAddr("127.0.0.1", 8090),
		minig.WithWorkspace("/home/me/projects"),
		minig.WithAllowWrite(true),
		minig.WithAPIKey(os.Getenv("MINIG_API_KEY")),
	)
	if err != nil {
		log.Fatal(err)
	}
	defer srv.Close()

	if err := srv.ListenAndServe(ctx); err != nil { // returns after Ctrl-C, once shut down
		log.Fatal(err)
	}
}
```

The routes, the streaming, sessions, CORS, authorization and the request log are the same as for `minig serve`. [nextjs-frontend.md](./nextjs-frontend.md) and [client-integration.md](./client-integration.md) apply as they are.

### Inside a server you already have

`srv.Handler()` is an `http.Handler` serving `/v1/...`. Mount it under a prefix:

```go
mux := http.NewServeMux()
mux.HandleFunc("/api/orders", ordersHandler)                       // your routes
mux.Handle("/minig/", http.StripPrefix("/minig", srv.Handler()))   // POST /minig/v1/agent/stream
log.Fatal(http.ListenAndServe("127.0.0.1:8090", mux))
```

minig still checks its own key or token on these routes, and `/minig/v1/health` stays public. If your server already authenticates callers in front of this handler, `minig.WithAuth(false)` turns minig's own check off.

Do not wrap the handler in middleware that buffers responses or sets a short write timeout, such as `http.Server{WriteTimeout: …}` or a gzip handler. The stream sends events for minutes. `http.Server{ReadHeaderTimeout: …}` is fine.

### Where the settings come from

| Start from | Contains |
|---|---|
| `minig.DefaultConfig()` | The built-in defaults only |
| `minig.LoadConfig()` | Defaults, then `~/.config/minig/config.json`, then the `LLAMA_CPP_*`, `MINIG_*` and `KEYCLOAK_*` environment variables, as the binary reads them |

Then you can change `Config` fields directly (`cfg.MaxMicroTasks = 20`), or pass options. Options are applied last, so they win:

| Option | Same as |
|---|---|
| `WithLlamaURL(url)`, `WithLlamaAPIKey(k)`, `WithModel(m)` | `LLAMA_CPP_URL`, `LLAMA_CPP_API_KEY`, `LLAMA_CPP_MODEL` |
| `WithWorkspace(dir)` | `MINIG_WORKSPACE` with `MINIG_WORKSPACE_MODE=local` |
| `WithWorkspaceMode("none" \| "local" \| "ephemeral")` | `MINIG_WORKSPACE_MODE` |
| `WithAllowWrite(true)` | `MINIG_ALLOW_WRITE=true` |
| `WithAddr(host, port)` | `MINIG_SERVER_HOST`, `MINIG_SERVER_PORT` |
| `WithAPIKey(k)` | `MINIG_API_KEY` |
| `WithAuth(false)` / `WithAuth(true)` | `MINIG_AUTH_ENABLED` / `"auth_enabled"` |
| `WithKeycloak(minig.KeycloakConfig{CertificateURL: …, Issuer: …, ClientID: …})` | `KEYCLOAK_*` |
| `WithCORSOrigins("http://localhost:3000")` | `MINIG_CORS_ORIGINS` |
| `WithMCPServers("pg='npx …'")` | `--mcp` |
| `WithEnv(map[string]string{…})` | Settings that exist only as environment variables, see below |
| `WithLogOutput(w)` | Where startup, warning and request lines go (default stderr) |
| `WithAccessLog(w)` / `WithAccessLog(nil)` | The request log's destination / off (`MINIG_ACCESS_LOG=false`) |

**As with `minig serve`, the server has no project files unless a workspace mode was chosen**, by `WithWorkspace`, `WithWorkspaceMode`, `"workspace_mode"` in the config file, or `MINIG_WORKSPACE_MODE`. `srv.Config()` shows what it runs with.

**Settings read from the environment only.** The database service (`MINIG_DB_GRAPHQL_*`, including the Keycloak client), GitLab, LGTM, the TLS settings (`*_TLS_CA_FILE`, `*_TLS_INSECURE_SKIP_VERIFY`), `MINIG_DEBUG_*` and `MINIG_ACCESS_LOG` are not `Config` fields. Set them in the service's environment (systemd `EnvironmentFile`, Docker `--env-file`), or in code:

```go
minig.NewServer(ctx, cfg, minig.WithEnv(map[string]string{
	"MINIG_DB_GRAPHQL_URL":           "https://db-introspect.internal",
	"MINIG_DB_GRAPHQL_TOKEN_URL":     "https://keycloak.internal/realms/r/protocol/openid-connect/token",
	"MINIG_DB_GRAPHQL_CLIENT_ID":     "minig",
	"MINIG_DB_GRAPHQL_CLIENT_SECRET": secretFromYourVault,
	"MINIG_TLS_CA_FILE":              "/etc/ssl/company-ca.pem",
}))
```

`WithEnv` sets them for the whole process, before the server is built. It does not change a `Config` you already loaded: use options or fields for those.

---

## 3. Agent runs from code

```go
res, err := minig.RunGoal(ctx, minig.DefaultConfig(), "What is this project about?",
	minig.WithWorkspace("/home/me/projects/pg-v1"),
	minig.WithObserver(func(ev minig.Event) {
		if ev.Kind == minig.EventTaskStart {
			log.Printf("step %d/%d: %s", ev.TaskIndex, ev.TaskTotal, ev.Message)
		}
	}),
)
if err != nil {
	log.Fatal(err)
}
fmt.Println(res.Status, res.Answer) // also res.Tasks, res.ToolTrace, res.Stats
```

This is `minig "<goal>"` without the terminal output. With `WithAllowWrite(true)` in local mode, the agent may change files in the workspace and keeps its history and plans in the project's `.minig/` folder, so a later run, Zed or the HTTP API can continue them. A question for the database only needs `minig.WithWorkspaceMode("none")`.

---

## 4. ACP and MCP

```go
minig.ServeACP(ctx, cfg, os.Stdin, os.Stdout) // as minig acp, for an editor
minig.ServeMCP(ctx, cfg, os.Stdin, os.Stdout) // as minig mcp, minig's tools for another agent
```

The `minig acp` and `minig mcp` commands turn writes on by default, unless `MINIG_ALLOW_WRITE` or `--write` says otherwise. These functions use `cfg.AllowWrite` as given, so set `WithAllowWrite(true)` if you want the same.

---

## 5. Things to know

- **One process, shared settings.** Environment variables, TLS transports and Keycloak token caches are shared across the whole process, as in the binary. Several `Server`s in one process work, but they share these (and the agent's scratchpad, by session id), so one per process is simpler.
- **Output on stderr.** Debug output (`MINIG_DEBUG_PLAN`, `MINIG_DEBUG_WORKER`) and certificate warnings go to `os.Stderr`, whatever `WithLogOutput` says.
- **The agent runs as your service's user.** It reads and, with writes on, builds projects in the workspace and runs their commands. Keep authorization on (a key, Keycloak, or your own gateway), and the address on `127.0.0.1` unless something else must reach it.
- **Close.** `srv.Close()` stops external MCP servers and releases the tools. Call it after `ListenAndServe` or `Serve` has returned.
- **Version.** `minig.Version()` returns the module version your build uses, such as `v0.1.0`, which helps with support questions. `--version` prints the same.

## 6. API at a glance

```go
func Main()
func RunCLI(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error

type Config = config.Config                 // all fields of config.json
type KeycloakConfig = config.KeycloakConfig
func DefaultConfig() Config
func LoadConfig() (Config, error)

func NewServer(ctx context.Context, cfg Config, opts ...Option) (*Server, error)
func (s *Server) Handler() http.Handler
func (s *Server) ListenAndServe(ctx context.Context) error
func (s *Server) Serve(ctx context.Context, ln net.Listener) error
func (s *Server) Config() Config
func (s *Server) Close() error

func RunGoal(ctx context.Context, cfg Config, goal string, opts ...Option) (Result, error)
func ServeACP(ctx context.Context, cfg Config, in io.Reader, out io.Writer, opts ...Option) error
func ServeMCP(ctx context.Context, cfg Config, in io.Reader, out io.Writer, opts ...Option) error

type Result, TaskResult, ToolTraceItem, Stats, Verification, Event, EventKind
func Version() string
```

`go doc github.com/semay-cli/minig-v0` shows the same with descriptions, and `example_test.go` has examples that are compiled with the tests.
