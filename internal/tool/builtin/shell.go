package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/semay-cli/minig-v0/internal/safety"
)

const (
	defaultTerminalTimeout = 30 * time.Second
	maxTerminalTimeout     = 5 * time.Minute
	maxTerminalOutputBytes = 7 * 1024
)

var (
	bgMu        sync.Mutex
	bgBySession = map[string][]*exec.Cmd{}
)

// StopBackground terminates processes started with workspace_terminal background=true.
func StopBackground(sessionID string) {
	if sessionID == "" {
		return
	}
	bgMu.Lock()
	cmds := bgBySession[sessionID]
	delete(bgBySession, sessionID)
	bgMu.Unlock()
	for _, cmd := range cmds {
		if cmd == nil || cmd.Process == nil {
			continue
		}
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		_ = cmd.Process.Kill()
	}
}

type workspaceTerminalTool struct {
	ws *safety.Workspace
}

func (t *workspaceTerminalTool) Name() string   { return "workspace_terminal" }
func (t *workspaceTerminalTool) ReadOnly() bool { return false }
func (t *workspaceTerminalTool) Description() string {
	return "Run a shell command in the workspace. Supports cwd, timeout_seconds, and background=true for a long-running preview server. stdout and stderr are captured together, keeping the end of long logs."
}

func (t *workspaceTerminalTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"required": ["command"],
		"properties": {
			"command": {"type": "string", "description": "Shell command line to execute"},
			"cwd": {"type": "string", "description": "Working directory inside the workspace (default .)"},
			"timeout_seconds": {"type": "integer", "description": "Timeout in seconds (default 30, max 300)"},
			"background": {"type": "boolean", "description": "Start the command and return without waiting. Use for vite preview."}
		}
	}`)
}

func (t *workspaceTerminalTool) Execute(ctx context.Context, rawArgs json.RawMessage) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}

	var args struct {
		Command        string `json:"command"`
		Cwd            string `json:"cwd"`
		TimeoutSeconds int    `json:"timeout_seconds"`
		Background     bool   `json:"background"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return "", fmt.Errorf("parse workspace_terminal arguments: %w", err)
	}

	cmdStr := strings.TrimSpace(args.Command)
	if cmdStr == "" {
		return "", errors.New("command must not be empty")
	}

	// Safety check: block destructive commands that target system root or hardware
	lower := strings.ToLower(cmdStr)
	dangerous := []string{"rm -rf /", "rm -rf /*", "mkfs", "dd if=/dev", ":(){ :|:& };:", "shutdown", "reboot"}
	for _, d := range dangerous {
		if strings.Contains(lower, d) {
			return "", fmt.Errorf("command rejected: dangerous pattern %q detected", d)
		}
	}

	dir := t.ws.Root()
	if cwd := strings.TrimSpace(args.Cwd); cwd != "" && cwd != "." {
		resolved, err := t.ws.Resolve(cwd)
		if err != nil {
			return "", err
		}
		dir = resolved
	}

	if args.Background {
		cmd := exec.Command("sh", "-c", cmdStr)
		cmd.Dir = dir
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := cmd.Start(); err != nil {
			return "", fmt.Errorf("start background command: %w", err)
		}
		go func() { _ = cmd.Wait() }()
		session := docSession(ctx)
		bgMu.Lock()
		bgBySession[session] = append(bgBySession[session], cmd)
		bgMu.Unlock()
		noteCommandVerification(ctx, cmdStr, "", false)
		return fmt.Sprintf("started pid %d in background\ncwd: %s", cmd.Process.Pid, dir), nil
	}

	timeout := defaultTerminalTimeout
	if args.TimeoutSeconds > 0 {
		timeout = time.Duration(args.TimeoutSeconds) * time.Second
		if timeout > maxTerminalTimeout {
			timeout = maxTerminalTimeout
		}
	}

	cmdCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var output string
	var runErr error
	exitCode := 0
	ran := false
	if del := EditorDelegateFrom(ctx); del != nil && del.SupportsTerminal() {
		// The IDE runs the command in its terminal; the delegate waits for the
		// exit and returns the real output, so checks are judged the same way
		// as a local run. A terminal the IDE cannot provide falls back to a
		// local run.
		out, err := del.CreateTerminal(cmdCtx, cmdStr, dir)
		var exitErr *TerminalExitError
		switch {
		case err == nil:
			output, ran = out, true
		case errors.As(err, &exitErr):
			output, runErr, exitCode, ran = out, err, exitErr.Code, true
		case cmdCtx.Err() != nil:
			output, runErr, ran = out, err, true
		}
	}
	if !ran {
		cmd := exec.CommandContext(cmdCtx, "sh", "-c", cmdStr)
		cmd.Dir = dir
		raw, err := cmd.CombinedOutput()
		output, runErr = string(raw), err
		if cmd.ProcessState != nil {
			exitCode = cmd.ProcessState.ExitCode()
		}
	}

	outStr := keepTail(output, maxTerminalOutputBytes)

	if errors.Is(cmdCtx.Err(), context.DeadlineExceeded) {
		return fmt.Sprintf("Command timed out after %s\nPartial output:\n%s", timeout, outStr),
			errors.New("command execution timed out")
	}

	if runErr != nil {
		return fmt.Sprintf("Exit code: %d (FAILED)\n%s", exitCode, outStr),
			fmt.Errorf("command exited with code %d: %s", exitCode, strings.TrimSpace(outStr))
	}
	noteCommandVerification(ctx, cmdStr, outStr, false)

	if strings.TrimSpace(outStr) == "" {
		return fmt.Sprintf("Exit code: %d (completed with no output)", exitCode), nil
	}

	return fmt.Sprintf("Exit code: %d\n%s", exitCode, strings.TrimRight(outStr, "\n")), nil
}

func keepTail(s string, maxBytes int) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	if len(s) <= maxBytes {
		return s
	}
	tail := s[len(s)-maxBytes:]
	if i := strings.IndexByte(tail, '\n'); i >= 0 && i < len(tail)-1 {
		tail = tail[i+1:]
	}
	return "...[earlier output omitted]\n" + tail
}
