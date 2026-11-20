package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
)

type boardKey struct{}

// Board stores the session plan and private reasoning for one agent run.
type Board struct {
	mu       sync.Mutex
	items    []planItem
	thoughts []string
}

type planItem struct {
	ID      string `json:"id"`
	Content string `json:"content"`
	Status  string `json:"status"`
}

// NewBoard returns an empty session board.
func NewBoard() *Board { return &Board{} }

// WithBoard attaches a session board to ctx.
func WithBoard(ctx context.Context, board *Board) context.Context {
	if board == nil {
		return ctx
	}
	return context.WithValue(ctx, boardKey{}, board)
}

func boardFrom(ctx context.Context) *Board {
	board, _ := ctx.Value(boardKey{}).(*Board)
	return board
}

// PlanSnapshot returns the current plan as plain text.
func PlanSnapshot(ctx context.Context) string {
	board := boardFrom(ctx)
	if board == nil {
		return ""
	}
	board.mu.Lock()
	defer board.mu.Unlock()
	return formatPlan(board.items)
}

// LastThought returns the most recent recorded thought.
func LastThought(ctx context.Context) string {
	board := boardFrom(ctx)
	if board == nil {
		return ""
	}
	board.mu.Lock()
	defer board.mu.Unlock()
	if len(board.thoughts) == 0 {
		return ""
	}
	return board.thoughts[len(board.thoughts)-1]
}

// RememberThought appends a reasoning note when a board is present.
func RememberThought(ctx context.Context, thought string) {
	board := boardFrom(ctx)
	if board == nil {
		return
	}
	thought = strings.TrimSpace(thought)
	if thought == "" {
		return
	}
	board.mu.Lock()
	defer board.mu.Unlock()
	board.thoughts = append(board.thoughts, thought)
	if len(board.thoughts) > 8 {
		board.thoughts = board.thoughts[len(board.thoughts)-8:]
	}
}

func formatPlan(items []planItem) string {
	if len(items) == 0 {
		return ""
	}
	var buf strings.Builder
	for _, item := range items {
		fmt.Fprintf(&buf, "- [%s] %s: %s\n", item.Status, item.ID, item.Content)
	}
	return strings.TrimRight(buf.String(), "\n")
}

type thinkTool struct{}

func (t *thinkTool) Name() string   { return "think" }
func (t *thinkTool) ReadOnly() bool { return true }
func (t *thinkTool) Description() string {
	return "Record a short private reasoning step before editing files, running SQL, or committing. Does not change the workspace. Call it to decide the next action, then call the real tool."
}
func (t *thinkTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"required": ["thought"],
		"properties": {
			"thought": {"type": "string", "description": "What you believe, what is uncertain, and the single next action"}
		}
	}`)
}

func (t *thinkTool) Execute(ctx context.Context, rawArgs json.RawMessage) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	var args struct {
		Thought string `json:"thought"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return "", fmt.Errorf("parse think arguments: %w", err)
	}
	thought := strings.TrimSpace(args.Thought)
	if thought == "" {
		return "", errors.New("thought must not be empty")
	}
	if len(thought) > 2000 {
		thought = thought[:2000]
	}
	RememberThought(ctx, thought)
	return "thought recorded. take the next action now; do not stop after thinking.", nil
}

type planTool struct{}

