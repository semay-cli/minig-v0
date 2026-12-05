package minig

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/semay-cli/minig-v0/internal/acp"
	"github.com/semay-cli/minig-v0/internal/agent"
	"github.com/semay-cli/minig-v0/internal/command"
	"github.com/semay-cli/minig-v0/internal/config"
	"github.com/semay-cli/minig-v0/internal/llm/llamacpp"
	"github.com/semay-cli/minig-v0/internal/mcpserver"
	"github.com/semay-cli/minig-v0/internal/tool"
	"github.com/semay-cli/minig-v0/internal/ui"
)

// Main runs the minig command line with os.Args, exactly like the minig
// binary: minig serve, minig acp, minig mcp, or minig "<goal>". It stops on
// Ctrl-C or SIGTERM and exits the process with status 1 on an error.
//
// A program that only needs minig as a service can be this small:
//
//	package main
//
//	import "github.com/semay-cli/minig-v0"
//
//	func main() { minig.Main() }
func Main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := RunCLI(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr); err != nil {
		stop()
		fmt.Fprintf(os.Stderr, "minig: %v\n", err)
		os.Exit(1)
	}
}

// RunCLI runs the minig command line with the given arguments (without the
// program name) and streams. Settings come from ~/.config/minig/config.json
// and the environment, then the flags, as for the binary.
func RunCLI(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	return runIO(ctx, args, stdin, stdout, stderr)
}

type multiFlag []string

func (m *multiFlag) String() string { return strings.Join(*m, "; ") }
func (m *multiFlag) Set(v string) error {
	if trimmed := strings.TrimSpace(v); trimmed != "" {
		*m = append(*m, trimmed)
	}
	return nil
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	return runIO(ctx, args, os.Stdin, stdout, stderr)
}

func runIO(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	cfg, err := config.LoadFromEnv()
	if err != nil {
		return err
	}

	cmd, rest := splitCommand(args)

	fs := flag.NewFlagSet("minig", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var (
		healthOnly  bool
		versionFlag bool
		serveMode   bool
		quiet       bool
		jsonOut     bool
	)
	port := cfg.ServerPort

	fs.StringVar(&cfg.LlamaURL, "url", cfg.LlamaURL, "llama.cpp server base URL")
	fs.StringVar(&cfg.Model, "model", cfg.Model, "model identifier")
	fs.StringVar(&cfg.WorkspaceRoot, "workspace", cfg.WorkspaceRoot, "workspace root directory")
	fs.StringVar(&cfg.WorkspaceMode, "workspace-mode", cfg.WorkspaceMode, "workspace mode: local, none, or ephemeral")
	fs.StringVar(&cfg.ServerHost, "host", cfg.ServerHost, "bind address for minig serve")
	fs.IntVar(&cfg.MaxMicroTasks, "max-tasks", cfg.MaxMicroTasks, "maximum micro-tasks per run")
	fs.IntVar(&cfg.MaxStepsPerTask, "max-steps", cfg.MaxStepsPerTask, "maximum reasoning/tool steps per micro-task")
	fs.IntVar(&cfg.TaskContextTokens, "ctx-tokens", cfg.TaskContextTokens, "token budget per isolated micro-task")
	fs.IntVar(&cfg.TotalRunTokens, "total-tokens", cfg.TotalRunTokens, "total token budget across the entire run")
	fs.BoolVar(&cfg.AllowWrite, "write", cfg.AllowWrite, "enable workspace file writes (write_file tool)")
	fs.BoolVar(&cfg.AllowRemoteLLM, "allow-remote", cfg.AllowRemoteLLM, "allow non-loopback llama.cpp server URLs")
	fs.BoolVar(&healthOnly, "health", false, "check llama.cpp server health and exit")
	fs.BoolVar(&versionFlag, "version", false, "print minig version and exit")
	fs.BoolVar(&serveMode, "serve", false, "run as an HTTP REST and SSE API server")
	fs.IntVar(&port, "port", port, "HTTP API server port (default 8080)")
	fs.BoolVar(&quiet, "quiet", false, "suppress micro-task progress output on stderr")
	fs.BoolVar(&jsonOut, "json", false, "emit structured JSON output on stdout")
	mcpSpecs := multiFlag(append([]string(nil), cfg.MCPServers...))
	fs.Var(&mcpSpecs, "mcp", "stdio MCP server spec as name='command args...' (repeatable)")

	fs.Usage = func() {
		fmt.Fprintf(stderr, "Usage:\n  minig [flags] <goal>\n  minig serve [--host 0.0.0.0 --port 8080]\n  minig acp\n  minig mcp\n  minig --serve [--port 8080] [flags]\n\nFlags:\n")
		fs.PrintDefaults()
	}

	if err := fs.Parse(rest); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}

	if versionFlag {
		fmt.Fprintf(stdout, "minig %s\n", Version())
		return nil
	}

	modeFlag, workspaceFlag, writeFlag := visitedFlags(fs)
	if cmd == "serve" && !modeFlag && !cfg.WorkspaceModeChosen && !workspaceFlag {
		cfg.WorkspaceMode = "none"
		cfg.WorkspaceRoot = ""
	}
	if (cmd == "acp" || cmd == "mcp") && !writeFlag && os.Getenv("MINIG_ALLOW_WRITE") == "" {
		cfg.AllowWrite = true
	}
	cfg.ServerPort = port
	if cmd == "" && !workspaceFlag && os.Getenv("MINIG_WORKSPACE") == "" && cfg.WorkspaceMode == "local" {
		// Run from anywhere: a follow-up goal finds the project it belongs to.
		cfg.WorkspaceRoot = agent.ResolveWorkspace(cfg.WorkspaceRoot, strings.Join(fs.Args(), " "))
	}

	if err := cfg.Validate(); err != nil {
		return err
	}

	switch cmd {
	case "mcp":
		reg, cleanup, err := buildToolRegistry(cfg, false)
		if err != nil {
			return err
		}
		defer cleanup()
		closeMCP, err := attachExternalMCP(ctx, cfg, reg, mcpSpecs)
		if err != nil {
			return err
		}
		defer closeMCP()
		return mcpserver.Serve(ctx, reg, stdin, stdout)
	case "":
		if goal := strings.TrimSpace(strings.Join(fs.Args(), " ")); command.IsSlash(goal) && !command.NeedsEngine(goal) {
			return runSlash(ctx, cfg, mcpSpecs, goal, stdout)
		}
	case "acp":
		client, err := llamacpp.NewClientWithAuth(cfg.LlamaURL, cfg.LlamaAPIKey, cfg.LLMTimeout, cfg.AllowRemoteLLM)
		if err != nil {
			return err
		}
		defer client.Close()
		return acp.New(cfg, client, stdin, stdout).Serve(ctx)
	}

	if cmd == "serve" || serveMode {
		if healthOnly {
			return checkHealth(ctx, cfg, stdout)
		}
		// The mode decided above is final; NewServer keeps it.
		cfg.WorkspaceModeChosen = true
		cfg.MCPServers = mcpSpecs
		srv, err := NewServer(ctx, cfg, WithLogOutput(stderr))
		if err != nil {
			return err
		}
		defer srv.Close()
		return srv.ListenAndServe(ctx)
	}

	client, err := llamacpp.NewClientWithAuth(cfg.LlamaURL, cfg.LlamaAPIKey, cfg.LLMTimeout, cfg.AllowRemoteLLM)
	if err != nil {
		return err
	}
	defer client.Close()

	if healthOnly {
		if err := client.CheckHealth(ctx); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "healthy (%s)\n", cfg.LlamaURL)
		return nil
	}

	reg, cleanup, err := buildToolRegistry(cfg, false)
	if err != nil {
		return err
	}
	defer cleanup()
	closeMCP, err := attachExternalMCP(ctx, cfg, reg, mcpSpecs)
	if err != nil {
		return err
	}
	defer closeMCP()

	goal := strings.TrimSpace(strings.Join(fs.Args(), " "))
	if goal == "" {
		return errors.New("goal is required (example: minig \"summarize the Go files in this repo\")")
	}

	renderer := ui.NewRenderer(stdout, stderr, quiet, jsonOut)
	eng, err := agent.NewEngine(cfg, client, reg, renderer)
	if err != nil {
		return err
	}

	res, err := eng.Run(ctx, goal)
	if err != nil {
		return err
	}
	return renderer.RenderResult(res)
}

