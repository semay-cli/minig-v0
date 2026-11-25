package agent

import (
	"context"
	"fmt"

	"github.com/semay-cli/minig-v0/internal/budget"
)

// runTask starts, executes, and completes one micro-task with progress events.
func (e *Engine) runTask(ctx context.Context, ledger *budget.Ledger, goal string, task MicroTask, done []TaskResult, n int) (TaskResult, error) {
	tb, err := ledger.StartTask(task.ID)
	if err != nil {
		return TaskResult{}, err
	}
	e.emit(Event{Kind: EventTaskStart, TaskID: task.ID, Message: task.Goal, TaskIndex: n, TaskTotal: n, Stats: ledger.Stats()})
	res, err := e.executeMicroTask(ctx, tb, goal, task, done)
	if err != nil {
		return TaskResult{}, fmt.Errorf("micro-task %q failed: %w", task.ID, err)
	}
	tb.Complete()
	e.emit(Event{Kind: EventTaskDone, TaskID: task.ID, Message: res.Output, TaskIndex: n, TaskTotal: n, Stats: ledger.Stats()})
	return res, nil
}
