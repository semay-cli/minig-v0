package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/semay-cli/minig-v0/internal/textutil"
	"github.com/semay-cli/minig-v0/internal/tool"
)

// listToolsTool and schemaTool let a small model inspect the registry
// without receiving every parameter schema on every step.
type listToolsTool struct {
	reg *tool.Registry
}

func (t *listToolsTool) Name() string   { return "list_available_tools" }
func (t *listToolsTool) ReadOnly() bool { return true }
func (t *listToolsTool) Description() string {
	return "List tool names and one-line descriptions. Optional category: files, git, data, agent, compute, ops."
}
func (t *listToolsTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"category": {"type": "string", "description": "Optional category filter"}
		}
	}`)
}

func (t *listToolsTool) Execute(ctx context.Context, rawArgs json.RawMessage) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if t.reg == nil {
		return "", errors.New("tool registry is unavailable")
	}
	var args struct {
		Category string `json:"category"`
	}
	if len(rawArgs) > 0 && string(rawArgs) != "null" {
		if err := json.Unmarshal(rawArgs, &args); err != nil {
			return "", fmt.Errorf("parse list_available_tools arguments: %w", err)
		}
	}
	want := strings.ToLower(strings.TrimSpace(args.Category))
	var buf strings.Builder
	for _, spec := range t.reg.Specs(nil) {
		if want != "" && toolCategory(spec.Name) != want {
			continue
		}
		fmt.Fprintf(&buf, "%s: %s\n", spec.Name, clipText(spec.Description, 90))
	}
	if buf.Len() == 0 {
		return fmt.Sprintf("no tools in category %q", args.Category), nil
	}
	return strings.TrimRight(buf.String(), "\n"), nil
}

type schemaTool struct {
	reg *tool.Registry
}

func (t *schemaTool) Name() string   { return "get_tool_schema" }
func (t *schemaTool) ReadOnly() bool { return true }
func (t *schemaTool) Description() string {
	return "Return the parameter schema and one example call for a single tool."
}
func (t *schemaTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"required": ["tool_name"],
		"properties": {
			"tool_name": {"type": "string", "description": "Exact tool name from list_available_tools"}
		}
	}`)
}

func (t *schemaTool) Execute(ctx context.Context, rawArgs json.RawMessage) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if t.reg == nil {
		return "", errors.New("tool registry is unavailable")
	}
	var args struct {
		ToolName string `json:"tool_name"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return "", fmt.Errorf("parse get_tool_schema arguments: %w", err)
	}
	name := strings.TrimSpace(args.ToolName)
	specs := t.reg.Specs([]string{name})
	if len(specs) == 0 {
		return "", fmt.Errorf("unknown tool %q", name)
	}
	spec := specs[0]
	example := toolExamples[spec.Name]
	if example == "" {
		example = "{}"
	}
	return fmt.Sprintf("name: %s\ncategory: %s\ndescription: %s\nparameters: %s\nexample: %s",
		spec.Name,
		toolCategory(spec.Name),
		clipText(spec.Description, 240),
		string(spec.Parameters),
		example,
	), nil
}

func toolCategory(name string) string {
	switch name {
	case "list_dir", "read_range", "search_text", "file_info", "glob_files",
		"write_file", "edit_file", "append_file", "delete_file", "create_file", "mkdir", "workspace_code":
		return "files"
	case "git", "git_insights":
		return "git"
	case "postgres", "graphql", "db_graphql", "sql_analyze":
		return "data"
	case "think", "plan", "list_available_tools", "get_tool_schema", "session_scratchpad", "json_doc", "finish_task":
		return "agent"
	case "workspace_terminal", "sandbox_python":
		return "compute"
	case "observability_http", "log_template_miner", "log_analyze", "sys_inspect", "alert_dispatch", "web_fetch", "web_search", "browser_check", "doc_extract":
		return "ops"
	default:
		return "other"
	}
}

func clipText(s string, max int) string {
	s = textutil.CompactWhitespace(s)
	if max > 0 && len(s) > max {
		return s[:max]
	}
	return s
}

var toolExamples = map[string]string{
	"list_available_tools": `{"category":"files"}`,
	"get_tool_schema":      `{"tool_name":"read_range"}`,
	"read_range":           `{"path":"<path relative to the working directory>","start_line":1,"max_lines":80}`,
	"list_dir":             `{"path":".","limit":50}`,
	"search_text":          `{"query":"RegisterAll","path":"."}`,
	"glob_files":           `{"pattern":"**/*.go"}`,
	"create_file":          `{"path":"notes.md","content":"# Notes\n"}`,
	"edit_file":            `{"path":"<path relative to the working directory>","old_text":"old","new_text":"new"}`,
	"write_file":           `{"path":"out.txt","content":"hello\n"}`,
	"git":                  `{"action":"status"}`,
	"postgres":             `{"action":"tables"}`,
	"think":                `{"thought":"read the file, then edit the function"}`,
	"plan":                 `{"action":"list"}`,
	"json_doc":             `{"operation":"read","doc_id":"d1","tag":"Apps"}`,
	"finish_task":          `{"summary":"tsc, npm run build, and preview returned 200"}`,
	"generate_ui":          `{"spec_path":"spec/doc.json"}`,
	"workspace_terminal":   `{"command":"npm run build","timeout_seconds":180}`,
	"web_search":           `{"query":"vite preview strictPort port already in use"}`,
	"browser_check":        `{"url":"http://127.0.0.1:5173/","expect_text":["Sign in"]}`,
	"graphql":              `{"endpoint":"http://localhost:8080/v1/graphql","action":"introspect"}`,
	"db_graphql":           `{"action":"describe","schema":"public","table":"users"}`,
	"log_analyze":          `{"path":"logs/app.log","mode":"summary","level":"warn"}`,
	"git_insights":         `{"action":"largest","ext":"go","limit":10}`,
	"sql_analyze":          `{"action":"issues"}`,
	"sys_inspect":          `{"action":"port","port":5173}`,
}