func (t *planTool) Name() string   { return "plan" }
func (t *planTool) ReadOnly() bool { return true }
func (t *planTool) Description() string {
	return "Maintain the session task list. action=set replaces the list. action=update changes one item. action=list prints it. Status is pending, in_progress, completed, or cancelled. Keep at most one item in_progress."
}
func (t *planTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"required": ["action"],
		"properties": {
			"action": {"type": "string", "description": "set, update, or list"},
			"id": {"type": "string", "description": "Item id for update"},
			"content": {"type": "string", "description": "Replacement text when updating content"},
			"status": {"type": "string", "description": "pending, in_progress, completed, or cancelled"},
			"items": {
				"type": "array",
				"description": "Full task list for action=set",
				"items": {
					"type": "object",
					"properties": {
						"id": {"type": "string"},
						"content": {"type": "string"},
						"status": {"type": "string"}
					}
				}
			}
		}
	}`)
}

func (t *planTool) Execute(ctx context.Context, rawArgs json.RawMessage) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	board := boardFrom(ctx)
	if board == nil {
		board = NewBoard()
		// Direct callers (tests, MCP) still get a usable one-shot board.
		// Engine runs attach a shared board before tools execute.
	}
	var args struct {
		Action  string     `json:"action"`
		ID      string     `json:"id"`
		Content string     `json:"content"`
		Status  string     `json:"status"`
		Items   []planItem `json:"items"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil {
		return "", fmt.Errorf("parse plan arguments: %w", err)
	}
	action := strings.ToLower(strings.TrimSpace(args.Action))
	board.mu.Lock()
	defer board.mu.Unlock()

	switch action {
	case "list":
		if len(board.items) == 0 {
			return "(plan is empty)", nil
		}
		return formatPlan(board.items), nil
	case "set":
		items, err := normalizePlan(args.Items)
		if err != nil {
			return "", err
		}
		board.items = items
		return formatPlan(board.items), nil
	case "update":
		id := strings.TrimSpace(args.ID)
		if id == "" {
			return "", errors.New("id is required for update")
		}
		next := append([]planItem(nil), board.items...)
		found := false
		for i := range next {
			if next[i].ID != id {
				continue
			}
			found = true
			if strings.TrimSpace(args.Content) != "" {
				next[i].Content = strings.TrimSpace(args.Content)
			}
			if strings.TrimSpace(args.Status) != "" {
				status, err := normalizeStatus(args.Status)
				if err != nil {
					return "", err
				}
				next[i].Status = status
			}
		}
		if !found {
			return "", fmt.Errorf("plan item %q was not found", id)
		}
		if err := oneInProgress(next); err != nil {
			return "", err
		}
		board.items = next
		return formatPlan(board.items), nil
	default:
		return "", fmt.Errorf("unsupported plan action %q", args.Action)
	}
}

func normalizePlan(items []planItem) ([]planItem, error) {
	if len(items) == 0 {
		return nil, errors.New("items must not be empty for action=set")
	}
	if len(items) > 24 {
		return nil, errors.New("plan supports at most 24 items")
	}
	seen := map[string]struct{}{}
	out := make([]planItem, 0, len(items))
	for i, item := range items {
		id := strings.TrimSpace(item.ID)
		if id == "" {
			id = fmt.Sprintf("p%d", i+1)
		}
		if _, ok := seen[id]; ok {
			return nil, fmt.Errorf("duplicate plan id %q", id)
		}
		seen[id] = struct{}{}
		content := strings.TrimSpace(item.Content)
		if content == "" {
			return nil, fmt.Errorf("plan item %q needs content", id)
		}
		status := item.Status
		if strings.TrimSpace(status) == "" {
			status = "pending"
		}
		norm, err := normalizeStatus(status)
		if err != nil {
			return nil, err
		}
		out = append(out, planItem{ID: id, Content: content, Status: norm})
	}
	if err := oneInProgress(out); err != nil {
		return nil, err
	}
	return out, nil
}

func normalizeStatus(status string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "pending", "todo":
		return "pending", nil
	case "in_progress", "in-progress", "doing", "active":
		return "in_progress", nil
	case "completed", "done", "complete":
		return "completed", nil
	case "cancelled", "canceled", "skipped":
		return "cancelled", nil
	default:
		return "", fmt.Errorf("unsupported plan status %q", status)
	}
}

func oneInProgress(items []planItem) error {
	active := 0
	for _, item := range items {
		if item.Status == "in_progress" {
			active++
		}
	}
	if active > 1 {
		return errors.New("keep at most one plan item in_progress")
	}
	return nil
}
