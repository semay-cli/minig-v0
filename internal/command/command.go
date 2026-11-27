package command

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/semay-cli/minig-v0/internal/checkpoint"
)

// Tool is one registered agent tool, used by /tools.
type Tool struct {
	Name        string
	Description string
	Schema      json.RawMessage
}

// Env is the process context a slash command may read.
type Env struct {
	Workspace string
	Model     string
	LlamaURL  string
	Tools     []Tool
	Clear     func()
}

type spec struct {
	name        string
	description string
	hint        string
	run         func(Env, string) string
	// engine commands need the model, so the agent engine runs them.
	engine bool
}

// Advertised is the ACP availableCommands list.
func Advertised() []map[string]any {
	out := make([]map[string]any, 0, len(builtins))
	for _, cmd := range builtins {
		item := map[string]any{
			"name":        cmd.name,
			"description": cmd.description,
		}
		if cmd.hint != "" {
			item["input"] = map[string]any{"hint": cmd.hint}
		}
		out = append(out, item)
	}
	return out
}

// IsSlash reports whether the user typed a command rather than a goal.
func IsSlash(text string) bool {
	text = strings.TrimSpace(text)
	return strings.HasPrefix(text, "/") && !strings.HasPrefix(text, "//")
}

// NeedsEngine reports whether a slash command is run by the agent engine
// (it needs the model) rather than answered here.
func NeedsEngine(text string) bool {
	if !IsSlash(text) {
		return false
	}
	name, _ := split(text)
	for _, cmd := range builtins {
		if cmd.name == name && cmd.engine {
			return true
		}
	}
	return false
}

// Execute runs a slash command. Unknown commands return help text and do not fail.
func Execute(text string, env Env) string {
	name, args := split(text)
	if name == "help" {
		return helpText()
	}
	for _, cmd := range builtins {
		if cmd.name == name && cmd.engine {
			return "/" + name + " is run by the agent; send it as a prompt."
		}
		if cmd.name == name && cmd.run != nil {
			return cmd.run(env, args)
		}
	}
	return "Unknown command /" + name + ".\n\n" + helpText()
}

func split(text string) (string, string) {
	text = strings.TrimSpace(text)
	text = strings.TrimPrefix(text, "/")
	name, args, _ := strings.Cut(text, " ")
	return strings.ToLower(strings.TrimSpace(name)), strings.TrimSpace(args)
}

var builtins = []spec{
	{name: "help", description: "List slash commands", run: nil},
	{name: "tools", description: "List tools and their input schemas", hint: "optional tool name", run: toolsText},
	{name: "status", description: "Show the model, workspace, and tool count", run: statusText},
	{name: "clear", description: "Drop remembered session notes", run: clearText},
	{name: "plan", description: "Show completed and pending milestones from .minig/state.json", run: planText},
	{name: "verify", description: "Show the last Verifier verdict and the check it uses", run: verifyText},
	{name: "resume", description: "Show how to continue the goal saved in .minig/state.json", run: resumeText},
	{name: "agentmd", description: "Inspect the repository and write or update AGENTS.md", hint: "optional notes to include", engine: true},
	{name: "compact", description: "Summarize this session's tasks, changed files, decisions and open issues into COMPACT_CONTEXT", engine: true},
}

func helpText() string {
	lines := []string{"Commands:"}
	for _, cmd := range builtins {
		lines = append(lines, "/"+cmd.name+" — "+cmd.description)
	}
	lines = append(lines, "", "A message that should not be a command can start with a space before the slash.")
	return strings.Join(lines, "\n")
}

func toolsText(env Env, args string) string {
	if len(env.Tools) == 0 {
		return "No tools are registered."
	}
	var buf strings.Builder
	for _, tool := range env.Tools {
		if args != "" && !strings.EqualFold(tool.Name, args) && !strings.Contains(strings.ToLower(tool.Name), strings.ToLower(args)) {
			continue
		}
		fmt.Fprintf(&buf, "%s\n%s\n", tool.Name, clip(tool.Description, 400))
		if len(tool.Schema) > 0 {
			fmt.Fprintf(&buf, "schema: %s\n", clip(string(tool.Schema), 500))
		}
		buf.WriteByte('\n')
	}
	text := strings.TrimSpace(buf.String())
	if text == "" {
		return "No tool matches " + args + ".\n\n" + toolsText(env, "")
	}
	return text
}

