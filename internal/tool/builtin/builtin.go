package builtin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/semay-cli/minig-v0/internal/safety"
	"github.com/semay-cli/minig-v0/internal/textutil"
	"github.com/semay-cli/minig-v0/internal/tool"
)

const (
	maxInspectFileBytes = 512 * 1024
	defaultReadLines    = 120
	maxReadLines        = 400
	defaultListEntries  = 60
	maxListEntries      = 200
	defaultSearchHits   = 25
	maxSearchHits       = 50
)

// RegisterHeadless registers built-in tools suitable for headless operation (workspace_mode="none").
// These tools have zero dependency on a local workspace or git repository.
func RegisterHeadless(reg *tool.Registry) error {
	if reg == nil {
		return errors.New("tool registry must not be nil")
	}
	if err := registerShared(reg); err != nil {
		return err
	}
	// Without a workspace the server may face other machines, so the database
	// service is only exposed when it was configured on purpose.
	if strings.TrimSpace(os.Getenv("MINIG_DB_GRAPHQL_URL")) != "" {
		if db := newDBGraphQLTool(); db != nil {
			if err := reg.Register(db); err != nil {
				return err
			}
		}
	}
	return reg.Register(&postgresTool{allowWrite: pgWritesFromEnv()})
}

func registerShared(reg *tool.Registry) error {
	tools := []tool.Tool{
		&observabilityHTTPTool{},
		&logTemplateMinerTool{},
		&sandboxPythonTool{},
		&alertDispatchTool{},
		&webFetchTool{},
		&webSearchTool{},
		&browserCheckTool{},
		&docExtractTool{},
		&sessionScratchpadTool{},
		&jsonDocTool{},
		&finishTaskTool{},
		&thinkTool{},
		&planTool{},
		&listToolsTool{reg: reg},
		&schemaTool{reg: reg},
	}
	// These exist only when their addresses are configured.
	if gitlab := newGitLabTool(); gitlab != nil {
		tools = append(tools, gitlab)
	}
	if lgtm := newLGTMTool(); lgtm != nil {
		tools = append(tools, lgtm)
	}
	for _, t := range tools {
		if err := reg.Register(t); err != nil {
			return err
		}
	}
	return nil
}

// RegisterAll registers all built-in tools: headless telemetry/compute tools plus
// workspace-bound file inspection and mutation tools.
func RegisterAll(reg *tool.Registry, ws *safety.Workspace, allowWrite bool) error {
	if reg == nil {
		return errors.New("tool registry must not be nil")
	}
	if ws == nil {
		return errors.New("workspace must not be nil")
	}

	if err := registerShared(reg); err != nil {
		return err
	}
	if err := reg.Register(&postgresTool{allowWrite: allowWrite || pgWritesFromEnv()}); err != nil {
		return err
	}

	tools := []tool.Tool{
		&workspaceCodeTool{ws: ws, allowWrite: allowWrite},
		&listDirTool{ws: ws},
		&readRangeTool{ws: ws},
		&searchTextTool{ws: ws},
		&fileInfoTool{ws: ws},
		&globFilesTool{ws: ws},
		&gitTool{ws: ws, allowWrite: allowWrite},
		&gitInsightsTool{ws: ws},
		&sqlAnalyzeTool{ws: ws},
		&logAnalyzeTool{ws: ws},
		&sysInspectTool{root: ws.Root()},
		&graphqlTool{allowWrite: allowWrite},
	}
	if db := newDBGraphQLTool(); db != nil {
		tools = append(tools, db)
	}
	if allowWrite {
		tools = append(tools,
			&writeFileTool{ws: ws},
			&editFileTool{ws: ws},
			&appendFileTool{ws: ws},
			&deleteFileTool{ws: ws},
			&createFileTool{ws: ws},
			&mkdirTool{ws: ws},
			&workspaceTerminalTool{ws: ws},
			&generateUITool{ws: ws},
		)
	}
	for _, t := range tools {
		if err := reg.Register(t); err != nil {
			return err
		}
	}
	return nil
}

