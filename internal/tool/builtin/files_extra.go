package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/semay-cli/minig-v0/internal/safety"
)

type globFilesTool struct {
	ws *safety.Workspace
}

func (t *globFilesTool) Name() string   { return "glob_files" }
func (t *globFilesTool) ReadOnly() bool { return true }
func (t *globFilesTool) Description() string {
	return "Find workspace files by glob. A pattern without a slash matches that name in any directory. Examples: *.go, **/*.sql, cmd/**/*_test.go. Skips .git, node_modules, and vendor."
}
func (t *globFilesTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"required": ["pattern"],
		"properties": {
			"pattern": {"type": "string", "description": "Glob pattern, relative to the working directory"},
			"path": {"type": "string", "description": "Directory to search (default .)"},
			"limit": {"type": "integer", "description": "Maximum matches (default 80, max 200)"}
		}
	}`)
}

func (t *globFilesTool) Execute(ctx context.Context, rawArgs json.RawMessage) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	var args struct {
		Pattern string `json:"pattern"`
		Path    string `json:"path"`
		Limit   int    `json:"limit"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return "", fmt.Errorf("parse glob_files arguments: %w", err)
	}
	pattern := strings.TrimSpace(args.Pattern)
	if pattern == "" {
		return "", errors.New("pattern is required")
	}
	pattern = strings.TrimPrefix(filepath.ToSlash(pattern), "./")
	if !strings.Contains(pattern, "/") {
		pattern = "**/" + pattern
	}
	if strings.TrimSpace(args.Path) == "" {
		args.Path = "."
	}
	if args.Limit <= 0 {
		args.Limit = 80
	}
	if args.Limit > 200 {
		args.Limit = 200
	}
	root, err := t.ws.ResolveExisting(args.Path)
	if err != nil {
		return "", err
	}

	var hits []string
	err = filepath.WalkDir(root, func(candidate string, d os.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil || len(hits) >= args.Limit {
			return nil
		}
		name := d.Name()
		if d.IsDir() {
			if name == ".git" || name == "node_modules" || name == "vendor" {
				return filepath.SkipDir
			}
			return nil
		}
		rel, relErr := filepath.Rel(t.ws.Root(), candidate)
		if relErr != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		if globMatch(pattern, rel) {
			hits = append(hits, rel)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if len(hits) == 0 {
		return fmt.Sprintf("no files matched %q", args.Pattern), nil
	}
	return strings.Join(hits, "\n"), nil
}

func globMatch(pattern, name string) bool {
	return globParts(strings.Split(pattern, "/"), strings.Split(name, "/"))
}

func globParts(pat, name []string) bool {
	if len(pat) == 0 {
		return len(name) == 0
	}
	if pat[0] == "**" {
		if globParts(pat[1:], name) {
			return true
		}
		if len(name) == 0 {
			return false
		}
		return globParts(pat, name[1:])
	}
	if len(name) == 0 {
		return false
	}
	ok, err := path.Match(pat[0], name[0])
	if err != nil || !ok {
		return false
	}
	return globParts(pat[1:], name[1:])
}

type createFileTool struct {
	ws *safety.Workspace
}

func (t *createFileTool) Name() string   { return "create_file" }
func (t *createFileTool) ReadOnly() bool { return false }
func (t *createFileTool) Description() string {
	return "Create a new UTF-8 text file and any missing parent directories. Fails if the file already exists. Use write_file to overwrite and edit_file to patch."
}
func (t *createFileTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"required": ["path", "content"],
		"properties": {
			"path": {"type": "string", "description": "File path relative to the working directory"},
			"content": {"type": "string", "description": "Initial UTF-8 text. May be empty."}
		}
	}`)
}

func (t *createFileTool) Execute(ctx context.Context, rawArgs json.RawMessage) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	var args struct {
		Path    string  `json:"path"`
		Content *string `json:"content"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return "", fmt.Errorf("parse create_file arguments: %w", err)
	}
	if strings.TrimSpace(args.Path) == "" {
		return "", errors.New("path is required")
	}
	if args.Content == nil {
		return "", errors.New("content is required")
	}
	resolved, err := t.ws.Resolve(args.Path)
	if err != nil {
		return "", err
	}
	if resolved == t.ws.Root() {
		return "", errors.New("cannot create the workspace root")
	}
	if _, err := os.Stat(resolved); err == nil {
		return "", fmt.Errorf("%q already exists; use edit_file or write_file", args.Path)
	} else if !os.IsNotExist(err) {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(resolved), 0o755); err != nil {
		return "", fmt.Errorf("create parent directories: %w", err)
	}
	if err := os.WriteFile(resolved, []byte(*args.Content), 0o644); err != nil {
		return "", fmt.Errorf("create %q: %w", args.Path, err)
	}
	return fmt.Sprintf("created %s (%d bytes)", args.Path, len(*args.Content)), nil
}

type mkdirTool struct {
	ws *safety.Workspace
}

func (t *mkdirTool) Name() string   { return "mkdir" }
func (t *mkdirTool) ReadOnly() bool { return false }
func (t *mkdirTool) Description() string {
	return "Create a directory inside the workspace, including missing parents."
}
func (t *mkdirTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"required": ["path"],
		"properties": {
			"path": {"type": "string", "description": "Directory path relative to the working directory"}
		}
	}`)
}

func (t *mkdirTool) Execute(ctx context.Context, rawArgs json.RawMessage) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	var args struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return "", fmt.Errorf("parse mkdir arguments: %w", err)
	}
	if strings.TrimSpace(args.Path) == "" || args.Path == "." {
		return "", errors.New("path is required")
	}
	resolved, err := t.ws.Resolve(args.Path)
	if err != nil {
		return "", err
	}
	if resolved == t.ws.Root() {
		return "", errors.New("workspace root already exists")
	}
	if err := os.MkdirAll(resolved, 0o755); err != nil {
		return "", fmt.Errorf("mkdir %q: %w", args.Path, err)
	}
	return fmt.Sprintf("created directory %s", args.Path), nil
}
