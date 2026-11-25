package agent

import (
	"context"
	"fmt"
	"strings"

	"github.com/semay-cli/minig-v0/internal/budget"
	"github.com/semay-cli/minig-v0/internal/checkpoint"
	"github.com/semay-cli/minig-v0/internal/tool/builtin"
)

const (
	// maxBuildStepFailures stops the loop when one checklist step keeps failing.
	maxBuildStepFailures = 3
	// fixStepsPerFailure is how many model-driven actions follow one failed check.
	fixStepsPerFailure = 2
)

// wantsBuildLoop is true for a write-enabled UI build request that names an
// OpenAPI URL. Those goals are too large for free planning by a small model, so
// a Go checklist drives them and the model only repairs failed checks.
func (e *Engine) wantsBuildLoop(goal string) bool {
	return e.checkpointEnabled() && isBuildGoal(goal) && firstURL(goal) != "" && e.buildToolsReady()
}

// runBuild walks the build checklist (spec, UI, deps, tsc, build, preview,
// finish_task). Deterministic steps run without model calls. A failed tsc or
// build gets up to fixStepsPerFailure model-planned repair actions, then the
// check runs again.
func (e *Engine) runBuild(ctx context.Context, ledger *budget.Ledger, goal string) (RunResult, error) {
	var results []TaskResult
	fails := map[string]int{}
	stopped := ""
	for n := 1; ; n++ {
		if err := ctx.Err(); err != nil {
			return RunResult{}, err
		}
		if ledger.Stats().TasksStarted >= e.cfg.MaxMicroTasks {
			stopped = "micro-task budget exhausted"
			break
		}
		task, ok := e.nextBuildTask(ctx, goal, n)
		if !ok {
			break
		}
		res, err := e.runTask(ctx, ledger, goal, task, results, n)
		if err != nil {
			return RunResult{}, err
		}
		results = append(results, res)
		if res.Status != "failed" && len(task.Tools) > 0 && task.Tools[0] == "generate_ui" {
			// New source files void any tsc/build/preview result restored from an earlier run.
			builtin.ClearVerified(ctx, "tsc", "build", "preview")
		}
		if res.Status != "failed" {
			continue
		}
		key := task.Goal
		fails[key]++
		if fails[key] >= maxBuildStepFailures {
			stopped = fmt.Sprintf("%q failed %d times", task.Goal, fails[key])
			break
		}
		if isRepairableCheck(task) {
			fixes, err := e.repairCheck(ctx, ledger, goal, task, res, results)
			if err != nil {
				return RunResult{}, err
			}
			results = append(results, fixes...)
			if len(changedPaths(fixes)) > 0 {
				builtin.ClearVerified(ctx, "tsc", "build", "preview")
			}
		}
	}

	finished := builtin.FinishAccepted(ctx)
	writeChecklist(e.cfg.WorkspaceRoot, ctx, goal)
	probe := probeBackend(ctx, e.cfg.WorkspaceRoot)
	writeVerification(e.cfg.WorkspaceRoot, results, finished, probe)
	status := "completed"
	var verification *checkpoint.Verification
	if finished {
		verification = &checkpoint.Verification{
			Confirmed: true,
			Check:     "npx tsc --noEmit; npm run build; preview HTTP 200",
			Tool:      "workspace_terminal",
			Evidence:  builtin.FinishSummary(ctx),
		}
	} else {
		status = "incomplete"
		evidence := stopped
		if evidence == "" {
			evidence = "build checklist did not reach finish_task"
		}
		if len(results) > 0 {
			evidence += ": " + clip(results[len(results)-1].Output, 400)
		}
		verification = &checkpoint.Verification{Check: "build checklist", Tool: "workspace_terminal", Evidence: evidence}
	}
	e.saveCheckpoint(goal, results, !finished, verification)
	return RunResult{
		Status:       status,
		Answer:       buildAnswer(e.cfg.WorkspaceRoot, results, finished, verification),
		Tasks:        results,
		Stats:        ledger.Stats(),
		Planned:      len(results),
		Verification: verification,
	}, nil
}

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

func isRepairableCheck(task MicroTask) bool {
	cmd := task.ForceCommand
	return strings.Contains(cmd, "tsc") || strings.Contains(cmd, "npm run build")
}

// repairCheck asks the planner for small fix actions from the failing output.
func (e *Engine) repairCheck(ctx context.Context, ledger *budget.Ledger, goal string, task MicroTask, failed TaskResult, done []TaskResult) ([]TaskResult, error) {
	var out []TaskResult
	for i := 0; i < fixStepsPerFailure; i++ {
		if ledger.Stats().TasksStarted >= e.cfg.MaxMicroTasks {
			break
		}
		prompt := fmt.Sprintf("The generated React app fails `%s`.\nError output (end):\n%s\n", task.ForceCommand, tail(failed.Output, 1500))
		if len(out) > 0 {
			prompt += "Already done: " + clip(out[len(out)-1].Output, 200) + "\n"
		}
		prompt += "Plan one action that fixes the first error: read_range the file at the reported line, or edit_file it. Do not regenerate the project."
		tasks, _, err := e.planTasks(ctx, ledger, prompt, 1, false)
		if err != nil {
			return out, err
		}
		if len(tasks) == 0 {
			break
		}
		fix := tasks[0]
		fix.ID = fmt.Sprintf("%s_fix%d", task.ID, i+1)
		fix.NoFollow = true
		res, err := e.runTask(ctx, ledger, prompt, fix, append(done, out...), 0)
		if err != nil {
			return out, err
		}
		out = append(out, res)
	}
	return out, nil
}

func buildAnswer(root string, results []TaskResult, finished bool, v *checkpoint.Verification) string {
	var buf strings.Builder
	if finished {
		buf.WriteString("The UI was generated from the OpenAPI spec and verified: npx tsc --noEmit, npm run build, and the preview HTTP check passed.\n")
	} else {
		buf.WriteString("The build is not finished. Run the same goal again to continue from .minig/state.json.\n")
		if v != nil {
			buf.WriteString("Stopped at: " + v.Evidence + "\n")
		}
	}
	buf.WriteString("\nSteps:\n")
	for _, r := range results {
		fmt.Fprintf(&buf, "- [%s] %s: %s\n", r.Status, r.Task.Goal, clip(r.Output, 160))
	}
	if fileExists(root, "README.md") {
		buf.WriteString("\nSee README.md for setup, modules, and backend limitations. TODO.md lists the checklist.")
	}
	return strings.TrimSpace(buf.String())
}
