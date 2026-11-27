package agent

import (
	"encoding/json"

	"github.com/semay-cli/minig-v0/internal/budget"
	"github.com/semay-cli/minig-v0/internal/checkpoint"
)

// MicroTask represents one atomic unit of work with scoped tool access.
type MicroTask struct {
	ID        string   `json:"id"`
	Goal      string   `json:"goal"`
	DependsOn []string `json:"depends_on,omitempty"`
	Tools     []string `json:"tools,omitempty"`
	DoneWhen  string   `json:"done_when,omitempty"`
	Depth     int      `json:"-"`
	// DocID and DocFrom continue an ingested document that did not fit in one step.
	DocID   string `json:"-"`
	DocFrom int    `json:"-"`
	// ForceCommand is run when a build step must not stop on plain text.
	ForceCommand    string `json:"-"`
	ForceTimeout    int    `json:"-"`
	ForceBackground bool   `json:"-"`
	// ForceProfile selects the UI generator depth for this prompt.
	ForceProfile string `json:"-"`
	// ForceBase is the discovered API base passed to generate_ui.
	ForceBase string `json:"-"`
	// NoFollow stops a continuation task from scheduling another plan.
	NoFollow bool `json:"-"`
	// Uses names finished steps from earlier slices whose output this step
	// reads; they do not order the slice but their evidence is shown.
	Uses []string `json:"-"`
	// Context is evidence the step needs in full (a failure report for a
	// fix step); the goal line alone is clipped.
	Context string `json:"-"`
	// FixOf names the failed step a fix or retry step belongs to, and
	// FixRound counts the fix attempts for it.
	FixOf    string `json:"-"`
	FixRound int    `json:"-"`
}

// ToolTraceItem records a single tool invocation for telemetry and microservice consumers.
type ToolTraceItem struct {
	TaskID string `json:"task_id"`
	Tool   string `json:"tool"`
	Args   string `json:"args"`
	Output string `json:"output"`
	Error  string `json:"error,omitempty"`
}

// TaskResult stores the compacted outcome of a completed micro-task.
type TaskResult struct {
	Task       MicroTask       `json:"task"`
	Status     string          `json:"status,omitempty"`
	Output     string          `json:"output"`
	Artifact   string          `json:"artifact,omitempty"`
	TokensUsed int             `json:"tokens_used"`
	ToolCalls  int             `json:"tool_calls"`
	ToolTrace  []ToolTraceItem `json:"tool_trace,omitempty"`
	// Check is the step's done_when verdict: "met", "not met: why", or
	// empty when the step was not checked.
	Check string `json:"check,omitempty"`
}

// RunResult summarizes a completed agent run.
type RunResult struct {
	RunID            string          `json:"run_id,omitempty"`
	Status           string          `json:"status,omitempty"`
	Answer           string          `json:"answer"`
	StructuredOutput json.RawMessage `json:"structured_output,omitempty"`
	Tasks            []TaskResult    `json:"tasks"`
	Stats            budget.Stats    `json:"stats"`
	Planned          int             `json:"planned"`
	ToolTrace        []ToolTraceItem `json:"tool_trace,omitempty"`
	DurationMs       int64           `json:"duration_ms,omitempty"`
	// Verification is the Verifier verdict when the run changed files.
	Verification *checkpoint.Verification `json:"verification,omitempty"`
}

// RunConfig contains per-request execution parameters.
type RunConfig struct {
	RunID          string          `json:"run_id,omitempty"`
	WorkspaceMode  string          `json:"workspace_mode,omitempty"`
	AllowedTools   []string        `json:"allowed_tools,omitempty"`
	ContextData    json.RawMessage `json:"context_data,omitempty"`
	ResponseSchema json.RawMessage `json:"response_schema,omitempty"`
	MaxRetries     int             `json:"max_retries,omitempty"`
}

// EventKind identifies lifecycle milestones emitted during a run.
type EventKind string

const (
	EventPlanReady    EventKind = "plan_ready"
	EventTaskStart    EventKind = "task_start"
	EventToolCall     EventKind = "tool_call"
	EventToolResult   EventKind = "tool_result"
	EventToken        EventKind = "token"
	EventTaskDone     EventKind = "task_done"
	EventSynthesizing EventKind = "synthesizing"
	EventError        EventKind = "error"
)

// Event carries progress telemetry for UI/logging consumers.
type Event struct {
	Kind      EventKind    `json:"kind"`
	TaskID    string       `json:"task_id,omitempty"`
	Message   string       `json:"message"`
	TaskIndex int          `json:"task_index,omitempty"`
	TaskTotal int          `json:"task_total,omitempty"`
	Stats     budget.Stats `json:"stats"`
}

// Observer receives optional progress events during Engine.Run.
type Observer interface {
	OnEvent(Event)
}

// ObserverFunc adapts a plain function to Observer.
type ObserverFunc func(Event)

func (f ObserverFunc) OnEvent(e Event) {
	if f != nil {
		f(e)
	}
}
