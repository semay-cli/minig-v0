package command

import "testing"

func TestEngineCommandsAreAdvertisedAndRouted(t *testing.T) {
	names := map[string]bool{}
	for _, c := range Advertised() {
		names[c["name"].(string)] = true
	}
	if !names["agentmd"] || !names["compact"] {
		t.Fatalf("agentmd and compact must be advertised: %v", names)
	}
	if !NeedsEngine("/agentmd") || !NeedsEngine("/compact now") || NeedsEngine("/plan") || NeedsEngine("compact") {
		t.Fatal("only /agentmd and /compact go to the engine")
	}
}