// --- list_dir ---

type listDirTool struct {
	ws *safety.Workspace
}

func (t *listDirTool) Name() string   { return "list_dir" }
func (t *listDirTool) ReadOnly() bool { return true }
func (t *listDirTool) Description() string {
	return "List files and subdirectories in the working directory the agent was called from."
}

func (t *listDirTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"path": {"type": "string", "description": "Path relative to the working directory (default '.')"},
			"depth": {"type": "integer", "description": "Directory traversal depth (default 3, max 4)"},
			"limit": {"type": "integer", "description": "Maximum entries to return (default 80, max 200)"}
		}
	}`)
}

func (t *listDirTool) Execute(ctx context.Context, rawArgs json.RawMessage) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	var args struct {
		Path  string `json:"path"`
		Limit int    `json:"limit"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return "", fmt.Errorf("parse list_dir arguments: %w", err)
	}
	if strings.TrimSpace(args.Path) == "" {
		args.Path = "."
	}
	if args.Limit <= 0 {
		args.Limit = defaultListEntries
	}
	if args.Limit > maxListEntries {
		args.Limit = maxListEntries
	}

	dirPath, err := t.ws.ResolveExisting(args.Path)
	if err != nil {
		return "", err
	}
	entries, err := os.ReadDir(dirPath)
	if err != nil {
		return "", fmt.Errorf("read directory %q: %w", args.Path, err)
	}

	sort.Slice(entries, func(i, j int) bool {
		return entries[i].Name() < entries[j].Name()
	})

	var buf strings.Builder
	shown := 0
	for _, entry := range entries {
		name := entry.Name()
		if name == ".git" || entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		if shown >= args.Limit {
			fmt.Fprintf(&buf, "...(%d more entries)\n", len(entries)-shown)
			break
		}
		if entry.IsDir() {
			fmt.Fprintf(&buf, "%s/\n", name)
		} else {
			info, err := entry.Info()
			if err != nil {
				continue
			}
			fmt.Fprintf(&buf, "%s (%dB)\n", name, info.Size())
		}
		shown++
	}
	if shown == 0 {
		return "(empty directory)", nil
	}
	return strings.TrimRight(buf.String(), "\n"), nil
}

// --- read_range ---

type readRangeTool struct {
	ws *safety.Workspace
}

func (t *readRangeTool) Name() string   { return "read_range" }
func (t *readRangeTool) ReadOnly() bool { return true }
func (t *readRangeTool) Description() string {
	return "Read a text file with 1-based line numbers. Use this before edit_file. start_line defaults to 1. max_lines defaults to 120 and caps at 400."
}
func (t *readRangeTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"required": ["path"],
		"properties": {
			"path": {"type": "string", "description": "File path relative to the working directory"},
			"start_line": {"type": "integer", "description": "1-based starting line number (default 1)"},
			"max_lines": {"type": "integer", "description": "Maximum lines to read (default 80, max 200)"}
		}
	}`)
}

func (t *readRangeTool) Execute(ctx context.Context, rawArgs json.RawMessage) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	var args struct {
		Path      string `json:"path"`
		StartLine int    `json:"start_line"`
		MaxLines  int    `json:"max_lines"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return "", fmt.Errorf("parse read_range arguments: %w", err)
	}
	if strings.TrimSpace(args.Path) == "" {
		return "", errors.New("path is required")
	}
	if args.StartLine < 1 {
		args.StartLine = 1
	}
	if args.MaxLines <= 0 {
		args.MaxLines = defaultReadLines
	}
	if args.MaxLines > maxReadLines {
		args.MaxLines = maxReadLines
	}

	paths := t.readCandidates(args.Path)
	if len(paths) == 0 {
		return t.listNameMatches(args.Path)
	}
	var lastErr error
	blank := ""
	for _, path := range paths {
		if del := EditorDelegateFrom(ctx); del != nil && del.SupportsRead() {
			content, err := readViaIDE(ctx, del, path, args.StartLine, args.MaxLines)
			if err == nil && strings.TrimSpace(content) != "" {
				return fmt.Sprintf("%s (via IDE):\n%s", path, content), nil
			}
			if err != nil {
				lastErr = err
			}
		}
		out, err := t.readFromDisk(path, args.StartLine, args.MaxLines)
		if err == nil {
			return out, nil
		}
		if errors.Is(err, errBlankFile) {
			blank = path
			continue
		}
		lastErr = err
	}
	if blank != "" && lastErr == nil {
		return fmt.Sprintf("%s (empty file)", blank), nil
	}
	if lastErr == nil {
		lastErr = errors.New("not found")
	}
	return "", fmt.Errorf("%q was not found in the working directory %s: %w", args.Path, t.ws.Root(), lastErr)
}

