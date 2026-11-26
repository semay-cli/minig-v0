package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/semay-cli/minig-v0/internal/checkpoint"
	"github.com/semay-cli/minig-v0/internal/tool/builtin"
)

const buildNudge = "You have not completed verification. Continue executing tools until tsc, npm run build, and runtime checks pass, then call finish_task."

var httpURLPattern = regexp.MustCompile(`https?://[^\s"'<>]+`)

func isBuildGoal(goal string) bool {
	text := strings.ToLower(goal)
	hasStack := strings.Contains(text, "vite") || strings.Contains(text, "tailwind") || strings.Contains(text, "shadcn") || strings.Contains(text, "react-query") || strings.Contains(text, "react query")
	hasWork := strings.Contains(text, "build") || strings.Contains(text, "scaffold") || strings.Contains(text, "generate")
	return hasStack && hasWork
}

func firstURL(goal string) string {
	return strings.TrimRight(httpURLPattern.FindString(goal), ".,);]")
}

func (e *Engine) buildToolsReady() bool {
	names := map[string]bool{}
	for _, name := range e.tools.Names() {
		names[name] = true
	}
	return names["workspace_terminal"] && names["generate_ui"] && names["finish_task"]
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func fileExists(root, rel string) bool {
	info, err := os.Stat(filepath.Join(root, rel))
	return err == nil && !info.IsDir()
}

type checklistItem struct {
	ok   bool
	text string
}

func writeChecklist(root string, ctx context.Context, goal string) {
	if strings.TrimSpace(root) == "" {
		return
	}
	profile := promptProfile(goal)
	items := checklistFor(goal, root, ctx)
	previous := loadRunState(root)
	note := "new"
	hash := promptHash(goal)
	switch {
	case previous.PromptHash == "":
		note = "new"
	case previous.PromptHash == hash:
		note = "resumed"
	default:
		note = "amended"
	}
	next := "finish_task"
	for _, step := range items {
		if !step.ok {
			next = step.text
			break
		}
	}
	var buf strings.Builder
	buf.WriteString("# TODO\n")
	fmt.Fprintf(&buf, "profile: %s\n", profile)
	fmt.Fprintf(&buf, "continuation: %s\n", note)
	fmt.Fprintf(&buf, "next: %s\n", next)
	for _, step := range items {
		mark := " "
		if step.ok {
			mark = "x"
		}
		fmt.Fprintf(&buf, "- [%s] %s\n", mark, step.text)
	}
	_ = os.WriteFile(filepath.Join(root, "TODO.md"), []byte(buf.String()), 0o644)
	state := previous
	state.PromptHash = hash
	state.Profile = profile
	state.SourceMark = sourceMark(root)
	state.Verified = map[string]bool{
		"tsc":   builtin.HasVerified(ctx, "tsc"),
		"build": builtin.HasVerified(ctx, "build"),
	}
	_ = saveRunState(root, state)
}

func checklistFor(goal, root string, ctx context.Context) []checklistItem {
	profile := promptProfile(goal)
	text := strings.ToLower(goal)
	uiReady := profileMatches(root, profile)
	items := []checklistItem{
		{fileExists(root, filepath.Join("spec", "doc.json")), "Download doc.json"},
		{uiReady, "Generate responsive service UI"},
	}
	if profile == "enterprise" {
		if containsAny(text, "router", "sidebar", "shell", "dark mode") {
			items = append(items, checklistItem{uiReady, "Application shell, routing, and theme"})
		}
		if containsAny(text, "crud", "every service", "list pages", "service implementation") {
			items = append(items, checklistItem{uiReady, "Service list, create, detail, edit, and delete"})
		}
		if strings.Contains(text, "dashboard") {
			items = append(items, checklistItem{uiReady, "Dashboard from documented API data"})
		}
		if containsAny(text, "authentication", "login") {
			items = append(items, checklistItem{uiReady, "Authentication from the documented login API"})
		}
		if containsAny(text, ".env", "environment") {
			items = append(items, checklistItem{fileExists(root, ".env.example"), "Environment example"})
		}
		if strings.Contains(text, "readme") {
			items = append(items, checklistItem{fileExists(root, "README.md"), "README with run instructions"})
		}
	}
	items = append(items,
		checklistItem{depsReady(root, profile), "npm install"},
		checklistItem{builtin.HasVerified(ctx, "tsc"), "npx tsc --noEmit"},
		checklistItem{builtin.HasVerified(ctx, "build"), "npm run build"},
		checklistItem{builtin.HasVerified(ctx, "preview"), "Preview HTTP 200"},
		checklistItem{builtin.FinishAccepted(ctx), "finish_task"},
	)
	return items
}

func nextChecklistAction(root string) string {
	return checklistFocus(readChecklist(root))
}

func readChecklist(root string) string {
	if strings.TrimSpace(root) == "" {
		return ""
	}
	for _, name := range []string{"TODO.md", "Todo.md", "todo.md"} {
		raw, err := os.ReadFile(filepath.Join(root, name))
		if err != nil || strings.TrimSpace(string(raw)) == "" {
			continue
		}
		if len(raw) > 6000 {
			raw = raw[:6000]
		}
		return strings.TrimSpace(string(raw))
	}
	return ""
}

func prescribedArgs(task MicroTask) json.RawMessage {
	if len(task.Tools) == 0 {
		return json.RawMessage(`{}`)
	}
	switch task.Tools[0] {
	case "workspace_terminal":
		timeout := task.ForceTimeout
		if timeout <= 0 {
			timeout = 60
		}
		raw, err := json.Marshal(map[string]any{
			"command":         task.ForceCommand,
			"timeout_seconds": timeout,
			"background":      task.ForceBackground,
		})
		if err != nil {
			return json.RawMessage(`{}`)
		}
		return raw
	case "generate_ui":
		profile := task.ForceProfile
		if profile == "" {
			profile = "base"
		}
		raw, err := json.Marshal(map[string]string{"spec_path": task.ForceCommand, "profile": profile, "api_base_url": task.ForceBase})
		if err != nil {
			return json.RawMessage(`{}`)
		}
		return raw
	case "read_range":
		raw, err := json.Marshal(map[string]any{"path": task.ForceCommand, "start_line": 1, "max_lines": 80})
		if err != nil {
			return json.RawMessage(`{}`)
		}
		return raw
	case "finish_task":
		raw, err := json.Marshal(map[string]string{"summary": task.ForceCommand})
		if err != nil {
			return json.RawMessage(`{}`)
		}
		return raw
	default:
		return json.RawMessage(`{}`)
	}
}

func promptProfile(goal string) string {
	text := strings.ToLower(goal)
	signals := []string{
		"react router", "react-router", "zod", "axios", "hook form", "react hook form",
		"recharts", "authentication", "dashboard", "dark mode", "crud",
	}
	score := 0
	for _, signal := range signals {
		if strings.Contains(text, signal) {
			score++
		}
	}
	if score >= 3 {
		return "enterprise"
	}
	return "base"
}

func containsAny(text string, parts ...string) bool {
	for _, part := range parts {
		if strings.Contains(text, part) {
			return true
		}
	}
	return false
}

func profileMatches(root, profile string) bool {
	raw, err := os.ReadFile(filepath.Join(root, ".minig", "ui-profile"))
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(raw)) == profile
}

