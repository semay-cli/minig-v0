package server

import (
	"os"
	"testing"
)

// TestMain keeps the tests away from a real database service. A question in
// a test would otherwise be looked up on the default address. Set
// MINIG_TEST_LIVE_DB=1 for the live checks only.
func TestMain(m *testing.M) {
	if os.Getenv("MINIG_TEST_LIVE_DB") != "1" {
		if err := os.Setenv("MINIG_DB_GRAPHQL_URL", "off"); err != nil {
			panic(err)
		}
	}
	os.Exit(m.Run())
}