var errBlankFile = errors.New("file is empty")

// readViaIDE reads a file through the editor. An empty window is retried
// without a line offset, because some editors return an empty buffer when
// line is set even though the file has text.
func readViaIDE(ctx context.Context, del EditorDelegate, path string, start, limit int) (string, error) {
	content, err := del.ReadTextFile(ctx, path, start, limit)
	if err == nil && strings.TrimSpace(content) != "" {
		return content, nil
	}
	if start == 0 && limit == 0 {
		return content, err
	}
	full, ferr := del.ReadTextFile(ctx, path, 0, 0)
	if ferr != nil {
		if err != nil {
			return "", err
		}
		return content, nil
	}
	if strings.TrimSpace(full) == "" {
		return full, nil
	}
	sliced, _, _ := textutil.SliceLines(full, start, limit)
	if strings.TrimSpace(sliced) == "" {
		return full, nil
	}
	return sliced, nil
}

// readCandidates prefers the one file that actually has text. An empty
// Todo.md must not hide another Todo.md that contains the milestones.
// Several non-empty matches return no candidates; the caller lists them.
func (t *readRangeTool) readCandidates(path string) []string {
	path = strings.TrimSpace(strings.TrimPrefix(path, "./"))
	seen := map[string]bool{}
	var ordered []string
	add := func(rel string) {
		rel = filepath.ToSlash(strings.TrimPrefix(strings.TrimSpace(rel), "./"))
		if rel == "" || seen[rel] {
			return
		}
		seen[rel] = true
		ordered = append(ordered, rel)
	}
	add(path)
	if name, ok := bareFileName(path); ok {
		for _, match := range findNamedFiles(t.ws.Root(), name) {
			rel, err := filepath.Rel(t.ws.Root(), match)
			if err != nil {
				continue
			}
			add(rel)
		}
	} else if match, ok := uniqueSuffixFile(t.ws.Root(), path); ok {
		add(match) // "cart/cart.go" for internal/cart/cart.go
	}
	var text, blank, missing []string
	for _, rel := range ordered {
		body, err := t.rawText(rel)
		switch {
		case err != nil:
			missing = append(missing, rel)
		case strings.TrimSpace(body) == "":
			blank = append(blank, rel)
		default:
			text = append(text, rel)
		}
	}
	switch len(text) {
	case 1:
		return text
	case 0:
		if len(blank) > 0 {
			return blank[:1]
		}
		if len(missing) > 0 {
			return missing[:1]
		}
		return []string{path}
	default:
		return nil
	}
}

func (t *readRangeTool) listNameMatches(path string) (string, error) {
	name, _ := bareFileName(path)
	var buf strings.Builder
	fmt.Fprintf(&buf, "%q matches more than one file in %s. Read one of these paths:\n", path, t.ws.Root())
	for _, match := range findNamedFiles(t.ws.Root(), name) {
		rel, err := filepath.Rel(t.ws.Root(), match)
		if err != nil {
			continue
		}
		rel = filepath.ToSlash(rel)
		body, err := t.rawText(rel)
		if err != nil || strings.TrimSpace(body) == "" {
			continue
		}
		fmt.Fprintf(&buf, "- %s\n", rel)
	}
	return strings.TrimRight(buf.String(), "\n"), nil
}