func checkHealth(ctx context.Context, cfg config.Config, stdout io.Writer) error {
	client, err := llamacpp.NewClientWithAuth(cfg.LlamaURL, cfg.LlamaAPIKey, cfg.LLMTimeout, cfg.AllowRemoteLLM)
	if err != nil {
		return err
	}
	defer client.Close()
	if err := client.CheckHealth(ctx); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "healthy (%s)\n", cfg.LlamaURL)
	return nil
}

func runSlash(ctx context.Context, cfg config.Config, mcpSpecs []string, goal string, stdout io.Writer) error {
	reg, cleanup, err := buildToolRegistry(cfg, false)
	if err != nil {
		return err
	}
	defer cleanup()
	closeMCP, err := attachExternalMCP(ctx, cfg, reg, mcpSpecs)
	if err != nil {
		return err
	}
	defer closeMCP()
	fmt.Fprintln(stdout, command.Execute(goal, commandEnv(cfg, reg)))
	return nil
}

func commandEnv(cfg config.Config, reg *tool.Registry) command.Env {
	tools := reg.MCPDescriptors()
	listed := make([]command.Tool, 0, len(tools))
	for _, item := range tools {
		listed = append(listed, command.Tool{Name: item.Name, Description: item.Description, Schema: item.InputSchema})
	}
	return command.Env{
		Workspace: cfg.WorkspaceRoot,
		Model:     cfg.Model,
		LlamaURL:  cfg.LlamaURL,
		Tools:     listed,
	}
}

func splitCommand(args []string) (string, []string) {
	if len(args) == 0 {
		return "", args
	}
	switch args[0] {
	case "serve", "acp", "mcp":
		return args[0], args[1:]
	default:
		return "", args
	}
}

func visitedFlags(fs *flag.FlagSet) (mode, workspace, write bool) {
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "workspace-mode":
			mode = true
		case "workspace":
			workspace = true
		case "write":
			write = true
		}
	})
	return mode, workspace, write
}
