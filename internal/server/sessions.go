package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/semay-cli/minig-v0/internal/agent"
	"github.com/semay-cli/minig-v0/internal/tool/builtin"
)

// A session is one conversation, like a Zed thread: the same session_id on
// every request links a plan, its "yes" and later "continue"/"move on"
// messages. The task history itself lives in the project's .minig folder;
// the server only keeps which turn is running and the session's scratchpad.

const (
	sessionIdle    = 2 * time.Hour
	previousTurnGo = 10 * time.Second
)

var sessionName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{5,63}$`)

type httpSession struct {
	cancel context.CancelFunc // set while a turn runs
	done   chan struct{}
	used   time.Time
}

// sessionID is the client's session_id, or a new one when it sent none.
func sessionID(requested string) (string, error) {
	requested = strings.TrimSpace(requested)
	if requested == "" {
		return "sess-" + strings.TrimPrefix(generateRunID(), "run-"), nil
	}
	if !sessionName.MatchString(requested) {
		return "", errors.New("session_id must be 6-64 letters, digits, '.', '_' or '-'")
	}
	return requested, nil
}

// startTurn runs one request in a session. A new message in a session stops
// the turn still running there, as in Zed, so two runs never build the same
// project at once. The returned func ends the turn.
func (s *Server) startTurn(parent context.Context, id string) (context.Context, func()) {
	ctx, cancel := context.WithCancel(parent)
	turn := &httpSession{cancel: cancel, done: make(chan struct{}), used: time.Now()}

	s.sessMu.Lock()
	s.sweepLocked(time.Now())
	prev := s.sessions[id]
	s.sessions[id] = turn
	s.sessMu.Unlock()

	if prev != nil && prev.cancel != nil {
		prev.cancel()
		select {
		case <-prev.done:
		case <-time.After(previousTurnGo):
		}
	}
	return ctx, func() {
		cancel()
		close(turn.done)
		s.sessMu.Lock()
		turn.cancel = nil
		turn.used = time.Now()
		s.sessMu.Unlock()
	}
}

// sweepLocked forgets sessions idle for longer than sessionIdle.
func (s *Server) sweepLocked(now time.Time) {
	for id, sess := range s.sessions {
		if sess.cancel == nil && now.Sub(sess.used) > sessionIdle {
			delete(s.sessions, id)
			builtin.CleanupScratchpad(id)
		}
	}
}

// projectDir is the folder a local-workspace request works in: the
// server's workspace, a folder inside it named by the request, or the
// project the prompt points at (a path in it, or the folder holding the
// plan being continued), as Zed's agent picks it. It never leaves the
// server's workspace.
func (s *Server) projectDir(requested, goal string) (string, error) {
	root, err := filepath.EvalSymlinks(s.cfg.WorkspaceRoot)
	if err != nil {
		return "", fmt.Errorf("server workspace: %w", err)
	}
	dir := root
	if requested = strings.TrimSpace(requested); requested != "" {
		p := requested
		if !filepath.IsAbs(p) {
			p = filepath.Join(root, p)
		}
		real, err := filepath.EvalSymlinks(p)
		if err != nil {
			return "", fmt.Errorf("workspace %q does not exist inside the server workspace", requested)
		}
		if info, err := os.Stat(real); err != nil || !info.IsDir() {
			return "", fmt.Errorf("workspace %q is not a folder", requested)
		}
		if !within(root, real) {
			return "", fmt.Errorf("workspace %q is outside the server workspace %s", requested, root)
		}
		dir = real
	}
	if picked := agent.ResolveWorkspace(dir, goal); picked != "" {
		if real, err := filepath.EvalSymlinks(picked); err == nil && within(root, real) {
			dir = real
		}
	}
	return dir, nil
}

func within(root, p string) bool {
	rel, err := filepath.Rel(root, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}