func (t *readRangeTool) rawText(path string) (string, error) {
	resolved, err := t.ws.ResolveExisting(path)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", err
	}
	if info.IsDir() {
		return "", fmt.Errorf("%q is a directory", path)
	}
	raw, err := os.ReadFile(resolved)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// ProjectText reads a project file from disk. A same-named file that has text
// is chosen over an empty file. The editor buffer is not consulted.
func ProjectText(root, request string) (rel, content string, err error) {
	ws, err := safety.NewWorkspace(root)
	if err != nil {
		return "", "", err
	}
	t := &readRangeTool{ws: ws}
	paths := t.readCandidates(request)
	if len(paths) == 0 {
		listed, _ := t.listNameMatches(request)
		return "", "", errors.New(listed)
	}
	blank := ""
	var last error
	for _, path := range paths {
		body, err := t.rawText(path)
		if err == nil && strings.TrimSpace(body) != "" {
			return path, body, nil
		}
		if err == nil {
			blank = path
			continue
		}
		last = err
	}
	if blank != "" {
		return blank, "", nil
	}
	if last == nil {
		last = fmt.Errorf("%q was not found in %s", request, ws.Root())
	}
	return "", "", last
}

func (t *readRangeTool) readFromDisk(path string, startLine, maxLines int) (string, error) {
	resolved, err := t.ws.ResolveExisting(path)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", fmt.Errorf("stat %q: %w", path, err)
	}
	if info.IsDir() {
		return "", fmt.Errorf("%q is a directory; use list_dir instead", path)
	}
	if info.Size() > maxInspectFileBytes {
		return "", fmt.Errorf("file %q is %d bytes (limit %d); use search_text to locate relevant lines",
			path, info.Size(), maxInspectFileBytes)
	}

	raw, err := os.ReadFile(resolved)
	if err != nil {
		return "", fmt.Errorf("read %q: %w", path, err)
	}
	if bytes.IndexByte(raw, 0) != -1 {
		return "", fmt.Errorf("file %q appears to be binary", path)
	}
	if strings.TrimSpace(string(raw)) == "" {
		return "", errBlankFile
	}

	sliced, totalLines, truncated := textutil.SliceLines(string(raw), startLine, maxLines)
	if totalLines == 0 {
		return fmt.Sprintf("%s (empty file)", path), nil
	}
	if sliced == "" {
		return fmt.Sprintf("%s: start_line %d exceeds total lines (%d)", path, startLine, totalLines), nil
	}

	lineCount := strings.Count(sliced, "\n") + 1
	endLine := startLine + lineCount - 1
	header := fmt.Sprintf("%s (lines %d-%d of %d", path, startLine, endLine, totalLines)
	if truncated {
		header += ", more available"
	}
	header += "):\n"
	return header + numberLines(sliced, startLine), nil
}

func bareFileName(path string) (string, bool) {
	path = strings.TrimSpace(path)
	path = strings.TrimPrefix(path, "./")
	if path == "" || filepath.IsAbs(path) {
		return "", false
	}
	path = filepath.Clean(path)
	if path == "." || strings.Contains(path, string(filepath.Separator)) {
		return "", false
	}
	return path, true
}

// uniqueSuffixFile finds the one workspace file whose path ends with rel,
// when rel itself does not exist.
func uniqueSuffixFile(root, rel string) (string, bool) {
	rel = filepath.ToSlash(strings.TrimPrefix(strings.TrimSpace(rel), "./"))
	if rel == "" || strings.HasPrefix(rel, "/") || strings.Contains(rel, "..") || !strings.Contains(rel, "/") {
		return "", false
	}
	if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel))); err == nil {
		return "", false
	}
	var hits []string
	for _, match := range findNamedFiles(root, filepath.Base(rel)) {
		r, err := filepath.Rel(root, match)
		if err != nil {
			continue
		}
		r = filepath.ToSlash(r)
		if strings.HasSuffix(r, "/"+rel) {
			hits = append(hits, r)
		}
	}
	if len(hits) != 1 {
		return "", false
	}
	return hits[0], true
}

