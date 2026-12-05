package minig

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/semay-cli/minig-v0/internal/auth"
	"github.com/semay-cli/minig-v0/internal/llm/llamacpp"
	"github.com/semay-cli/minig-v0/internal/server"
	"github.com/semay-cli/minig-v0/internal/tlsconf"
)

// Server is minig's HTTP API (the routes under /v1/, as served by
// minig serve), ready to listen on its own address or to be mounted in
// your own mux with Handler.
type Server struct {
	cfg     Config
	handler http.Handler
	logOut  io.Writer

	closeOnce sync.Once
	closers   []func()
}

// NewServer builds the HTTP API from cfg and opts: the llama.cpp client, the
// tools, external MCP servers, and authorization (API key, Keycloak, or off
// with WithAuth(false)). With Keycloak on, it loads the realm's signing keys
// before it returns.
//
// As with minig serve, the server has no project files unless a workspace
// mode was chosen: by WithWorkspace, WithWorkspaceMode, the config file, or
// MINIG_WORKSPACE_MODE.
//
// Close releases what NewServer started.
func NewServer(ctx context.Context, cfg Config, opts ...Option) (*Server, error) {
	o, err := applyOptions(&cfg, opts)
	if err != nil {
		return nil, err
	}
	if !cfg.WorkspaceModeChosen {
		cfg.WorkspaceMode = "none"
		cfg.WorkspaceRoot = ""
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if err := cfg.CheckAuth(); err != nil {
		return nil, err
	}

	s := &Server{cfg: cfg, logOut: o.logOut}
	ok := false
	defer func() {
		if !ok {
			s.Close()
		}
	}()

	client, err := llamacpp.NewClientWithAuth(cfg.LlamaURL, cfg.LlamaAPIKey, cfg.LLMTimeout, cfg.AllowRemoteLLM)
	if err != nil {
		return nil, err
	}
	s.closers = append(s.closers, client.Close)

	reg, cleanup, err := buildToolRegistry(cfg, true)
	if err != nil {
		return nil, err
	}
	s.closers = append(s.closers, cleanup)
	closeMCP, err := attachExternalMCP(ctx, cfg, reg, cfg.MCPServers)
	if err != nil {
		return nil, err
	}
	s.closers = append(s.closers, closeMCP)

	api, err := server.NewServer(cfg, client, reg)
	if err != nil {
		return nil, err
	}
	if cfg.AuthOff() {
		// Switched off as a whole: no key check and no Keycloak, even
		// when their values are set.
		api.DisableAuth()
		fmt.Fprintf(o.logOut, "authorization is OFF (auth_enabled / MINIG_AUTH_ENABLED = false): every request is accepted\n")
		if !isLoopbackHost(cfg.ServerHost) {
			fmt.Fprintf(o.logOut, "WARNING: %s is reachable from other machines and anyone there can run the agent; keep it behind a gateway that checks callers, or set MINIG_SERVER_HOST=127.0.0.1\n", cfg.ServerHost)
		}
	} else if cfg.Keycloak.Enabled {
		verifier, err := keycloakVerifier(ctx, cfg.Keycloak)
		if err != nil {
			return nil, err
		}
		api.RequireTokens(verifier)
		fmt.Fprintf(o.logOut, "OAuth2 bearer tokens required (issuer %s, client %s); /v1/health stays public\n", verifier.Issuer(), cfg.Keycloak.ClientID)
	}

	switch {
	case o.accessLogSet:
		api.LogRequests(o.accessLog)
	default:
		// One line per request; MINIG_ACCESS_LOG=false turns it off.
		if v, err := strconv.ParseBool(strings.TrimSpace(os.Getenv("MINIG_ACCESS_LOG"))); err != nil || v {
			api.LogRequests(o.logOut)
		}
	}
	s.handler = api.Handler()
	ok = true
	return s, nil
}

func keycloakVerifier(ctx context.Context, k KeycloakConfig) (*auth.Verifier, error) {
	if err := k.Check(); err != nil {
		return nil, err
	}
	// KEYCLOAK_TLS_* (or MINIG_TLS_*) for the realm's certificate URL.
	kcClient, err := tlsconf.Client(tlsconf.Keycloak, 10*time.Second, false)
	if err != nil {
		return nil, fmt.Errorf("Keycloak TLS settings: %w", err)
	}
	verifier, err := auth.New(auth.Config{
		JWKSURL: k.CertificateURL, Issuer: k.Issuer, ClientID: k.ClientID,
		RequiredRole: k.RequiredRole, RefreshInterval: k.JWKSRefresh, AllowInsecureHTTP: k.AllowInsecureHTTP,
		HTTPClient: kcClient,
	})
	if err != nil {
		return nil, fmt.Errorf("initialize Keycloak authentication: %w", err)
	}
	warmCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := verifier.Warm(warmCtx); err != nil {
		return nil, fmt.Errorf("load Keycloak signing keys: %w", err)
	}
	return verifier, nil
}

// Handler is the API with its CORS, authorization and request log. Mount it
// at the root of a mux (it serves /v1/...), or under a prefix with
// http.StripPrefix:
//
//	mux.Handle("/minig/", http.StripPrefix("/minig", srv.Handler()))
func (s *Server) Handler() http.Handler { return s.handler }

// Config is the configuration the server runs with, after options and
// validation.
func (s *Server) Config() Config { return s.cfg }

// ListenAndServe listens on the configured host and port (WithAddr,
// MINIG_SERVER_HOST, MINIG_SERVER_PORT) and serves until ctx ends, then
// shuts down gracefully.
func (s *Server) ListenAndServe(ctx context.Context) error {
	addr := net.JoinHostPort(s.cfg.ServerHost, strconv.Itoa(s.cfg.ServerPort))
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", addr, err)
	}
	return s.Serve(ctx, ln)
}

// Serve serves on ln until ctx ends, then shuts down gracefully. It closes ln.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	httpServer := &http.Server{Handler: s.handler}
	fmt.Fprintf(s.logOut, "minig API server listening on http://%s (workspace_mode: %s, model: %s)\n", ln.Addr().String(), s.cfg.WorkspaceMode, s.cfg.Model)

	serverErr := make(chan error, 1)
	go func() {
		if err := httpServer.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErr <- err
		}
	}()

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		return httpServer.Shutdown(shutdownCtx)
	case err := <-serverErr:
		return err
	}
}

// Close stops the external MCP servers and releases the tools and the
// llama.cpp client. Call it after the server has stopped serving.
func (s *Server) Close() error {
	s.closeOnce.Do(func() {
		for i := len(s.closers) - 1; i >= 0; i-- {
			s.closers[i]()
		}
	})
	return nil
}
