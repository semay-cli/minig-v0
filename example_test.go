package minig_test

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"

	"github.com/semay-cli/minig-v0"
)

// The whole minig command line in your own binary: serve, acp, mcp and
// goals, with the same flags, config file and environment.
func ExampleMain() {
	minig.Main()
}

// The HTTP API on its own address, stopped by Ctrl-C or SIGTERM.
func ExampleNewServer() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cfg, err := minig.LoadConfig() // defaults, ~/.config/minig/config.json, env
	if err != nil {
		log.Fatal(err)
	}
	srv, err := minig.NewServer(ctx, cfg,
		minig.WithAddr("127.0.0.1", 8090),
		minig.WithWorkspace("/home/me/projects"),
		minig.WithAllowWrite(true),
		minig.WithAPIKey(os.Getenv("MINIG_API_KEY")),
		minig.WithEnv(map[string]string{"MINIG_DB_GRAPHQL_URL": "http://127.0.0.1:9500"}),
	)
	if err != nil {
		log.Fatal(err)
	}
	defer srv.Close()
	if err := srv.ListenAndServe(ctx); err != nil {
		log.Fatal(err)
	}
}

// The API mounted under /minig/ in a service that has its own routes.
func ExampleServer_Handler() {
	ctx := context.Background()
	srv, err := minig.NewServer(ctx, minig.DefaultConfig(), minig.WithAPIKey("change-me"))
	if err != nil {
		log.Fatal(err)
	}
	defer srv.Close()

	mux := http.NewServeMux()
	mux.HandleFunc("/hello", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintln(w, "hi") })
	mux.Handle("/minig/", http.StripPrefix("/minig", srv.Handler())) // POST /minig/v1/agent/stream
	log.Fatal(http.ListenAndServe("127.0.0.1:8090", mux))
}

// One goal from code, with progress events.
func ExampleRunGoal() {
	cfg := minig.DefaultConfig()
	res, err := minig.RunGoal(context.Background(), cfg, "What is this project about?",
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
	fmt.Println(res.Status, res.Answer)
}