func findNamedFiles(root, name string) []string {
	var hits []string
	visited := 0
	_ = filepath.WalkDir(root, func(candidate string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		visited++
		if visited > 8000 {
			return fs.SkipAll
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "node_modules", "vendor", "dist", ".minig":
				if candidate != root {
					return filepath.SkipDir
				}
			}
			return nil
		}
		if strings.EqualFold(d.Name(), name) {
			hits = append(hits, candidate)
			if len(hits) >= 8 {
				return fs.SkipAll
			}
		}
		return nil
	})
	return hits
}

func numberLines(sliced string, start int) string {
	trimmed := strings.TrimSuffix(sliced, "\n")
	if trimmed == "" {
		return ""
	}
	lines := strings.Split(trimmed, "\n")
	var buf strings.Builder
	for i, line := range lines {
		fmt.Fprintf(&buf, "%6d|%s\n", start+i, line)
	}
	return buf.String()
}

// --- search_text ---

type searchTextTool struct {
	ws *safety.Workspace
}

func (t *searchTextTool) Name() string   { return "search_text" }
func (t *searchTextTool) ReadOnly() bool { return true }
func (t *searchTextTool) Description() string {
	return "Search for a case-insensitive text substring across workspace files and return matching file:line snippets."
}
func (t *searchTextTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"required": ["query"],
		"properties": {
			"query": {"type": "string", "description": "Substring to search for"},
			"path": {"type": "string", "description": "Optional path relative to the working directory (default '.')"},
			"max_hits": {"type": "integer", "description": "Maximum matching lines to return (default 25, max 50)"}
		}
	}`)
}

func (t *searchTextTool) Execute(ctx context.Context, rawArgs json.RawMessage) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	var args struct {
		Query   string `json:"query"`
		Path    string `json:"path"`
		MaxHits int    `json:"max_hits"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return "", fmt.Errorf("parse search_text arguments: %w", err)
	}
	query := strings.ToLower(strings.TrimSpace(args.Query))
	if query == "" {
		return "", errors.New("query must not be empty")
	}
	if strings.TrimSpace(args.Path) == "" {
		args.Path = "."
	}
	if args.MaxHits <= 0 {
		args.MaxHits = defaultSearchHits
	}
	if args.MaxHits > maxSearchHits {
		args.MaxHits = maxSearchHits
	}

	startPath, err := t.ws.ResolveExisting(args.Path)
	if err != nil {
		return "", err
	}

	var hits []string
	stopWalk := errors.New("max hits reached")

	walkErr := filepath.WalkDir(startPath, func(path string, d fs.DirEntry, err error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err != nil {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			if d.Name() == ".git" || d.Name() == "node_modules" || d.Name() == "vendor" {
				return filepath.SkipDir
			}
			return nil
		}

		info, err := d.Info()
		if err != nil || !info.Mode().IsRegular() || info.Size() == 0 || info.Size() > maxInspectFileBytes {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil || bytes.IndexByte(raw, 0) != -1 {
			return nil
		}

		rel, err := filepath.Rel(t.ws.Root(), path)
		if err != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)

		normalized := strings.ReplaceAll(string(raw), "\r\n", "\n")
		lines := strings.Split(normalized, "\n")
		for idx, line := range lines {
			if strings.Contains(strings.ToLower(line), query) {
				snippet := strings.TrimSpace(line)
				if len(snippet) > 160 {
					snippet = snippet[:160] + "..."
				}
				hits = append(hits, fmt.Sprintf("%s:%d: %s", rel, idx+1, snippet))
				if len(hits) >= args.MaxHits {
					return stopWalk
				}
			}
		}
		return nil
	})
	if walkErr != nil && !errors.Is(walkErr, stopWalk) {
		return "", walkErr
	}

	if len(hits) == 0 {
		return fmt.Sprintf("no matches found for %q", args.Query), nil
	}
	return strings.Join(hits, "\n"), nil
}

