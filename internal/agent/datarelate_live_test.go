package agent

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/semay-cli/minig-v0/internal/safety"
	"github.com/semay-cli/minig-v0/internal/tool"
	"github.com/semay-cli/minig-v0/internal/tool/builtin"
)

// TestLiveRoutes prints the routes between two real tables, from structure
// alone. It is off unless MINIG_LIVE_ROUTES names them ("schema.a schema.b")
// and MINIG_TEST_LIVE_DB=1.
func TestLiveRoutes(t *testing.T) {
	names := strings.Fields(os.Getenv("MINIG_LIVE_ROUTES"))
	if len(names) != 2 {
		t.Skip(`set MINIG_LIVE_ROUTES="schema.a schema.b" to see the routes between two tables`)
	}
	ws, err := safety.NewWorkspace(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	reg, err := tool.NewRegistry(8192, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err := builtin.RegisterAll(reg, ws, false); err != nil {
		t.Fatal(err)
	}
	db, ok := reg.Lookup("db_graphql")
	if !ok {
		t.Skip("MINIG_DB_GRAPHQL_URL=off")
	}
	cat, err := db.(builtin.DatabaseReader).Catalog(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	s := &dataSession{catalog: cat}
	from, to := cat.Table(names[0]), cat.Table(names[1])
	if from == nil || to == nil {
		t.Fatal("no such table")
	}
	routes, left := s.routes(from, to)
	t.Logf("%d route(s), %d left out", len(routes), left)
	for _, r := range routes {
		t.Logf("%s: %s", map[meaning]string{unclear: "unclear", belongs: "belongs", overlap: "overlap"}[r.means], routeText(from, r.hops))
	}
}