func statusText(env Env, _ string) string {
	return fmt.Sprintf("model: %s\nllama: %s\nworkspace: %s\ntools: %d", empty(env.Model), empty(env.LlamaURL), empty(env.Workspace), len(env.Tools))
}

func clearText(env Env, _ string) string {
	if env.Clear != nil {
		env.Clear()
	}
	return "Session notes cleared."
}

func clip(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

func empty(s string) string {
	if strings.TrimSpace(s) == "" {
		return "(none)"
	}
	return s
}

func loadState(env Env) (checkpoint.State, string) {
	if strings.TrimSpace(env.Workspace) == "" {
		return checkpoint.State{}, "No workspace is set, so there is no .minig/state.json."
	}
	st := checkpoint.Load(env.Workspace)
	if st.Goal == "" && len(st.Pending) == 0 && len(st.Completed) == 0 && st.Verification == nil {
		return st, "No saved run in " + checkpoint.Path(env.Workspace) + ". Run a goal with --write to create one."
	}
	return st, ""
}

func planText(env Env, _ string) string {
	st, msg := loadState(env)
	if msg != "" {
		return msg
	}
	var buf strings.Builder
	fmt.Fprintf(&buf, "goal: %s\n", clip(st.Goal, 300))
	fmt.Fprintf(&buf, "completed: %d\n", len(st.Completed))
	from := len(st.Completed) - 8
	if from < 0 {
		from = 0
	}
	for _, m := range st.Completed[from:] {
		fmt.Fprintf(&buf, "  [x] %s\n", milestoneLine(m))
	}
	fmt.Fprintf(&buf, "pending: %d\n", len(st.Pending))
	for _, m := range st.Pending {
		fmt.Fprintf(&buf, "  [ ] %s\n", milestoneLine(m))
	}
	if st.UpdatedAt != "" {
		fmt.Fprintf(&buf, "updated: %s", st.UpdatedAt)
	}
	return strings.TrimRight(buf.String(), "\n")
}

func verifyText(env Env, _ string) string {
	check := nextCheck(env.Workspace)
	st, msg := loadState(env)
	if msg != "" || st.Verification == nil {
		if msg == "" {
			msg = "No Verifier verdict is saved yet."
		}
		return msg + "\nnext check: " + check
	}
	v := st.Verification
	verdict := "NOT confirmed"
	if v.Confirmed {
		verdict = "confirmed"
	}
	return fmt.Sprintf("verdict: %s\ncheck: %s\nevidence: %s\nat: %s\nnext check: %s",
		verdict, empty(v.Check), clip(v.Evidence, 600), empty(v.At), check)
}

func resumeText(env Env, _ string) string {
	st, msg := loadState(env)
	if msg != "" {
		return msg
	}
	if len(st.Pending) == 0 {
		return "Nothing is pending for the saved goal.\ngoal: " + clip(st.Goal, 300)
	}
	next := st.Pending[0]
	return fmt.Sprintf("next: %s\npending: %d\nSend the same goal again to continue; the planner reads .minig/state.json when the goal matches.\nCLI: minig --write %q",
		milestoneLine(next), len(st.Pending), st.Goal)
}

func milestoneLine(m checkpoint.Milestone) string {
	line := clip(m.Goal, 160)
	if m.Tool != "" {
		line += " (" + m.Tool + ")"
	}
	return line
}

// nextCheck mirrors the Verifier's choice of objective check for a workspace.
func nextCheck(root string) string {
	exists := func(rel string) bool {
		_, err := os.Stat(filepath.Join(root, rel))
		return err == nil
	}
	switch {
	case root == "":
		return "(none: no workspace)"
	case exists("go.mod"):
		return "go build ./... && go test ./..."
	case exists("tsconfig.json"):
		return "npx tsc --noEmit"
	case exists("package.json"):
		return "npm run build (when package.json has a build script)"
	default:
		return "read_range on the last changed file"
	}
}
