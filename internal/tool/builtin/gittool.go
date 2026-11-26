package builtin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/semay-cli/minig-v0/internal/safety"
	"github.com/semay-cli/minig-v0/internal/textutil"
)

type gitTool struct {
	ws         *safety.Workspace
	allowWrite bool
}

func (t *gitTool) Name() string { return "git" }
func (t *gitTool) ReadOnly() bool {
	return !t.allowWrite
}
func (t *gitTool) Description() string {
	return "Inspect and change the workspace git repository. Read actions: status, diff, log, show, blame, branch. Write actions, only when writes are enabled: add, commit, checkout. Never force-pushes or resets history."
}
func (t *gitTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"required": ["action"],
		"properties": {
			"action": {"type": "string", "description": "status, diff, log, show, blame, branch, add, commit, or checkout"},
			"path": {"type": "string", "description": "Path relative to the working directory for diff, blame, or add"},
			"paths": {"type": "array", "items": {"type": "string"}, "description": "Paths to git add"},
			"rev": {"type": "string", "description": "Revision for show or log (default HEAD)"},
			"staged": {"type": "boolean", "description": "When true, diff the index"},
			"limit": {"type": "integer", "description": "Number of log commits (default 20, max 50)"},
			"message": {"type": "string", "description": "Commit message"},
			"branch": {"type": "string", "description": "Branch name for checkout or branch creation"},
			"create": {"type": "boolean", "description": "Create the branch during checkout"},
			"start_line": {"type": "integer", "description": "1-based blame start line"},
			"end_line": {"type": "integer", "description": "1-based blame end line"}
		}
	}`)
}

func (t *gitTool) Execute(ctx context.Context, rawArgs json.RawMessage) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if _, err := exec.LookPath("git"); err != nil {
		return "", errors.New("git is not installed")
	}
	var args struct {
		Action    string   `json:"action"`
		Path      string   `json:"path"`
		Paths     []string `json:"paths"`
		Rev       string   `json:"rev"`
		Staged    bool     `json:"staged"`
		Limit     int      `json:"limit"`
		Message   string   `json:"message"`
		Branch    string   `json:"branch"`
		Create    bool     `json:"create"`
		StartLine int      `json:"start_line"`
		EndLine   int      `json:"end_line"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return "", fmt.Errorf("parse git arguments: %w", err)
	}
	action := strings.ToLower(strings.TrimSpace(args.Action))
	switch action {
	case "status":
		return t.run(ctx, "status", "--short", "--branch")
	case "diff":
		cmd := []string{"diff", "--stat", "-p"}
		if args.Staged {
			cmd = append(cmd, "--cached")
		}
		if strings.TrimSpace(args.Path) != "" {
			rel, err := t.relPath(args.Path, false)
			if err != nil {
				return "", err
			}
			cmd = append(cmd, "--", rel)
		}
		return t.run(ctx, cmd...)
	case "log":
		n := args.Limit
		if n <= 0 {
			n = 20
		}
		if n > 50 {
			n = 50
		}
		cmd := []string{"log", "-n", fmt.Sprint(n), "--oneline", "--decorate"}
		if strings.TrimSpace(args.Rev) != "" {
			rev, err := safeRev(args.Rev)
			if err != nil {
				return "", err
			}
			cmd = append(cmd, rev)
		}
		return t.run(ctx, cmd...)
	case "show":
		rev := strings.TrimSpace(args.Rev)
		if rev == "" {
			rev = "HEAD"
		}
		rev, err := safeRev(rev)
		if err != nil {
			return "", err
		}
		return t.run(ctx, "show", "--stat", "--format=fuller", "--max-count=1", rev)
	case "blame":
		if strings.TrimSpace(args.Path) == "" {
			return "", errors.New("path is required for blame")
		}
		rel, err := t.relPath(args.Path, true)
		if err != nil {
			return "", err
		}
		cmd := []string{"blame", "-w"}
		if args.StartLine > 0 || args.EndLine > 0 {
			start, end := args.StartLine, args.EndLine
			if start < 1 {
				start = 1
			}
			if end < start {
				end = start
			}
			cmd = append(cmd, "-L", fmt.Sprintf("%d,%d", start, end))
		}
		cmd = append(cmd, "--", rel)
		return t.run(ctx, cmd...)
	case "branch":
		if strings.TrimSpace(args.Branch) == "" {
			return t.run(ctx, "branch", "-vv")
		}
		if !t.allowWrite {
			return "", errors.New("creating a branch requires workspace writes")
		}
		name, err := safeRev(args.Branch)
		if err != nil {
			return "", err
		}
		return t.run(ctx, "branch", name)
	case "add":
		if !t.allowWrite {
			return "", errors.New("git add requires workspace writes")
		}
		paths := args.Paths
		if strings.TrimSpace(args.Path) != "" {
			paths = append(paths, args.Path)
		}
		if len(paths) == 0 {
			return "", errors.New("path or paths is required for git add")
		}
		cmd := []string{"add", "--"}
		for _, p := range paths {
			rel, err := t.relPath(p, false)
			if err != nil {
				return "", err
			}
			cmd = append(cmd, rel)
		}
		return t.run(ctx, cmd...)
	case "commit":
		if !t.allowWrite {
			return "", errors.New("git commit requires workspace writes")
		}
		msg := strings.TrimSpace(args.Message)
		if msg == "" {
			return "", errors.New("message is required for commit")
		}
		if strings.Contains(msg, "\x00") || len(msg) > 4000 {
			return "", errors.New("commit message is empty, too long, or contains a NUL")
		}
		return t.run(ctx, "commit", "-m", msg)
	case "checkout":
		if !t.allowWrite {
			return "", errors.New("git checkout requires workspace writes")
		}
		name, err := safeRev(args.Branch)
		if err != nil {
			return "", err
		}
		if args.Create {
			return t.run(ctx, "checkout", "-b", name)
		}
		return t.run(ctx, "checkout", name)
	default:
		return "", fmt.Errorf("unsupported git action %q", args.Action)
	}
}

func (t *gitTool) relPath(target string, mustExist bool) (string, error) {
	var (
		abs string
		err error
	)
	if mustExist {
		abs, err = t.ws.ResolveExisting(target)
	} else {
		abs, err = t.ws.Resolve(target)
	}
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(t.ws.Root(), abs)
	if err != nil {
		return "", err
	}
	rel = filepath.ToSlash(rel)
	if rel == "." {
		return "", errors.New("path must name a file or directory inside the workspace, not the root")
	}
	return rel, nil
}

func safeRev(rev string) (string, error) {
	rev = strings.TrimSpace(rev)
	if rev == "" {
		return "", errors.New("revision is required")
	}
	if strings.HasPrefix(rev, "-") || strings.ContainsAny(rev, " \t\r\n\x00~^:@\\") {
		return "", fmt.Errorf("revision %q is not allowed", rev)
	}
	if rev == "." || rev == ".." || strings.Contains(rev, "..") {
		return "", fmt.Errorf("revision %q is not allowed", rev)
	}
	return rev, nil
}

func (t *gitTool) run(ctx context.Context, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = t.ws.Root()
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	out := strings.TrimSpace(stdout.String())
	errText := strings.TrimSpace(stderr.String())
	if err != nil {
		msg := errText
		if msg == "" {
			msg = out
		}
		if msg == "" {
			msg = err.Error()
		}
		return "", fmt.Errorf("git %s: %s", args[0], msg)
	}
	if out == "" && errText != "" {
		out = errText
	}
	if out == "" {
		return fmt.Sprintf("git %s completed", args[0]), nil
	}
	return textutil.TruncateBytes(out, 12*1024), nil
}