// --- write_file ---

type writeFileTool struct {
	ws *safety.Workspace
}

func (t *writeFileTool) Name() string   { return "write_file" }
func (t *writeFileTool) ReadOnly() bool { return false }
func (t *writeFileTool) Description() string {
	return "Create or overwrite a UTF-8 text file inside the workspace, including parent directories. Use create_file when the file must not already exist, and edit_file to change a unique snippet."
}
func (t *writeFileTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"required": ["path", "content"],
		"properties": {
			"path": {"type": "string", "description": "File path relative to the working directory"},
			"content": {"type": "string", "description": "Complete text content to write"}
		}
	}`)
}

func (t *writeFileTool) Execute(ctx context.Context, rawArgs json.RawMessage) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	var args struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return "", fmt.Errorf("parse write_file arguments: %w", err)
	}
	if strings.TrimSpace(args.Path) == "" {
		return "", errors.New("path is required")
	}

	if del := EditorDelegateFrom(ctx); del != nil && del.SupportsWrite() {
		if _, err := del.WriteTextFile(ctx, args.Path, args.Content); err != nil {
			return "", err
		}
		return fmt.Sprintf("wrote %d bytes to %s via IDE", len(args.Content), args.Path), nil
	}

	resolved, err := t.ws.Resolve(args.Path)
	if err != nil {
		return "", err
	}
	if resolved == t.ws.Root() {
		return "", errors.New("cannot overwrite workspace root directory")
	}
	if info, err := os.Stat(resolved); err == nil && info.IsDir() {
		return "", fmt.Errorf("cannot overwrite directory %q", args.Path)
	}

	if err := os.MkdirAll(filepath.Dir(resolved), 0o755); err != nil {
		return "", fmt.Errorf("create parent directories: %w", err)
	}
	if err := os.WriteFile(resolved, []byte(args.Content), 0o644); err != nil {
		return "", fmt.Errorf("write %q: %w", args.Path, err)
	}
	return fmt.Sprintf("wrote %d bytes to %s", len(args.Content), args.Path), nil
}

// --- edit_file ---

type editFileTool struct {
	ws *safety.Workspace
}

func (t *editFileTool) Name() string   { return "edit_file" }
func (t *editFileTool) ReadOnly() bool { return false }
func (t *editFileTool) Description() string {
	return "Replace one exact snippet in an existing file. Read the file first and copy old_text with its original indentation. old_text must match once."
}
func (t *editFileTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"required": ["path", "old_text", "new_text"],
		"properties": {
			"path": {"type": "string", "description": "File path relative to the working directory"},
			"old_text": {"type": "string", "description": "Exact existing text snippet to replace (must match once)"},
			"new_text": {"type": "string", "description": "Replacement text"}
		}
	}`)
}

