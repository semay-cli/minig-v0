package command

import "strings"
import "testing"

func TestSlashCommands(t *testing.T) {
	env := Env{
		Workspace: "/tmp/work",
		Model:     "local",
		LlamaURL:  "http://127.0.0.1:8080",
		Tools: []Tool{{
			Name:        "read_range",
			Description: "Read a file",
			Schema:      []byte(`{"type":"object"}`),
		}},
	}
	if !IsSlash("/tools") || IsSlash("please /tools") || IsSlash("//not") {
		t.Fatal("slash detection")
	}
	tools := Execute("/tools read", env)
	if !strings.Contains(tools, "read_range") || !strings.Contains(tools, "schema:") {
		t.Fatalf("tools: %s", tools)
	}
	unknown := Execute("/nope", env)
	if !strings.Contains(unknown, "Unknown command /nope") || !strings.Contains(unknown, "/help") {
		t.Fatalf("unknown: %s", unknown)
	}
	names := map[string]bool{}
	for _, cmd := range Advertised() {
		names[cmd["name"].(string)] = true
	}
	for _, name := range []string{"help", "tools", "status", "clear", "plan", "verify", "resume"} {
		if !names[name] {
			t.Fatalf("missing advertised command %s", name)
		}
	}
}
