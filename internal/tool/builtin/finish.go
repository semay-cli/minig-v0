package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
)

type verifyState struct {
	flags    map[string]bool
	finished bool
	summary  string
}

var (
	verifyMu        sync.Mutex
	verifyBySession = map[string]*verifyState{}
)

// CleanupVerify drops completion flags for a session.
func CleanupVerify(sessionID string) {
	if sessionID == "" {
		return
	}
	verifyMu.Lock()
	delete(verifyBySession, sessionID)
	verifyMu.Unlock()
}

func verifyBucket(ctx context.Context) *verifyState {
	session := docSession(ctx)
	verifyMu.Lock()
	defer verifyMu.Unlock()
	state := verifyBySession[session]
	if state == nil {
		state = &verifyState{flags: map[string]bool{}}
		verifyBySession[session] = state
	}
	return state
}

// MarkVerified records that a build check passed during this session.
func MarkVerified(ctx context.Context, name string) {
	name = strings.TrimSpace(name)
	if name == "" {
		return
	}
	state := verifyBucket(ctx)
	verifyMu.Lock()
	state.flags[name] = true
	verifyMu.Unlock()
}

// ClearVerified forgets passed checks after files changed under them.
func ClearVerified(ctx context.Context, names ...string) {
	state := verifyBucket(ctx)
	verifyMu.Lock()
	defer verifyMu.Unlock()
	for _, name := range names {
		delete(state.flags, name)
	}
}

// HasVerified reports whether a named check passed.
func HasVerified(ctx context.Context, name string) bool {
	state := verifyBucket(ctx)
	verifyMu.Lock()
	defer verifyMu.Unlock()
	return state.flags[name]
}

// MarkFlag records a loop marker that is not itself a passing check.
func MarkFlag(ctx context.Context, name string) {
	MarkVerified(ctx, "flag:"+name)
}

// HasFlag reports a loop marker.
func HasFlag(ctx context.Context, name string) bool {
	return HasVerified(ctx, "flag:"+name)
}

// FinishAccepted reports whether finish_task succeeded.
func FinishAccepted(ctx context.Context) bool {
	state := verifyBucket(ctx)
	verifyMu.Lock()
	defer verifyMu.Unlock()
	return state.finished
}

// FinishSummary returns the summary stored by finish_task.
func FinishSummary(ctx context.Context) string {
	state := verifyBucket(ctx)
	verifyMu.Lock()
	defer verifyMu.Unlock()
	return state.summary
}

func noteCommandVerification(ctx context.Context, command, output string, failed bool) {
	if failed {
		return
	}
	lower := strings.ToLower(command)
	switch {
	case strings.Contains(lower, "tsc"):
		MarkVerified(ctx, "tsc")
	case strings.Contains(lower, "npm run build"), strings.Contains(lower, "vite build"):
		MarkVerified(ctx, "build")
	}
	if strings.Contains(lower, "curl") && strings.Contains(output, "status:200") {
		MarkVerified(ctx, "preview")
	}
	if strings.Contains(lower, "preview") {
		MarkFlag(ctx, "preview_started")
	}
}

type finishTaskTool struct{}

func (t *finishTaskTool) Name() string   { return "finish_task" }
func (t *finishTaskTool) ReadOnly() bool { return true }
func (t *finishTaskTool) Description() string {
	return "End the run only after the Verifier confirmed the change with an objective check (go test, tsc, npm run build, or a read-back), or after npx tsc --noEmit, npm run build, and the preview HTTP check all passed. Plain text is not completion."
}
func (t *finishTaskTool) Parameters() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"required": ["summary"],
		"properties": {
			"summary": {"type": "string", "description": "What was built and which checks passed"}
		}
	}`)
}

func (t *finishTaskTool) Execute(ctx context.Context, rawArgs json.RawMessage) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	var args struct {
		Summary string `json:"summary"`
	}
	if len(rawArgs) > 0 {
		if err := json.Unmarshal(rawArgs, &args); err != nil {
			return "", err
		}
	}
	if missing := missingChecks(ctx); len(missing) > 0 {
		return "", errors.New("finish_task refused: no Verifier confirmation, and these checks have not passed: " + strings.Join(missing, ", "))
	}
	summary := strings.TrimSpace(args.Summary)
	if summary == "" {
		summary = "UI build verified"
	}
	state := verifyBucket(ctx)
	verifyMu.Lock()
	state.finished = true
	state.summary = summary
	verifyMu.Unlock()
	return "finish_task accepted. " + summary, nil
}

// missingChecks is empty when the Verifier confirmed the run or every UI
// build check passed.
func missingChecks(ctx context.Context) []string {
	if HasVerified(ctx, "verifier") {
		return nil
	}
	var missing []string
	if !HasVerified(ctx, "tsc") {
		missing = append(missing, "npx tsc --noEmit")
	}
	if !HasVerified(ctx, "build") {
		missing = append(missing, "npm run build")
	}
	if !HasVerified(ctx, "preview") {
		missing = append(missing, "preview HTTP 200")
	}
	return missing
}