func (t *editFileTool) Execute(ctx context.Context, rawArgs json.RawMessage) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	var args struct {
		Path    string `json:"path"`
		OldText string `json:"old_text"`
		NewText string `json:"new_text"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return "", fmt.Errorf("parse edit_file arguments: %w", err)
	}
	if strings.TrimSpace(args.Path) == "" {
		return "", errors.New("path is required")
	}
	if args.OldText == "" {
		return "", errors.New("old_text must not be empty")
	}
	if args.OldText == args.NewText {
		return "", errors.New("old_text and new_text are identical")
	}

	if del := EditorDelegateFrom(ctx); del != nil && del.SupportsRead() && del.SupportsWrite() {
		if match, ok := uniqueSuffixFile(t.ws.Root(), args.Path); ok {
			args.Path = match
		}
		return editViaEditor(ctx, del, args.Path, args.OldText, args.NewText)
	}

	resolved, err := t.ws.ResolveExisting(args.Path)
	if err != nil {
		// A path missing its leading directories ("cart/cart.go") names the
		// one file it can only mean.
		match, ok := uniqueSuffixFile(t.ws.Root(), args.Path)
		if !ok {
			return "", err
		}
		if resolved, err = t.ws.ResolveExisting(match); err != nil {
			return "", err
		}
		args.Path = match
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", fmt.Errorf("stat %q: %w", args.Path, err)
	}
	if info.IsDir() {
		return "", fmt.Errorf("cannot edit directory %q", args.Path)
	}
	if info.Size() > maxInspectFileBytes {
		return "", fmt.Errorf("file %q exceeds %d byte edit limit", args.Path, maxInspectFileBytes)
	}

	raw, err := os.ReadFile(resolved)
	if err != nil {
		return "", fmt.Errorf("read %q: %w", args.Path, err)
	}
	if bytes.IndexByte(raw, 0) != -1 {
		return "", fmt.Errorf("file %q appears to be binary", args.Path)
	}

	content := string(raw)
	matches := strings.Count(content, args.OldText)
	if matches == 0 {
		diag := findEditMismatchDiagnostic(content, args.OldText)
		return "", fmt.Errorf("old_text not found in %q; %s", args.Path, diag)
	}
	if matches > 1 {
		return "", fmt.Errorf("old_text matched %d locations in %q; include more surrounding context lines", matches, args.Path)
	}

	updated := strings.Replace(content, args.OldText, args.NewText, 1)
	if err := os.WriteFile(resolved, []byte(updated), info.Mode().Perm()); err != nil {
		return "", fmt.Errorf("write %q: %w", args.Path, err)
	}

	oldLines := strings.Count(args.OldText, "\n") + 1
	newLines := strings.Count(args.NewText, "\n") + 1
	return fmt.Sprintf("edited %s (replaced %d line(s) with %d line(s))", args.Path, oldLines, newLines), nil
}

func findEditMismatchDiagnostic(content, oldText string) string {
	oldLines := strings.Split(strings.ReplaceAll(oldText, "\r\n", "\n"), "\n")
	var targetSnippet string
	for _, l := range oldLines {
		trimmed := strings.TrimSpace(l)
		if len(trimmed) > 4 {
			targetSnippet = trimmed
			break
		}
	}
	if targetSnippet == "" {
		return "inspect exact lines with read_range first"
	}

	contentLines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	for idx, line := range contentLines {
		if strings.Contains(strings.TrimSpace(line), targetSnippet) {
			return fmt.Sprintf("DIAGNOSTIC: similar content found near line %d (whitespace/indentation mismatch suspected). Inspect with read_range around line %d before editing.", idx+1, idx+1)
		}
	}
	return "inspect exact lines with read_range first"
}

// --- file_info ---

type fileInfoTool struct {
	ws *safety.Workspace
}

func (t *fileInfoTool) Name() string   { return "file_info" }
func (t *fileInfoTool) ReadOnly() bool { return true }
func (t *fileInfoTool) Description() string {
	return "Inspect file metadata including size in bytes, line count, permissions, and modification time."
}
func (t *fileInfoTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"required": ["path"],
		"properties": {
			"path": {"type": "string", "description": "File or directory path relative to the working directory"}
		}
	}`)
}

