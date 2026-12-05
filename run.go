package minig

import (
	"context"
	"io"
	"net"
	"strings"

	"github.com/semay-cli/minig-v0/internal/acp"
	"github.com/semay-cli/minig-v0/internal/agent"
	"github.com/semay-cli/minig-v0/internal/config"
	"github.com/semay-cli/minig-v0/internal/llm/llamacpp"
	"github.com/semay-cli/minig-v0/internal/mcpserver"
	"github.com/semay-cli/minig-v0/internal/safety"
	"github.com/semay-cli/minig-v0/internal/tool"
	"github.com/semay-cli/minig-v0/internal/tool/builtin"
	"github.com/semay-cli/minig-v0/internal/tool/mcp"
)

// RunGoal runs one goal to its end, as minig "<goal>" does, and returns the
// result. Progress events go to WithObserver. In local mode with
// WithAllowWrite, the agent may change files in the workspace and keeps its
// history in the project's .minig folder.
func RunGoal(ctx context.Context, cfg Config, goal string, opts ...Option) (Result, error) {
	o, err := applyOptions(&cfg, opts)
	if err != nil {
		return Result{}, err
	}
	if err := cfg.Validate(); err != nil {
		return Result{}, err
	}
	client, err := llamacpp.NewClientWithAuth(cfg.LlamaURL, cfg.LlamaAPIKey, cfg.LLMTimeout, cfg.AllowRemoteLLM)
	if err != nil {
		return Result{}, err
	}
	defer client.Close()

	reg, cleanup, err := buildToolRegistry(cfg, false)
	if err != nil {
		return Result{}, err
	}
	defer cleanup()
	closeMCP, err := attachExternalMCP(ctx, cfg, reg, cfg.MCPServers)
	if err != nil {
		return Result{}, err
	}
	defer closeMCP()

	var observer agent.Observer
	if o.observer != nil {
		observer = agent.ObserverFunc(o.observer)
	}
	eng, err := agent.NewEngine(cfg, client, reg, observer)
	if err != nil {
		return Result{}, err
	}
	return eng.Run(ctx, strings.TrimSpace(goal))
}

// ServeACP speaks the Agent Client Protocol on in and out until ctx ends or
// in closes, as minig acp does for an editor such as Zed.
func ServeACP(ctx context.Context, cfg Config, in io.Reader, out io.Writer, opts ...Option) error {
	if _, err := applyOptions(&cfg, opts); err != nil {
		return err
	}
	if err := cfg.Validate(); err != nil {
		return err
	}
	client, err := llamacpp.NewClientWithAuth(cfg.LlamaURL, cfg.LlamaAPIKey, cfg.LLMTimeout, cfg.AllowRemoteLLM)
	if err != nil {
		return err
	}
	defer client.Close()
	return acp.New(cfg, client, in, out).Serve(ctx)
}

// ServeMCP offers minig's tools as an MCP server on in and out, as
// minig mcp does.
func ServeMCP(ctx context.Context, cfg Config, in io.Reader, out io.Writer, opts ...Option) error {
	if _, err := applyOptions(&cfg, opts); err != nil {
		return err
	}
	if err := cfg.Validate(); err != nil {
		return err
	}
	reg, cleanup, err := buildToolRegistry(cfg, false)
	if err != nil {
		return err
	}
	defer cleanup()
	closeMCP, err := attachExternalMCP(ctx, cfg, reg, cfg.MCPServers)
	if err != nil {
		return err
	}
	defer closeMCP()
	return mcpserver.Serve(ctx, reg, in, out)
}

func buildToolRegistry(cfg config.Config, forServe bool) (*tool.Registry, func(), error) {
	cleanup := func() {}
	reg, err := tool.NewRegistry(cfg.MaxToolOutputBytes, cfg.ToolTimeout)
	if err != nil {
		return nil, cleanup, err
	}
	if cfg.WorkspaceMode == "none" || (forServe && cfg.WorkspaceMode == "ephemeral") {
		if err := builtin.RegisterHeadless(reg); err != nil {
			return nil, cleanup, err
		}
		return reg, cleanup, nil
	}

	root := cfg.WorkspaceRoot
	if cfg.WorkspaceMode == "ephemeral" {
		sb, err := safety.NewSandbox()
		if err != nil {
			return nil, cleanup, err
		}
		cleanup = func() { _ = sb.Cleanup() }
		root = sb.Dir()
	}
	ws, err := safety.NewWorkspace(root)
	if err != nil {
		cleanup()
		return nil, func() {}, err
	}
	if err := builtin.RegisterAll(reg, ws, cfg.AllowWrite); err != nil {
		cleanup()
		return nil, func() {}, err
	}
	return reg, cleanup, nil
}

func attachExternalMCP(ctx context.Context, cfg config.Config, reg *tool.Registry, specs []string) (func(), error) {
	var closers []func()
	cleanup := func() {
		for i := len(closers) - 1; i >= 0; i-- {
			closers[i]()
		}
	}
	for _, spec := range specs {
		srvCfg, err := mcp.ParseServerSpec(spec)
		if err != nil {
			cleanup()
			return func() {}, err
		}
		mcpClient, err := mcp.NewStdioClient(ctx, srvCfg)
		if err != nil {
			cleanup()
			return func() {}, err
		}
		closers = append(closers, func() { _ = mcpClient.Close() })
		initCtx, initCancel := context.WithTimeout(ctx, cfg.ToolTimeout)
		err = mcpClient.Initialize(initCtx)
		if err == nil {
			_, err = mcp.RegisterTools(initCtx, reg, mcpClient)
		}
		initCancel()
		if err != nil {
			cleanup()
			return func() {}, err
		}
	}
	return cleanup, nil
}

// isLoopbackHost reports whether a listen host accepts only local
// connections.
func isLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}