func depsReady(root, profile string) bool {
	if !fileExists(root, filepath.Join("node_modules", "react", "package.json")) {
		return false
	}
	if profile != "enterprise" {
		return true
	}
	for _, pkg := range []string{"axios", "react-router-dom", "zod", "react-hook-form", "recharts"} {
		if !fileExists(root, filepath.Join("node_modules", pkg, "package.json")) {
			return false
		}
	}
	return true
}

type runState = checkpoint.State

func loadRunState(root string) runState { return checkpoint.Load(root) }

func saveRunState(root string, state runState) error { return checkpoint.Save(root, state) }

func restoreVerification(root string, ctx context.Context) {
	state := loadRunState(root)
	if state.SourceMark == "" || state.SourceMark != sourceMark(root) {
		return
	}
	if state.Verified["tsc"] {
		builtin.MarkVerified(ctx, "tsc")
	}
	if state.Verified["build"] {
		builtin.MarkVerified(ctx, "build")
	}
}

func promptHash(goal string) string { return checkpoint.Hash(goal) }

func sourceMark(root string) string {
	sum := fnv.New64a()
	_ = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if entry.IsDir() {
			switch entry.Name() {
			case "node_modules", "dist", ".git":
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return nil
		}
		if rel == "TODO.md" || rel == filepath.Join(".minig", "state.json") || rel == filepath.Join(".minig", "state.json.tmp") || strings.HasPrefix(rel, "spec"+string(os.PathSeparator)) {
			return nil
		}
		keep := rel == "package.json" || rel == "index.html" || rel == filepath.Join(".minig", "ui-profile") || strings.HasPrefix(rel, "src"+string(os.PathSeparator))
		if !keep {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil || len(raw) > 1<<20 {
			return nil
		}
		_, _ = sum.Write([]byte(rel))
		_, _ = sum.Write(raw)
		return nil
	})
	return strconv.FormatUint(sum.Sum64(), 16)
}