func (t *fileInfoTool) Execute(ctx context.Context, rawArgs json.RawMessage) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	var args struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return "", fmt.Errorf("parse file_info arguments: %w", err)
	}
	if strings.TrimSpace(args.Path) == "" {
		return "", errors.New("path is required")
	}

	resolved, err := t.ws.ResolveExisting(args.Path)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", fmt.Errorf("stat %q: %w", args.Path, err)
	}

	if info.IsDir() {
		return fmt.Sprintf("path: %s\ntype: directory\npermissions: %s\nmodified: %s",
			args.Path, info.Mode().Perm(), info.ModTime().UTC().Format(time.RFC3339)), nil
	}

	raw, err := os.ReadFile(resolved)
	if err != nil {
		return "", fmt.Errorf("read %q: %w", args.Path, err)
	}

	isBinary := bytes.IndexByte(raw, 0) != -1
	fileType := "text"
	lineCount := 0
	if isBinary {
		fileType = "binary"
	} else {
		lineCount = strings.Count(string(raw), "\n")
		if len(raw) > 0 && !strings.HasSuffix(string(raw), "\n") {
			lineCount++
		}
	}

	return fmt.Sprintf("path: %s\ntype: %s\nsize: %d bytes\nlines: %d\npermissions: %s\nmodified: %s",
		args.Path, fileType, info.Size(), lineCount, info.Mode().Perm(), info.ModTime().UTC().Format(time.RFC3339)), nil
}

// --- append_file ---

type appendFileTool struct {
	ws *safety.Workspace
}

func (t *appendFileTool) Name() string   { return "append_file" }
func (t *appendFileTool) ReadOnly() bool { return false }
func (t *appendFileTool) Description() string {
	return "Append UTF-8 text content to the end of a file inside the workspace, creating parent directories if needed."
}
func (t *appendFileTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"required": ["path", "content"],
		"properties": {
			"path": {"type": "string", "description": "File path relative to the working directory"},
			"content": {"type": "string", "description": "Text content to append"}
		}
	}`)
}

func (t *appendFileTool) Execute(ctx context.Context, rawArgs json.RawMessage) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	var args struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return "", fmt.Errorf("parse append_file arguments: %w", err)
	}
	if strings.TrimSpace(args.Path) == "" {
		return "", errors.New("path is required")
	}

	resolved, err := t.ws.Resolve(args.Path)
	if err != nil {
		return "", err
	}
	if resolved == t.ws.Root() {
		return "", errors.New("cannot append to workspace root directory")
	}
	if info, err := os.Stat(resolved); err == nil && info.IsDir() {
		return "", fmt.Errorf("cannot append to directory %q", args.Path)
	}

	if err := os.MkdirAll(filepath.Dir(resolved), 0o755); err != nil {
		return "", fmt.Errorf("create parent directories: %w", err)
	}

	f, err := os.OpenFile(resolved, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return "", fmt.Errorf("open %q: %w", args.Path, err)
	}
	defer f.Close()

	n, err := f.WriteString(args.Content)
	if err != nil {
		return "", fmt.Errorf("append %q: %w", args.Path, err)
	}
	return fmt.Sprintf("appended %d bytes to %s", n, args.Path), nil
}

// --- delete_file ---

type deleteFileTool struct {
	ws *safety.Workspace
}

func (t *deleteFileTool) Name() string   { return "delete_file" }
func (t *deleteFileTool) ReadOnly() bool { return false }
func (t *deleteFileTool) Description() string {
	return "Safely delete a regular file inside the workspace."
}
func (t *deleteFileTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"required": ["path"],
		"properties": {
			"path": {"type": "string", "description": "File path relative to the working directory"}
		}
	}`)
}

func (t *deleteFileTool) Execute(ctx context.Context, rawArgs json.RawMessage) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	var args struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return "", fmt.Errorf("parse delete_file arguments: %w", err)
	}
	if strings.TrimSpace(args.Path) == "" {
		return "", errors.New("path is required")
	}

	resolved, err := t.ws.ResolveExisting(args.Path)
	if err != nil {
		return "", err
	}
	if resolved == t.ws.Root() {
		return "", errors.New("cannot delete workspace root directory")
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", fmt.Errorf("stat %q: %w", args.Path, err)
	}
	if info.IsDir() {
		return "", fmt.Errorf("cannot delete directory %q with delete_file", args.Path)
	}

	if err := os.Remove(resolved); err != nil {
		return "", fmt.Errorf("delete %q: %w", args.Path, err)
	}
	return fmt.Sprintf("deleted file %s", args.Path), nil
}
