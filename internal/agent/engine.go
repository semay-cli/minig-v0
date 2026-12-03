package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/semay-cli/minig-v0/internal/budget"
	"github.com/semay-cli/minig-v0/internal/checkpoint"
	"github.com/semay-cli/minig-v0/internal/config"
	"github.com/semay-cli/minig-v0/internal/jsonschema"
	"github.com/semay-cli/minig-v0/internal/llm"
	"github.com/semay-cli/minig-v0/internal/textutil"
	"github.com/semay-cli/minig-v0/internal/tool"
	"github.com/semay-cli/minig-v0/internal/tool/builtin"
)

const (
	maxArtifactBytes      = 1200
	maxWorkerOutputTokens = 768
	maxSynthOutputTokens  = 1024
)

// Engine orchestrates micro-task decomposition, isolated execution, and bounded synthesis.
type Engine struct {
	cfg      config.Config
	provider llm.Provider
	tools    *tool.Registry
	observer Observer
}

// NewEngine constructs an Engine after validating dependencies.
func NewEngine(cfg config.Config, provider llm.Provider, tools *tool.Registry, observer Observer) (*Engine, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if provider == nil {
		return nil, errors.New("llm provider must not be nil")
	}
	if tools == nil {
		return nil, errors.New("tool registry must not be nil")
	}
	e := &Engine{
		cfg:      cfg,
		tools:    tools,
		observer: observer,
	}
	e.provider = &patientProvider{Provider: provider, emit: func(msg string) {
		e.emit(Event{Kind: EventPlanReady, Message: msg})
	}}
	return e, nil
}

// Run executes the full micro-task pipeline for userGoal under strict token and step budgets.
func (e *Engine) Run(ctx context.Context, userGoal string) (RunResult, error) {
	goal := textutil.CompactWhitespace(userGoal)
	if goal == "" {
		return RunResult{}, errors.New("user goal must not be empty")
	}
	// A pasted or linked API spec would push the user's instruction out of
	// every clipped prompt; the planner gets a summary of it instead.
	userGoal, ctx = e.liftSpec(ctx, userGoal)
	goal = textutil.CompactWhitespace(userGoal)

	ctx = builtin.WithBoard(ctx, builtin.NewBoard())
	// Every prompt is a new task: an old TODO.md only guides a request that
	// names it.
	ctx = withChecklistScope(ctx, userGoal)
	sessionID, _ := ctx.Value(builtin.ScratchpadSessionKey).(string)
	ownSession := strings.TrimSpace(sessionID) == ""
	if ownSession {
		sessionID = fmt.Sprintf("run-%d", time.Now().UnixNano())
		ctx = builtin.WithScratchpadSession(ctx, sessionID)
		defer builtin.CleanupScratchpad(sessionID)
	}
	defer builtin.CleanupDocs(sessionID)
	defer builtin.CleanupVerify(sessionID)
	defer builtin.StopBackground(sessionID)
	session := ""
	if !ownSession {
		session = sessionID
	}
	ctx = withSession(ctx, session)
	ctx = context.WithValue(ctx, requestKey{}, userGoal)

	ledger, err := budget.NewLedger(budget.Limits{
		MaxTotalTokens:       e.cfg.TotalRunTokens,
		MaxTaskContextTokens: e.cfg.TaskContextTokens,
		MaxMicroTasks:        e.cfg.MaxMicroTasks,
		MaxStepsPerTask:      e.cfg.MaxStepsPerTask,
	})
	if err != nil {
		return RunResult{}, err
	}

	// Stage 0: slash commands that need the model.
	if name, args, ok := engineCommand(goal); ok {
		switch name {
		case "agentmd":
			return e.agentMDCommand(ctx, ledger, args)
		case "compact":
			return e.compactCommand(ctx, ledger), nil
		}
	}

	authorGoal, focus := goal, []string(nil)
	if stored, f, ok := e.continuation(ctx, ledger, goal); ok {
		authorGoal, focus = stored, f
		msg := "resuming the saved plan in " + e.cfg.WorkspaceRoot
		if len(focus) > 0 {
			msg += " (milestones " + strings.Join(focus, ", ") + ")"
		}
		e.emit(Event{Kind: EventPlanReady, Message: msg, Stats: ledger.Stats()})
	}
	if e.wantsAuthorLoop(authorGoal) {
		var tracker *taskTracker
		if h := e.history(); h != nil {
			tracker = &taskTracker{h: h, rec: h.begin(session, userGoal, nil)}
		}
		res, err := e.runAuthorUntilDone(ctx, authorGoal, focus)
		if err == nil {
			tracker.finish(res.Status, res.Answer, "", nil)
		}
		return res, err
	}

	// Stage 0: is this a continuation, a follow-up of earlier work, or a new
	// task? The history records it either way.
	h := e.history()
	var route sessionRoute
	if rec := e.confirmedPlan(h, session, goal); rec != nil {
		// "yes" to a plan that waited for confirmation builds it.
		e.emit(Event{Kind: EventPlanReady, Message: "plan confirmed; building it", Stats: ledger.Stats()})
		route = sessionRoute{kind: "continue", resume: rec}
	} else {
		route = e.routeSession(ctx, ledger, h, goal)
	}
	if rec := route.clarified(); rec != nil {
		// The earlier request is still the task. Planned alone, a
		// correction such as "there is no git here" became a new goal.
		userGoal = rec.Request + "\n\nAdded by the user afterwards: " + userGoal
		if apiSpecFrom(ctx) == "" {
			// The earlier request's spec was taken out in its own run.
			userGoal, ctx = e.liftSpec(ctx, userGoal)
		}
		goal = textutil.CompactWhitespace(userGoal)
		ctx = context.WithValue(ctx, requestKey{}, userGoal)
		e.emit(Event{Kind: EventPlanReady, Message: "this adds to the unfinished request: " + clip(rec.goalLine(), 160), Stats: ledger.Stats()})
	}
	var tracker *taskTracker
	if h != nil {
		var relatedIDs []string
		for _, r := range route.related {
			relatedIDs = append(relatedIDs, r.ID)
		}
		if route.kind == "continue" {
			resumeID := route.resume.ID
			h.archiveActive()
			rec := h.find(resumeID)
			rec.Status, rec.Updated, h.Active = "active", now(), rec.ID
			h.save()
			tracker = &taskTracker{h: h, rec: rec}
			route.resume = rec
		} else {
			tracker = &taskTracker{h: h, rec: h.begin(session, userGoal, relatedIDs)}
		}
	}
	e.emit(Event{Kind: EventPlanReady, Message: route.describe(), Stats: ledger.Stats()})

	active := goal
	adapt := len(goal) > 800
	locked := false
	var tasks []MicroTask
	var more bool
	var fixed *FixedPrompt
	var prior []TaskResult
	var ev evidence
	if route.kind == "continue" {
		// Resume from the first micro-task that is not done, under the
		// task's own brief, with the finished steps' evidence in hand.
		rec := route.resume
		tasks, prior = resumeTasks(rec)
		active, fixed = firstNonEmpty(rec.Brief, rec.Request), rec.Fixed
		if plan, ok := loadBlueprint(e.cfg.WorkspaceRoot, rec.ID); ok {
			// An approved project resumes from its plan, not from new steps.
			if fixed == nil {
				fixed = &FixedPrompt{Goal: plan.Goal, Type: "build", Request: clip(plan.Request, 2000)}
			}
			e.emit(Event{Kind: EventPlanReady, Message: "resuming the approved plan in .minig/" + planDocName, Stats: ledger.Stats()})
			if left := plan.resumeFailed(route.moveOn); len(left) > 0 {
				verb := "trying again"
				if route.moveOn {
					verb = "leaving out, as you said"
				}
				e.emit(Event{Kind: EventPlanReady, Message: verb + ": " + strings.Join(left, ", "), Stats: ledger.Stats()})
				_ = plan.save(e.cfg.WorkspaceRoot)
			}
			return e.buildFromPlan(ctx, ledger, plan, fixed, tracker)
		}
		if len(tasks) == 0 {
			open := strings.Join(rec.Open, "; ")
			if open == "" {
				open = "finish the task and confirm its completion check"
			}
			tasks, more, err = e.planTasks(ctx, ledger, nextSlicePrompt(active, prior)+"\nResume this task. Still open: "+open, maxSliceTasks, true)
			if err != nil {
				return RunResult{}, err
			}
		}
		if len(tasks) > 0 {
			e.emit(Event{Kind: EventPlanReady, Message: fmt.Sprintf("resuming %q at step %s (%d step(s) left, %d done)", clip(rec.goalLine(), 120), tasks[0].ID, len(tasks), len(prior)), Stats: ledger.Stats()})
		}
	} else if replay, stop, ok := e.milestoneReplay(goal); ok {
		if stop != "" {
			return RunResult{Status: "failed", Answer: stop}, nil
		}
		tasks = replay
		locked = true
		active = goal + "\nEach active task is one milestone taken from the file named in the request. Carry that milestone out. .minig/state.json is an earlier run record, not this list."
	} else {
		// A login problem or a question about stored data is answered from
		// the live sources, before any web search or other tool. A long
		// request only qualifies when it reports a login problem.
		if res, handled, derr := e.answerFromDatabase(ctx, ledger, goal, route.compact); derr != nil {
			return RunResult{}, derr
		} else if handled {
			fixed = &FixedPrompt{Goal: clip(goal, 300), Type: "question", Request: clip(userGoal, 2000)}
			tracker.sync(active, fixed, nil, 0, res.Tasks)
			tracker.finish(res.Status, res.Answer, "", fixed)
			return res, nil
		}
		var reqs []string
		if adapt {
			// Phase 0: read a long request part by part so no requirement
			// in its middle is dropped; fall back to a brief if that fails.
			if reqs = e.ingest(ctx, ledger, userGoal); len(reqs) > 0 {
				active = "Request (opening): " + clip(goal, 600) + "\n" + workspaceFacts(e.cfg.WorkspaceRoot)
			} else if active, err = e.workingGoal(ctx, ledger, goal); err != nil {
				return RunResult{}, err
			}
		}
		active += e.resumeNote(goal)
		limit := maxSliceTasks
		if adapt {
			limit = 1
		}
		// Stage 1: ground truth before planning — earlier related work, the
		// repo's rules, the files the request is about, and a web search for
		// a quoted error.
		ev = e.gatherEvidence(ctx, userGoal, route.compact)
		e.emit(Event{Kind: EventPlanReady, Message: ev.describe(), Stats: ledger.Stats()})
		// Stage 2: understand the request, look up what must be known, and
		// plan. Nothing may be written before this ends.
		if e.checkpointEnabled() {
			a := e.analyse(ctx, ledger, userGoal, reqs, ev.Summary())
			fixed = &a.FixedPrompt
			e.emit(Event{Kind: EventPlanReady, Message: fmt.Sprintf("analysis (%s): %d requirement(s) to prove", a.Scope, len(a.Items)), Stats: ledger.Stats()})
			notes := e.research(ctx, ledger, a.Research, userGoal)
			background := ev.Summary()
			if text := researchText(notes, 2400); text != "" {
				background += "\n" + text
			}
			if a.Scope != scopeAnswer {
				taskID := ""
				if tracker.ok() {
					taskID = tracker.rec.ID
				}
				plan, issues, perr := e.deepPlan(ctx, ledger, a, notes, userGoal, taskID, ev.Summary())
				if errors.Is(perr, errPlanRejected) && tracker.ok() && confirmable(plan, issues) {
					// Only problems a person may accept are left: ask.
					answer := e.askToConfirm(plan, issues)
					tracker.finish("incomplete", answer, "your confirmation of the plan", fixed)
					return RunResult{Status: "incomplete", Answer: answer, Stats: ledger.Stats()}, nil
				}
				if errors.Is(perr, errPlanRejected) {
					// No approved plan, no code.
					answer := "Nothing was written, because no plan was approved. What stopped it, and what is still wrong with the last plan (.minig/" + planDocName + "):\n- " + strings.Join(issues, "\n- ")
					tracker.finish("incomplete", answer, "an approved plan", fixed)
					return RunResult{Status: "incomplete", Answer: answer, Stats: ledger.Stats()}, nil
				}
				if perr != nil {
					return RunResult{}, perr
				}
				if plan.Scope == scopeProject {
					e.emit(Event{Kind: EventPlanReady, Message: fixed.Summary(), Stats: ledger.Stats()})
					writeActiveTask(e.cfg.WorkspaceRoot, userGoal, fixed, ev.Summary())
					return e.buildFromPlan(ctx, ledger, plan, fixed, tracker)
				}
				ctx = withPlanDigest(ctx, plan.digest())
			}
			tasks, more, _, err = e.planWith(ctx, ledger, fixed.Brief(active), limit, true, false, background)
		} else {
			tasks, more, fixed, err = e.planFirst(ctx, ledger, active, limit, ev.Summary())
			if err == nil && fixed != nil && len(fixed.Research) > 0 {
				// The first plan is a draft: look up what it asks for, then
				// plan again with the answers before anything runs.
				if text := researchText(e.research(ctx, ledger, firstN(fixed.Research, maxResearchQueries), userGoal), 2400); text != "" {
					tasks, more, _, err = e.planWith(ctx, ledger, fixed.Brief(active), limit, true, false, ev.Summary()+"\n"+text)
				}
			}
		}
		if err != nil {
			return RunResult{}, err
		}
		if fixed == nil && len(reqs) > 0 {
			fixed = &FixedPrompt{Goal: clip(goal, 300), Type: "other"}
		}
		if fixed != nil {
			fixed.Request = clip(userGoal, 2000)
		}
		if fixed != nil && !fixed.Actionable() && imperativeChange.MatchString(userGoal) {
			// The request's own words ask for a change; a small model's
			// "question" label must not switch off verification and fixing.
			fixed.Type = "coding"
		}
		if fixed != nil {
			fixed.Requirements = reqs
			active = fixed.Brief(active)
			e.emit(Event{Kind: EventPlanReady, Message: fixed.Summary(), Stats: ledger.Stats()})
			if e.checkpointEnabled() {
				writeActiveTask(e.cfg.WorkspaceRoot, userGoal, fixed, ev.Summary())
			}
		}
		if line := route.priorLine(); line != "" {
			active += "\n" + line
		}
		if files := ev.Files(); len(files) > 0 {
			active += "\nRelevant files found before planning: " + strings.Join(firstN(files, 6), ", ")
		}
		if len(tasks) == 0 {
			return RunResult{}, errors.New("planner returned no tasks")
		}
		if adapt {
			more = true
		}
	}
	if len(tasks) == 0 {
		return RunResult{}, errors.New("planner returned no tasks")
	}
	e.emit(Event{
		Kind:      EventPlanReady,
		Message:   fmt.Sprintf("decomposed into %d micro-task(s)", len(tasks)),
		TaskTotal: len(tasks),
		Stats:     ledger.Stats(),
	})

	results := append(make([]TaskResult, 0, len(tasks)+len(prior)), prior...)
	gapChecks, replans, verifyRuns := 0, 0, 0
	openGap := "" // what the last completion check found missing
	// Stage 3: steps of a request to change something are verified against
	// their done_when, and a failure with error output is fixed, then rerun.
	verifySteps := fixed != nil && fixed.Actionable() && changeRequest.MatchString(userGoal)

	for idx := 0; idx < len(tasks); idx++ {
		task := tasks[idx]
		tracker.sync(active, fixed, tasks, idx, results)
		if err := ctx.Err(); err != nil {
			return RunResult{}, err
		}

		taskBudget, err := ledger.StartTask(task.ID)
		if errors.Is(err, budget.ErrMaxMicroTasksExceeded) {
			// Out of steps: report what was done and what was not, instead of
			// failing the whole run.
			openGap = strings.TrimSpace(openGap + fmt.Sprintf(" Stopped at the step limit (%d) before: %s.", e.cfg.MaxMicroTasks, clip(task.Goal, 160)))
			tasks = tasks[:idx]
			break
		}
		if err != nil {
			return RunResult{}, err
		}

		e.emit(Event{
			Kind:      EventTaskStart,
			TaskID:    task.ID,
			Message:   task.Goal,
			TaskIndex: idx + 1,
			TaskTotal: len(tasks),
			Stats:     ledger.Stats(),
		})

		res, err := e.executeMicroTask(ctx, taskBudget, active, task, results)
		if err != nil {
			return RunResult{}, fmt.Errorf("micro-task %q failed: %w", task.ID, err)
		}
		taskBudget.Complete()
		if verifySteps && !locked {
			wasFailed := res.Status == "failed"
			res = e.checkStep(ctx, ledger, task, res)
			if !wasFailed && res.Status == "failed" {
				e.emit(Event{Kind: EventPlanReady, Message: fmt.Sprintf("step %s: done_when %s", task.ID, res.Check), Stats: ledger.Stats()})
			}
		}

		results = append(results, res)

		e.emit(Event{
			Kind:      EventTaskDone,
			TaskID:    task.ID,
			Message:   res.Output,
			TaskIndex: idx + 1,
			TaskTotal: len(tasks),
			Stats:     ledger.Stats(),
		})

		recovered := false
		if res.Status == "failed" && verifySteps && e.cfg.AllowWrite && !locked && !isVerifyTask(task) && !isFixStep(task) && fixable(res) && task.FixRound < maxFixRounds && ledger.Stats().TasksStarted+2 <= e.cfg.MaxMicroTasks {
			// Fix before retrying: the exact error, the files it names and a
			// web search go to a fix step; then the step runs again.
			kids := e.fixAndRetry(ctx, task, res)
			tasks = insertTasks(tasks, idx+1, kids)
			recovered = true
			e.emit(Event{Kind: EventPlanReady, Message: fmt.Sprintf("step %s failed (%s); fixing the cause, then running it again (round %d/%d)", task.ID, clip(firstLine(res.Output), 160), kids[0].FixRound, maxFixRounds), TaskTotal: len(tasks), Stats: ledger.Stats()})
		}
		if !recovered && res.Status == "failed" && task.Depth < 1 {
			kids := e.recoverFailedTask(ctx, ledger, task, res)
			if len(kids) > 0 && ledger.Stats().TasksStarted+len(kids) <= e.cfg.MaxMicroTasks {
				recovered = true
				tasks = insertTasks(tasks, idx+1, kids)
				e.emit(Event{
					Kind:      EventPlanReady,
					Message:   fmt.Sprintf("split failed step %s into %d smaller step(s)", task.ID, len(kids)),
					TaskTotal: len(tasks),
					Stats:     ledger.Stats(),
				})
			}
		}
		// Stage 3: a failure that could not be split changes the route, so
		// the steps after it are planned again from the fixed goal.
		if res.Status == "failed" && !recovered && !locked && fixed != nil && !isVerifyTask(task) && !isFixStep(task) && replans < maxReplans && ledger.Stats().TasksStarted < e.cfg.MaxMicroTasks {
			replans++
			rest, err := e.replanRest(ctx, ledger, active, results, task, res, ev.Files())
			if err != nil {
				return RunResult{}, err
			}
			if len(rest) > 0 && ledger.Stats().TasksStarted+len(rest) <= e.cfg.MaxMicroTasks {
				tasks = append(tasks[:idx+1:idx+1], rest...)
				e.emit(Event{Kind: EventPlanReady, Message: fmt.Sprintf("step %s failed; re-planned %d remaining step(s)", task.ID, len(rest)), TaskTotal: len(tasks), Stats: ledger.Stats()})
			}
		}
		if id, page, ok := builtin.DocRemainder(ctx); ok && ledger.Stats().TasksStarted < e.cfg.MaxMicroTasks {
			kid := MicroTask{
				ID:       task.ID + "_pages",
				Goal:     fmt.Sprintf("Process ingested document %s from page %d through the last page. Every item on a page must be covered.", id, page),
				DoneWhen: "every remaining page has been processed",
				Tools:    []string{},
				DocID:    id,
				DocFrom:  page,
				Depth:    task.Depth,
			}
			tasks = insertTasks(tasks, idx+1, []MicroTask{kid})
			e.emit(Event{
				Kind:      EventPlanReady,
				Message:   fmt.Sprintf("continue document %s at page %d", id, page),
				TaskTotal: len(tasks),
				Stats:     ledger.Stats(),
			})
		}
		if !locked {
			if kids := followUpTasks(task, res, results); len(kids) > 0 && ledger.Stats().TasksStarted+len(kids) <= e.cfg.MaxMicroTasks {
				tasks = insertTasks(tasks, idx+1, kids)
				e.emit(Event{
					Kind:      EventPlanReady,
					Message:   fmt.Sprintf("execute %d planned step(s) from %s", len(kids), task.ID),
					TaskTotal: len(tasks),
					Stats:     ledger.Stats(),
				})
			}
		}
		if !locked && idx == len(tasks)-1 && (more || adapt || needsAnotherSlice(results)) && ledger.Stats().TasksStarted < e.cfg.MaxMicroTasks {
			nextLimit := maxSliceTasks
			if adapt {
				nextLimit = 1
			}
			next, nextMore, err := e.planTasks(ctx, ledger, nextSlicePrompt(active, results), nextLimit, false)
			if err != nil {
				return RunResult{}, err
			}
			next = freshTasks(next, results)
			if len(next) > 0 && ledger.Stats().TasksStarted+len(next) <= e.cfg.MaxMicroTasks {
				more = nextMore
				tasks = append(tasks, next...)
				e.emit(Event{
					Kind:      EventPlanReady,
					Message:   fmt.Sprintf("next %d micro-task(s)", len(next)),
					TaskTotal: len(tasks),
					Stats:     ledger.Stats(),
				})
			}
		}
		// Phase 2: the plan ends with an end-to-end verification that
		// observes the success criteria; the completion check then judges
		// that evidence. After fixes, verification runs again.
		if !locked && idx == len(tasks)-1 && fixed != nil && fixed.Actionable() && !isVerifyTask(task) && verifyRuns < maxGapChecks && ledger.Stats().TasksStarted < e.cfg.MaxMicroTasks && !(verifySteps && !madeChange(results)) && !(verifySteps && asksForTest.MatchString(userGoal) && !changedTestFile(results)) {
			verifyRuns++
			v := e.verifyTask(fixed, verifyRuns)
			tasks = append(tasks, v)
			e.emit(Event{Kind: EventPlanReady, Message: "end-to-end verification of the success criteria", TaskTotal: len(tasks), Stats: ledger.Stats()})
			continue
		}
		// Out of planned work: before calling it done, check that the results
		// answer the request. A listing is not a rerun; plan what is missing.
		if !locked && idx == len(tasks)-1 && gapChecks < maxGapChecks && ledger.Stats().TasksStarted < e.cfg.MaxMicroTasks && (fixed != nil || needsOutcomeCheck(goal, results)) {
			// With a fixed prompt every run is checked against its own
			// completion check; otherwise only action requests that did nothing.
			gapChecks++
			checkGoal := goal
			if fixed != nil {
				checkGoal = active
			}
			gap := requiredEvidence(goal, results, e.tools.Names())
			if gap == "" && verifySteps && e.cfg.AllowWrite && !madeChange(results) {
				// A request to change something is not met by reading and
				// checking: nothing has been changed yet.
				gap = noChangeGap + clip(fixed.Goal, 300)
			}
			if gap == "" && verifySteps && e.cfg.AllowWrite && asksForTest.MatchString(userGoal) && !changedTestFile(results) {
				// Passing old tests is not the new test the request asks for.
				gap = noTestGap
				if len(ev.tests) > 0 {
					gap += " Add it to " + strings.Join(firstN(ev.tests, 2), " or ") + "."
				}
			}
			repeated := gap == "" && gapChecks > 1 && repeatsEvidence(results)
			if repeated {
				// The last step observed exactly what an earlier one did:
				// more checking cannot add evidence. For a question the
				// finding is the answer; for a change the work stays open.
				gapChecks = maxGapChecks
				if fixed != nil && !fixed.Actionable() {
					openGap = ""
				}
				e.emit(Event{Kind: EventPlanReady, Message: "the last check repeated earlier evidence; stopping the checks", Stats: ledger.Stats()})
			} else if gap == "" {
				gap = e.outcomeGap(ctx, ledger, checkGoal, results)
			}
			if !repeated {
				openGap = gap
			}
			if gap == "" && (!repeated || (fixed != nil && !fixed.Actionable())) {
				// The completion check passed: a planner's earlier "more"
				// flag is stale and must not mark the run incomplete.
				more = false
			}
			if gap != "" && !repeated {
				next, _, err := e.planTasks(ctx, ledger, nextSlicePrompt(active, results)+"\nThe request is not met yet. Still missing: "+gap, maxSliceTasks, false)
				if err != nil {
					return RunResult{}, err
				}
				next = freshTasks(next, results)
				if len(next) == 0 {
					// The planner only repeated finished steps: the missing
					// work itself becomes the next step, so the run moves on
					// instead of ending short of the request.
					step := MicroTask{ID: fmt.Sprintf("gap%d", gapChecks), Goal: gap + " Use a different tool or route than the steps already done.", DoneWhen: "that work is done", Tools: gapTools(gap, planningToolNames(e.tools.Names()))}
					if verifySteps && !madeChange(results) {
						// The missing work is the change itself: edit the
						// files the evidence found, with their content shown.
						step.Goal = "Make the change now: " + clip(fixed.Goal, 300)
						if files := ev.Files(); len(files) > 0 {
							step.Goal += ". Edit " + strings.Join(firstN(sourceFiles(files), 2), " and ")
						}
						step.DoneWhen = "the file change is written without error"
						step.Tools = []string{"edit_file", "write_file", "workspace_terminal"}
					} else if strings.HasPrefix(gap, noTestGap) {
						step.Goal = "Write the new test the request asks for: " + clip(fixed.Goal, 240)
						if len(ev.tests) > 0 {
							step.Goal += ". Edit " + ev.tests[0]
						}
						step.DoneWhen = "the test file contains the new test"
						step.Tools = []string{"edit_file", "write_file", "append_file"}
					}
					next = []MicroTask{step}
				}
				if ledger.Stats().TasksStarted+len(next) <= e.cfg.MaxMicroTasks {
					tasks = append(tasks, next...)
					e.emit(Event{Kind: EventPlanReady, Message: "not done yet: " + clip(gap, 200), TaskTotal: len(tasks), Stats: ledger.Stats()})
				}
			}
		}
	}

	var verification *checkpoint.Verification
	if len(changedPaths(results)) > 0 {
		e.emit(Event{Kind: EventPlanReady, Message: "verifier: confirming changes before done", TaskTotal: len(tasks), Stats: ledger.Stats()})
		verification, results, err = e.verifyAndPatch(ctx, ledger, active, results)
		if err != nil {
			return RunResult{}, err
		}
	}
	if madeChange(results) && strings.HasPrefix(openGap, noChangeGap) || changedTestFile(results) && strings.HasPrefix(openGap, noTestGap) {
		// A later step did the missing work; that finding is out of date.
		openGap = ""
	}
	e.saveCheckpoint(goal, results, more, verification)
	tracker.sync(active, fixed, tasks, len(tasks), results)
	finish := func(r RunResult) (RunResult, error) {
		tracker.finish(r.Status, r.Answer, openGap, fixed)
		return r, nil
	}
	status := runStatus(results)
	if verification != nil && !verification.Confirmed {
		status = "unverified"
	}

	if openGap != "" && status == "completed" {
		status = "incomplete"
	}

	if len(results) == 1 {
		if bad := ungroundedPaths(results[0].Output, results); len(bad) > 0 && fixed != nil {
			openGap = strings.TrimSpace(openGap + " No tool output shows " + strings.Join(bad, ", ") + "; treat those names as unverified.")
			if status == "completed" {
				status = "incomplete"
			}
		}
		return finish(RunResult{
			Status:       status,
			Answer:       withStages(results[0].Output, fixed, openGap),
			Tasks:        results,
			Stats:        ledger.Stats(),
			Planned:      len(tasks),
			Verification: verification,
		})
	}

	e.emit(Event{
		Kind:      EventSynthesizing,
		Message:   "synthesizing micro-task results",
		TaskTotal: len(tasks),
		Stats:     ledger.Stats(),
	})

	synthGoal := goal
	if openGap != "" {
		synthGoal += "\nCompletion check: NOT met. Missing: " + openGap
	}
	answer, err := e.synthesize(ctx, ledger, synthGoal, results)
	if err != nil {
		return RunResult{}, err
	}
	if status == "completed" && (more || looksLikeDeferredWork(answer) || len(unexecutedPlan(answer)) > 0) {
		status = "incomplete"
	}
	if bad := ungroundedPaths(answer, results); len(bad) > 0 && fixed != nil {
		openGap = strings.TrimSpace(openGap + " No tool output shows " + strings.Join(bad, ", ") + "; treat those names as unverified.")
		if status == "completed" {
			status = "incomplete"
		}
	}
	if bad := unbackedClaims(answer, results); len(bad) > 0 && verifySteps {
		// Report only verified changes: a file no step wrote was not changed.
		openGap = strings.TrimSpace(openGap + " No step in this run changed " + strings.Join(bad, ", ") + ", so any claim that it was changed is false.")
		if status == "completed" {
			status = "incomplete"
		}
	}

	return finish(RunResult{
		Status:       status,
		Answer:       withStages(answer, fixed, openGap),
		Tasks:        results,
		Stats:        ledger.Stats(),
		Planned:      len(tasks),
		Verification: verification,
	})
}

// maxGapChecks bounds how often one run re-plans after judging its results
// short of the request.
const maxGapChecks = 3

// maxTraceOutputBytes is how much of a tool result the trace keeps. Later
// steps, the completion check, and the grounding check read the trace, so a
// few hundred bytes (the first lines of a file list) is not enough evidence.
const maxTraceOutputBytes = 6000

func followUpTasks(task MicroTask, res TaskResult, done []TaskResult) []MicroTask {
	if res.Status == "failed" {
		return nil
	}
	items := unexecutedPlan(res.Output)
	if len(items) == 0 && looksLikeDeferredWork(res.Output) && res.ToolCalls == 0 {
		items = []string{"Do the next concrete action only. Do not restate the plan."}
	}
	if len(items) == 0 {
		return nil
	}
	if len(items) > maxSliceTasks {
		items = items[:maxSliceTasks]
	}
	seen := map[string]bool{textutil.CompactWhitespace(task.Goal): true}
	for _, prev := range done {
		seen[textutil.CompactWhitespace(prev.Task.Goal)] = true
	}
	kids := make([]MicroTask, 0, len(items))
	for i, item := range items {
		item = textutil.CompactWhitespace(item)
		if item == "" || seen[item] {
			continue
		}
		seen[item] = true
		kids = append(kids, MicroTask{
			ID:       fmt.Sprintf("%s_do%d", task.ID, i+1),
			Goal:     item,
			DoneWhen: "that one action is done",
			Tools:    []string{},
			Depth:    task.Depth,
		})
	}
	return kids
}

func needsAnotherSlice(results []TaskResult) bool {
	if len(results) == 0 {
		return false
	}
	last := results[len(results)-1]
	if last.Status == "failed" {
		return true
	}
	return len(unexecutedPlan(last.Output)) > 0 || looksLikeDeferredWork(last.Output)
}

func nextSlicePrompt(goal string, results []TaskResult) string {
	var buf strings.Builder
	fmt.Fprintf(&buf, "Goal: %s\nDone:\n", clip(goal, 400))
	start := 0
	if len(results) > 4 {
		start = len(results) - 4
	}
	for _, res := range results[start:] {
		fmt.Fprintf(&buf, "- %s\n", clip(res.Output, 160))
	}
	buf.WriteString("Return only the next 1 to 3 actions. If the goal is finished, return {\"more\":false,\"tasks\":[]}.")
	return buf.String()
}

func freshTasks(tasks []MicroTask, done []TaskResult) []MicroTask {
	seen := map[string]bool{}
	for _, res := range done {
		seen[textutil.CompactWhitespace(res.Task.Goal)] = true
	}
	read := filesRead(done)
	out := make([]MicroTask, 0, len(tasks))
	for i, task := range tasks {
		goal := textutil.CompactWhitespace(task.Goal)
		if goal == "" || seen[goal] {
			continue
		}
		if rereads(task, read) {
			// The file's content is already in a step result and nothing
			// changed it since; reading it again learns nothing.
			continue
		}
		seen[goal] = true
		task.ID = fmt.Sprintf("n%d_%s", len(done)+i+1, task.ID)
		task.DependsOn = nil
		if i > 0 && len(out) > 0 {
			task.DependsOn = []string{out[len(out)-1].ID}
		}
		out = append(out, task)
	}
	return out
}

func unexecutedPlan(text string) []string {
	var items []string
	var lines []string
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		lines = append(lines, line)
		if rest, ok := strings.CutPrefix(line, "- [ ]"); ok {
			if item := strings.TrimSpace(rest); item != "" {
				items = append(items, item)
			}
		}
	}
	if len(items) > 0 {
		return items
	}
	var numbered []string
	for _, line := range lines {
		if len(line) < 3 || line[0] < '1' || line[0] > '9' {
			continue
		}
		if strings.HasPrefix(line[1:], ". ") || strings.HasPrefix(line[1:], ") ") {
			if item := strings.TrimSpace(line[2:]); item != "" {
				numbered = append(numbered, item)
			}
		}
	}
	if len(numbered) >= 2 && len(numbered)*2 >= len(lines) {
		return numbered
	}
	return nil
}

func runStatus(results []TaskResult) string {
	if len(results) == 0 {
		return "incomplete"
	}
	last := results[len(results)-1]
	if last.Status == "failed" {
		return "incomplete"
	}
	if len(unexecutedPlan(last.Output)) > 0 || looksLikeDeferredWork(last.Output) {
		return "incomplete"
	}
	return "completed"
}

// RunWithConfig executes the full pipeline with per-run overrides, structured schema validation,
// and accumulated tool traces.
func (e *Engine) RunWithConfig(ctx context.Context, userGoal string, rc RunConfig) (RunResult, error) {
	start := time.Now()

	// Append context_data to goal if provided and mount it for sandbox_python.
	effectiveGoal := userGoal
	if len(rc.ContextData) > 0 {
		effectiveGoal = fmt.Sprintf("%s\n\nContext Data:\n%s", userGoal, string(rc.ContextData))
		ctx = builtin.WithRunContextData(ctx, rc.ContextData)
	}

	eng := e
	if len(rc.AllowedTools) > 0 {
		sub, err := e.tools.Subset(rc.AllowedTools)
		if err != nil {
			return RunResult{}, err
		}
		if len(sub.Names()) == 0 {
			return RunResult{}, errors.New("allowed_tools matched no registered tools")
		}
		eng = &Engine{cfg: e.cfg, provider: e.provider, tools: sub, observer: e.observer}
	}

	res, err := eng.Run(ctx, effectiveGoal)
	if err != nil {
		res.Status = "error"
		res.DurationMs = time.Since(start).Milliseconds()
		res.RunID = rc.RunID
		return res, err
	}

	res.RunID = rc.RunID
	res.DurationMs = time.Since(start).Milliseconds()

	// Aggregate tool traces from tasks
	var allTrace []ToolTraceItem
	for _, taskRes := range res.Tasks {
		allTrace = append(allTrace, taskRes.ToolTrace...)
	}
	res.ToolTrace = allTrace

	// Enforce response schema if specified
	if len(rc.ResponseSchema) > 0 && res.Answer != "" {
		structured, err := e.enforceSchema(ctx, res.Answer, rc.ResponseSchema, rc.MaxRetries)
		if err == nil {
			res.StructuredOutput = structured
		}
	}

	return res, nil
}

// enforceSchema extracts or instructs the LLM to format the response into the requested JSON schema.
func (e *Engine) enforceSchema(ctx context.Context, answer string, schema json.RawMessage, maxRetries int) (json.RawMessage, error) {
	if maxRetries <= 0 {
		maxRetries = 1
	}

	// 1. First attempt: accept the answer only when it already matches the schema.
	var lastErr error
	if jsonBlob, ok := extractJSONObject(answer); ok && json.Valid([]byte(jsonBlob)) {
		raw := json.RawMessage(jsonBlob)
		if err := jsonschema.Validate(raw, schema); err == nil {
			return raw, nil
		} else {
			lastErr = err
		}
	}

	// 2. Retry loop: ask the model to format according to the schema. One retry is the floor.
	schemaStr := string(schema)
	if len(schemaStr) > 2048 {
		schemaStr = schemaStr[:2048]
	}

	for attempt := 0; attempt < maxRetries; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		userContent := textutil.TruncateBytes(answer, 4096)
		if lastErr != nil {
			userContent += "\n\nPrevious JSON failed schema validation: " + lastErr.Error()
		}

		messages := []llm.Message{
			{
				Role: llm.RoleSystem,
				Content: "Convert the following incident analysis or output into a strictly formatted JSON object matching the provided JSON Schema. " +
					"Respond with ONLY valid JSON without markdown fences, reasoning, or commentary.\n" +
					"Schema:\n" + schemaStr,
			},
			{
				Role:    llm.RoleUser,
				Content: userContent,
			},
		}

		resp, err := e.provider.Chat(ctx, llm.ChatRequest{
			Model:       e.cfg.Model,
			Messages:    messages,
			MaxTokens:   e.clampCompletionTokens(256, 1024),
			Temperature: 0.0,
		})
		if err != nil {
			lastErr = err
			continue
		}

		if jsonBlob, ok := extractJSONObject(resp.Content); ok && json.Valid([]byte(jsonBlob)) {
			raw := json.RawMessage(jsonBlob)
			if err := jsonschema.Validate(raw, schema); err == nil {
				return raw, nil
			} else {
				lastErr = err
			}
		} else {
			lastErr = errors.New("response did not contain a JSON object")
		}
	}

	if lastErr != nil {
		return nil, fmt.Errorf("failed to produce structured output matching schema: %w", lastErr)
	}
	return nil, errors.New("failed to produce structured output matching schema")
}

func (e *Engine) executeMicroTask(
	ctx context.Context,
	tb *budget.TaskBudget,
	overallGoal string,
	task MicroTask,
	done []TaskResult,
) (TaskResult, error) {
	// One to three schemas. nil must never reach Specs: nil means every tool.
	if task.DocID != "" {
		return e.walkDocument(ctx, tb, overallGoal, task)
	}

	bound := boundToolNames(task.Tools)
	task.Tools = bound
	if view := editTargets(e.cfg.WorkspaceRoot, task); view != "" {
		// An edit is only as good as its old_text: show the file as it is now.
		task.Context = strings.TrimSpace(task.Context + "\n" + view)
	}
	toolIndex := ""
	if len(bound) == 0 {
		toolIndex = strings.Join(e.tools.Names(), ", ")
	}
	if catalog := builtin.DocCatalog(ctx); catalog != "" {
		if toolIndex != "" {
			toolIndex += "\n"
		}
		toolIndex += "ingested_documents:\n" + catalog
	}

	observation := ""
	nudge := ""
	nudged := false
	forced := false
	closing := false

	toolCallsCount := 0
	var trace []ToolTraceItem
	failCount := map[string]int{}

	checklist := ""
	if checklistAllowed(ctx) {
		checklist = readChecklist(e.cfg.WorkspaceRoot)
	}
	for {
		if _, err := tb.NextStep(); err != nil {
			return TaskResult{}, err
		}

		var allowedSpecs []llm.ToolSpec
		var format json.RawMessage
		var resp llm.ChatResponse
		prescribed := task.ForceCommand != "" && !forced && toolCallsCount == 0 && len(task.Tools) > 0
		if prescribed {
			forced = true
			resp.ToolCalls = []llm.ToolCall{{
				ID:        "prescribed",
				Name:      task.Tools[0],
				Arguments: prescribedArgs(task),
			}}
		} else {
			if closing {
				format = jsonObjectFormat
			}
			if !closing {
				allowedSpecs = e.tools.Specs(bound)
			}

			messages := []llm.Message{
				{Role: llm.RoleSystem, Content: workerSystemPrompt},
				{Role: llm.RoleUser, Content: renderTaskPrompt(e.cfg.WorkspaceRoot, overallGoal, task, done, observation, toolIndex, nudge, checklist)},
			}
			nudge = ""

			promptTokens, err := e.provider.CountTokens(ctx, e.cfg.Model, messages, allowedSpecs)
			if err != nil {
				return TaskResult{}, fmt.Errorf("count task tokens: %w", err)
			}
			if err := tb.CheckPrompt(promptTokens); err != nil {
				return TaskResult{}, err
			}

			outTokens := maxWorkerOutputTokens
			for _, name := range bound {
				if editTools[name] {
					// The reply carries file content; a short limit cuts the
					// tool call off in the middle.
					outTokens = maxFileTokens
				}
			}
			maxOut := e.clampCompletionTokens(promptTokens, outTokens)
			if maxOut < 64 {
				return TaskResult{}, fmt.Errorf("%w: prompt (%d tokens) leaves insufficient completion room",
					budget.ErrTaskContextExceeded, promptTokens)
			}

			chatResp, err := e.provider.Chat(ctx, llm.ChatRequest{
				Model:          e.cfg.Model,
				Messages:       messages,
				Tools:          allowedSpecs,
				MaxTokens:      maxOut,
				Temperature:    e.cfg.Temperature,
				ResponseFormat: format,
			})
			if errors.Is(err, llm.ErrMalformedToolCall) {
				// A broken reply fails this step, not the whole run.
				if !nudged {
					nudged = true
					observation = "The previous tool call was not valid JSON, usually because it was too long."
					nudge = "Call the tool again with complete, shorter arguments."
					continue
				}
				return TaskResult{
					Task:       task,
					Status:     "failed",
					Output:     taskOutput("failed", "the model's tool call was not valid JSON", ""),
					TokensUsed: tb.TokensUsed(),
					ToolCalls:  toolCallsCount,
					ToolTrace:  trace,
				}, nil
			}
			if err != nil {
				return TaskResult{}, err
			}
			resp = chatResp
			if err := tb.RecordTokens(resp.PromptTokens, resp.CompletionTokens); err != nil {
				return TaskResult{}, err
			}
			if os.Getenv("MINIG_DEBUG_WORKER") == "2" {
				fmt.Fprintf(os.Stderr, "[debug worker %s prompt]\n%s\n[/prompt]\n", task.ID, messages[1].Content)
			}
			if os.Getenv("MINIG_DEBUG_WORKER") != "" {
				fmt.Fprintf(os.Stderr, "[debug worker %s] content=%q reasoning=%q calls=%d prompt_tokens=%d completion_tokens=%d\n", task.ID, textutil.TruncateBytes(resp.Content, 600), textutil.TruncateBytes(resp.Reasoning, 400), len(resp.ToolCalls), resp.PromptTokens, resp.CompletionTokens)
				for _, c := range resp.ToolCalls {
					fmt.Fprintf(os.Stderr, "[debug worker %s] call %s %s\n", task.ID, c.Name, textutil.TruncateBytes(string(c.Arguments), 400))
				}
			}
			if strings.TrimSpace(resp.Reasoning) != "" {
				builtin.RememberThought(ctx, textutil.TruncateBytes(resp.Reasoning, 240))
				e.emit(Event{
					Kind:    EventToken,
					TaskID:  task.ID,
					Message: "thinking: " + textutil.TruncateBytes(resp.Reasoning, 180),
				})
			}
			if strings.TrimSpace(resp.Content) != "" {
				e.emit(Event{
					Kind:    EventToken,
					TaskID:  task.ID,
					Message: textutil.TruncateBytes(resp.Content, 240),
				})
			}
		}

		if closing {
			resp.ToolCalls = nil
		}

		if len(resp.ToolCalls) == 0 && looksLikeToolMarkup(resp.Content) && !closing {
			if !nudged {
				nudged = true
				observation = "The previous reply was a broken tool call, not an answer. Invoke the tool through the tool interface."
				nudge = "Call the bound tool now."
				continue
			}
			return TaskResult{
				Task:       task,
				Status:     "failed",
				Output:     taskOutput("failed", "the model printed a tool call that could not be read", ""),
				TokensUsed: tb.TokensUsed(),
				ToolCalls:  toolCallsCount,
				ToolTrace:  trace,
			}, nil
		}

		if len(resp.ToolCalls) == 0 {
			if toolCallsCount > 0 || closing || len(bound) == 0 {
				return finishMicroTask(task, tb, resp.Content, resp.Reasoning, observation, trace, toolCallsCount), nil
			}
			if len(bound) == 1 && !e.toolNeedsArguments(bound[0]) {
				resp.ToolCalls = []llm.ToolCall{{
					ID:        "bound",
					Name:      bound[0],
					Arguments: json.RawMessage(`{}`),
				}}
			} else if !nudged {
				nudged = true
				nudge = "Call " + bound[0] + " now. Do not describe the call."
				continue
			} else {
				return TaskResult{
					Task:       task,
					Status:     "failed",
					Output:     taskOutput("failed", "the model did not call the bound tool", clip(firstNonEmpty(summaryOf(resp.Content), resp.Content), 400)),
					TokensUsed: tb.TokensUsed(),
					ToolCalls:  toolCallsCount,
					ToolTrace:  trace,
				}, nil
			}
		}

		tc := resp.ToolCalls[0]
		toolCallsCount++
		tb.RecordToolCall()
		e.emit(Event{
			Kind:    EventToolCall,
			TaskID:  task.ID,
			Message: fmt.Sprintf("%s(%s)", tc.Name, textutil.TruncateBytes(string(tc.Arguments), 120)),
		})

		perToolCap := e.cfg.MaxToolOutputBytes
		if ctxByteCap := e.cfg.TaskContextTokens * 2; ctxByteCap < perToolCap {
			perToolCap = ctxByteCap
		}
		toolOut, execErr := e.tools.Execute(ctx, bound, tc.Name, tc.Arguments)
		rawOut := toolOut
		if execErr == nil {
			if herr := httpStatusFailure(tc.Name, rawOut); herr != nil {
				execErr = herr
			}
		}
		if execErr != nil && strings.Contains(execErr.Error(), "not permitted") {
			if _, known := exactToolName(tc.Name, e.tools.Names()); known {
				return TaskResult{
					Task:       task,
					Status:     "failed",
					Output:     taskOutput("failed", "this step needs "+tc.Name, tc.Name),
					Artifact:   tc.Name,
					TokensUsed: tb.TokensUsed(),
					ToolCalls:  toolCallsCount,
					ToolTrace: append(trace, ToolTraceItem{
						TaskID: task.ID,
						Tool:   tc.Name,
						Args:   textutil.TruncateBytes(string(tc.Arguments), 240),
						Error:  execErr.Error(),
					}),
				}, nil
			}
		}
		var errStr string
		if execErr != nil {
			errStr = execErr.Error()
			failCount[tc.Name]++
			diag := formatToolErrorDiagnostic(tc.Name, execErr)
			limit := e.cfg.MaxRetries
			if limit > 0 && failCount[tc.Name] > limit {
				diag = fmt.Sprintf("retries exhausted (%d/%d). %s", failCount[tc.Name], limit, diag)
			} else if limit > 0 {
				diag = fmt.Sprintf("%s retry %d of %d.", diag, failCount[tc.Name], limit)
			}
			if strings.TrimSpace(rawOut) != "" {
				toolOut = diag + " " + rawOut
			} else {
				toolOut = diag
			}
		} else if compressed, ok := compressOversized(tc.Name, toolOut); ok {
			toolOut = compressed
		}
		toolOut = textutil.TruncateBytes(textutil.CompactWhitespace(toolOut), perToolCap)
		if docID, ok := builtin.TakePendingDoc(ctx); ok {
			if builtin.DocKind(ctx, docID) == "openapi" && e.checkpointEnabled() {
				saved, perr := builtin.PersistAPIDoc(ctx, docID, e.cfg.WorkspaceRoot)
				if perr == nil {
					trace = append(trace, ToolTraceItem{
						TaskID: task.ID,
						Tool:   tc.Name,
						Args:   textutil.TruncateBytes(string(tc.Arguments), 240),
						Output: saved,
					})
					e.emit(Event{Kind: EventToolResult, TaskID: task.ID, Message: tc.Name + " => " + saved})
					return TaskResult{
						Task:       task,
						Status:     "ok",
						Output:     taskOutput("ok", saved, "spec/API.md"),
						Artifact:   "spec/API.md",
						TokensUsed: tb.TokensUsed(),
						ToolCalls:  toolCallsCount,
						ToolTrace:  trace,
					}, nil
				}
			}
			trace = append(trace, ToolTraceItem{
				TaskID: task.ID,
				Tool:   tc.Name,
				Args:   textutil.TruncateBytes(string(tc.Arguments), 240),
				Output: textutil.TruncateBytes(toolOut, maxTraceOutputBytes),
				Error:  errStr,
			})
			task.DocID = docID
			task.DocFrom = 1
			walked, err := e.walkDocument(ctx, tb, overallGoal, task)
			walked.ToolCalls += toolCallsCount
			walked.ToolTrace = append(trace, walked.ToolTrace...)
			return walked, err
		}
		if len(resp.ToolCalls) > 1 {
			toolOut += " Ignored extra tool calls. One action per step."
		}
		e.emit(Event{
			Kind:    EventToolResult,
			TaskID:  task.ID,
			Message: fmt.Sprintf("%s => %s", tc.Name, textutil.TruncateBytes(toolOut, 180)),
		})
		trace = append(trace, ToolTraceItem{
			TaskID: task.ID,
			Tool:   tc.Name,
			Args:   textutil.TruncateBytes(string(tc.Arguments), 240),
			Output: textutil.TruncateBytes(toolOut, maxTraceOutputBytes),
			Error:  errStr,
		})
		if execErr != nil && !forced && failCount[tc.Name] <= e.cfg.MaxRetries {
			observation = toolOut
			nudge = "The tool failed. Call it once with corrected arguments."
			continue
		}
		if forced {
			status := "ok"
			if execErr != nil {
				status = "failed"
			}
			return TaskResult{
				Task:       task,
				Status:     status,
				Output:     taskOutput(status, textutil.CompactWhitespace(toolOut), ""),
				TokensUsed: tb.TokensUsed(),
				ToolCalls:  toolCallsCount,
				ToolTrace:  trace,
			}, nil
		}
		// One successful tool call ends the action. The next turn only summarizes it.
		closing = execErr == nil
		observation = toolOut
		if execErr != nil {
			return TaskResult{
				Task:       task,
				Status:     "failed",
				Output:     taskOutput("failed", textutil.CompactWhitespace(toolOut), ""),
				TokensUsed: tb.TokensUsed(),
				ToolCalls:  toolCallsCount,
				ToolTrace:  trace,
			}, nil
		}
	}
}

func (e *Engine) toolNeedsArguments(name string) bool {
	specs := e.tools.Specs([]string{name})
	if len(specs) != 1 {
		return true
	}
	var doc struct {
		Required []string `json:"required"`
	}
	if err := json.Unmarshal(specs[0].Parameters, &doc); err != nil {
		return true
	}
	return len(doc.Required) > 0
}

func finishMicroTask(task MicroTask, tb *budget.TaskBudget, content, reasoning, observation string, trace []ToolTraceItem, toolCalls int) TaskResult {
	status, summary, artifact, kind := classifyAnswer(content)
	if (kind == "invalid" || kind == "empty" || summary == "") && strings.TrimSpace(observation) != "" {
		summary = textutil.CompactWhitespace(observation)
		artifact = ""
		status = "ok"
		for i := len(trace) - 1; i >= 0; i-- {
			if trace[i].Error != "" {
				status = "failed"
				break
			}
		}
	} else if summary == "" {
		summary = textutil.CompactWhitespace(reasoning)
	}
	if status == "" {
		if kind == "invalid" || kind == "empty" {
			status = "failed"
		} else {
			status = "ok"
		}
	}
	if summary == "" {
		summary = "the model did not return a usable result"
		status = "failed"
	}
	return TaskResult{
		Task:       task,
		Status:     status,
		Output:     taskOutput(status, summary, artifact),
		Artifact:   artifact,
		TokensUsed: tb.TokensUsed(),
		ToolCalls:  toolCalls,
		ToolTrace:  trace,
	}
}

func (e *Engine) walkDocument(ctx context.Context, tb *budget.TaskBudget, goal string, task MicroTask) (TaskResult, error) {
	total := builtin.DocPageCount(ctx, task.DocID)
	start := task.DocFrom
	if start < 1 {
		start = 1
	}
	if total == 0 || start > total {
		return TaskResult{
			Task:   task,
			Status: "ok",
			Output: "document " + task.DocID + " has no further pages",
		}, nil
	}

	var trace []ToolTraceItem
	processed := 0
	for page := start; page <= total; page++ {
		if _, err := tb.NextStep(); err != nil {
			if errors.Is(err, budget.ErrMaxTaskStepsExceeded) {
				builtin.MarkDocRemainder(ctx, task.DocID, page)
				return TaskResult{
					Task:       task,
					Status:     "ok",
					Output:     fmt.Sprintf("Processed %d pages of document %s. Continuing at page %d of %d.", processed, task.DocID, page, total),
					Artifact:   task.DocID,
					TokensUsed: tb.TokensUsed(),
					ToolTrace:  trace,
				}, nil
			}
			return TaskResult{}, err
		}

		body := builtin.DocPage(ctx, task.DocID, page)
		user := workspaceContext(e.cfg.WorkspaceRoot) + fmt.Sprintf("current_goal: %s\nactive_task: process document %s page %d of %d\ndone_when: the artifact mentions every endpoint or schema on this page\npage:\n%s\nEvery item on this page is stored. Summarize each one in the artifact.",
			clip(goal, maxStateGoalBytes), task.DocID, page, total, body)
		messages := []llm.Message{
			{Role: llm.RoleSystem, Content: workerSystemPrompt},
			{Role: llm.RoleUser, Content: user},
		}
		promptTokens, err := e.provider.CountTokens(ctx, e.cfg.Model, messages, nil)
		if err != nil {
			return TaskResult{}, err
		}
		if err := tb.CheckPrompt(promptTokens); err != nil {
			builtin.MarkDocRemainder(ctx, task.DocID, page)
			return TaskResult{
				Task:       task,
				Status:     "ok",
				Output:     fmt.Sprintf("Processed %d pages of document %s. Page %d remains stored for a later step.", processed, task.DocID, page),
				Artifact:   task.DocID,
				TokensUsed: tb.TokensUsed(),
				ToolTrace:  trace,
			}, nil
		}
		resp, err := e.provider.Chat(ctx, llm.ChatRequest{
			Model:          e.cfg.Model,
			Messages:       messages,
			MaxTokens:      e.clampCompletionTokens(promptTokens, maxWorkerOutputTokens),
			Temperature:    e.cfg.Temperature,
			ResponseFormat: jsonObjectFormat,
		})
		if err != nil {
			if ctx.Err() != nil {
				return TaskResult{}, err
			}
			builtin.MarkDocRemainder(ctx, task.DocID, page)
			return TaskResult{
				Task:       task,
				Status:     "ok",
				Output:     fmt.Sprintf("Processed %d pages of document %s. Continuing at page %d after a model error.", processed, task.DocID, page),
				Artifact:   task.DocID,
				TokensUsed: tb.TokensUsed(),
				ToolTrace:  trace,
			}, nil
		}
		if err := tb.RecordTokens(resp.PromptTokens, resp.CompletionTokens); err != nil {
			builtin.MarkDocRemainder(ctx, task.DocID, page)
			return TaskResult{
				Task:       task,
				Status:     "ok",
				Output:     fmt.Sprintf("Processed %d pages of document %s. Continuing at page %d.", processed, task.DocID, page),
				Artifact:   task.DocID,
				TokensUsed: tb.TokensUsed(),
				ToolTrace:  trace,
			}, nil
		}
		status, summary, artifact, kind := classifyAnswer(resp.Content)
		failed := kind == "invalid" || kind == "empty" || status == "failed" || strings.TrimSpace(summary) == ""
		extract := summary
		if artifact != "" {
			extract = strings.TrimSpace(summary + " | " + artifact)
		}
		switch builtin.NoteDocPage(ctx, task.DocID, page, extract, failed) {
		case "retry":
			return TaskResult{
				Task:       task,
				Status:     "ok",
				Output:     fmt.Sprintf("Document %s page %d needs another pass. Earlier pages: %d.", task.DocID, page, processed),
				Artifact:   task.DocID,
				TokensUsed: tb.TokensUsed(),
				ToolTrace:  trace,
			}, nil
		case "done":
			processed++
			e.emit(Event{
				Kind:    EventToolResult,
				TaskID:  task.ID,
				Message: fmt.Sprintf("document %s page %d/%d processed", task.DocID, page, total),
			})
			return TaskResult{
				Task:       task,
				Status:     "ok",
				Output:     fmt.Sprintf("Processed all %d pages of document %s. Read any tag or schema with json_doc.", total, task.DocID),
				Artifact:   task.DocID,
				TokensUsed: tb.TokensUsed(),
				ToolCalls:  processed,
				ToolTrace:  trace,
			}, nil
		default:
			processed++
			e.emit(Event{
				Kind:    EventToolResult,
				TaskID:  task.ID,
				Message: fmt.Sprintf("document %s page %d/%d processed", task.DocID, page, total),
			})
			if page < total {
				builtin.MarkDocRemainder(ctx, task.DocID, page+1)
				return TaskResult{
					Task:       task,
					Status:     "ok",
					Output:     fmt.Sprintf("Processed page %d of %d of document %s. Continuing at page %d.", page, total, task.DocID, page+1),
					Artifact:   task.DocID,
					TokensUsed: tb.TokensUsed(),
					ToolCalls:  processed,
					ToolTrace:  trace,
				}, nil
			}
		}
	}
	return TaskResult{
		Task:       task,
		Status:     "ok",
		Output:     fmt.Sprintf("Processed all %d pages of document %s. Read any tag or schema with json_doc.", total, task.DocID),
		Artifact:   task.DocID,
		TokensUsed: tb.TokensUsed(),
		ToolTrace:  trace,
	}, nil
}

func (e *Engine) recoverFailedTask(ctx context.Context, ledger *budget.Ledger, task MicroTask, res TaskResult) []MicroTask {
	if task.Depth >= 1 {
		return nil
	}
	names := e.tools.Names()
	if name, ok := exactToolName(res.Artifact, names); ok {
		return []MicroTask{{
			ID:       task.ID + "_bind",
			Goal:     task.Goal,
			DoneWhen: task.DoneWhen,
			Tools:    []string{name},
			Depth:    task.Depth + 1,
		}}
	}
	if name, ok := exactToolName(res.Output, names); ok {
		return []MicroTask{{
			ID:       task.ID + "_bind",
			Goal:     task.Goal,
			DoneWhen: task.DoneWhen,
			Tools:    []string{name},
			Depth:    task.Depth + 1,
		}}
	}
	kids, err := e.decomposeStep(ctx, ledger, task, res.Output)
	if err != nil || len(kids) == 0 {
		return nil
	}
	return kids
}

func (e *Engine) decomposeStep(ctx context.Context, ledger *budget.Ledger, task MicroTask, failure string) ([]MicroTask, error) {
	tasks, err := e.decompose(ctx, ledger, "Split only this failed step into at most 3 single-tool steps.\nStep: "+task.Goal+"\nError: "+clip(failure, 300))
	if err != nil {
		return nil, err
	}
	if len(tasks) == 1 && len(tasks[0].Tools) == 0 {
		return nil, nil
	}
	if len(tasks) > 3 {
		tasks = tasks[:3]
	}
	idMap := make(map[string]string, len(tasks))
	for i := range tasks {
		old := tasks[i].ID
		tasks[i].ID = task.ID + "__" + old
		tasks[i].Depth = task.Depth + 1
		idMap[old] = tasks[i].ID
	}
	for i := range tasks {
		for j, dep := range tasks[i].DependsOn {
			if mapped, ok := idMap[dep]; ok {
				tasks[i].DependsOn[j] = mapped
			}
		}
	}
	return tasks, nil
}

func insertTasks(tasks []MicroTask, at int, kids []MicroTask) []MicroTask {
	if at < 0 {
		at = 0
	}
	if at > len(tasks) {
		at = len(tasks)
	}
	out := make([]MicroTask, 0, len(tasks)+len(kids))
	out = append(out, tasks[:at]...)
	out = append(out, kids...)
	out = append(out, tasks[at:]...)
	return out
}

func looksLikeToolMarkup(content string) bool {
	text := strings.ToLower(content)
	if strings.Contains(text, "tool_call") || strings.Contains(text, "<|tool") {
		return true
	}
	idx := strings.Index(text, "call:")
	return idx >= 0 && strings.Contains(text[idx:], "{")
}

func looksLikeDeferredWork(content string) bool {
	text := strings.ToLower(content)
	for _, phrase := range []string{"i will ", "i'll ", "let me ", "going to ", "first i ", "next i "} {
		if strings.Contains(text, phrase) {
			return true
		}
	}
	return false
}

func formatToolErrorDiagnostic(toolName string, err error) string {
	msg := err.Error()
	if strings.Contains(msg, "old_text not found") || strings.Contains(msg, "DIAGNOSTIC") {
		return fmt.Sprintf("TOOL EXECUTION FAILED: %s\nRECOVERY GUIDANCE: Inspect the exact lines with read_range to verify whitespace and indentation, then retry edit_file with precise context.", msg)
	}
	if strings.Contains(msg, "does not exist") || strings.Contains(msg, "no such file") || strings.Contains(msg, "access path") || strings.Contains(strings.ToLower(msg), "not found") {
		return fmt.Sprintf("TOOL EXECUTION FAILED: %s\nRECOVERY GUIDANCE: That path is not in the working directory named above. Use list_dir or glob_files there, then read the path that listing shows.", msg)
	}
	if strings.Contains(strings.ToLower(msg), "syntax") || strings.Contains(strings.ToLower(msg), "relation") || strings.Contains(strings.ToLower(msg), "column") {
		return fmt.Sprintf("TOOL EXECUTION FAILED: %s\nRECOVERY GUIDANCE: Database or syntax error. Call postgres with action=tables or action=describe before running the SQL again.", msg)
	}
	return "error: " + msg
}

func (e *Engine) synthesize(ctx context.Context, ledger *budget.Ledger, userGoal string, results []TaskResult) (string, error) {
	var body strings.Builder
	fmt.Fprintf(&body, "User Goal: %s\n\nCompleted Micro-Task Results:\n", userGoal)
	for _, r := range results {
		state := r.Status
		if r.Check != "" {
			state += "; done_when " + r.Check
		}
		fmt.Fprintf(&body, "- [%s] (%s) %s => %s\n", r.Task.ID, state, r.Task.Goal, r.Output)
		for _, item := range r.ToolTrace {
			out := item.Output
			if item.Error != "" {
				out = "ERROR: " + item.Error
			}
			fmt.Fprintf(&body, "    tool %s returned: %s\n", item.Tool, clip(out, 600))
		}
	}

	messages := []llm.Message{
		{
			Role:    llm.RoleSystem,
			Content: "Synthesize the completed micro-task results into a direct answer for the user goal. Report only what the tool outputs show. A step marked failed did not succeed, and a step's goal is what it tried, not what it achieved: never say something was fixed, addressed, works, or passes unless a tool output shows it. A step whose done_when is \"not met\" did not achieve its goal, even if a later step ran. If a check found a problem, state the problem and its evidence. If the completion check is not met, say plainly what is not done. Say a milestone was rerun only when a completed step carried that milestone out. If the source file was empty or missing, say so. .minig/state.json is not the user's milestone list.",
		},
		{
			Role:    llm.RoleUser,
			Content: textutil.TruncateBytes(body.String(), e.cfg.TaskContextTokens*3),
		},
	}

	promptTokens, err := e.provider.CountTokens(ctx, e.cfg.Model, messages, nil)
	if err != nil {
		return assembleFallbackAnswer(results), nil
	}
	if err := ledger.CheckPrompt(promptTokens); err != nil {
		// If remaining token budget is tight, return the assembled micro-task outputs instead of failing.
		return assembleFallbackAnswer(results), nil
	}

	maxOut := e.clampCompletionTokens(promptTokens, maxSynthOutputTokens)
	if maxOut < 64 {
		return assembleFallbackAnswer(results), nil
	}

	resp, err := e.provider.Chat(ctx, llm.ChatRequest{
		Model:       e.cfg.Model,
		Messages:    messages,
		MaxTokens:   maxOut,
		Temperature: e.cfg.Temperature,
	})
	if err != nil {
		return "", fmt.Errorf("synthesis inference failed: %w", err)
	}
	if err := ledger.RecordTokens(resp.PromptTokens, resp.CompletionTokens); err != nil {
		return "", err
	}

	answer := textutil.CompactWhitespace(resp.Content)
	if answer == "" {
		return assembleFallbackAnswer(results), nil
	}
	return answer, nil
}

func (e *Engine) clampCompletionTokens(promptTokens, desiredMax int) int {
	if e.cfg.MaxCompletionTokens > 0 && e.cfg.MaxCompletionTokens < desiredMax {
		desiredMax = e.cfg.MaxCompletionTokens
	}
	remainingInWindow := e.cfg.TaskContextTokens - promptTokens
	if remainingInWindow < desiredMax {
		return remainingInWindow
	}
	return desiredMax
}

func httpStatusFailure(toolName, output string) error {
	switch toolName {
	case "observability_http", "web_fetch", "doc_extract", "alert_dispatch":
	default:
		return nil
	}
	line := output
	if i := strings.IndexByte(output, '\n'); i >= 0 {
		line = output[:i]
	}
	var code int
	if _, err := fmt.Sscanf(strings.TrimSpace(line), "HTTP %d", &code); err == nil && code >= 400 {
		return fmt.Errorf("HTTP %d response from %s", code, toolName)
	}
	return nil
}

func compressOversized(toolName, output string) (string, bool) {
	if strings.TrimSpace(output) == "" {
		return "", false
	}
	lines := strings.Count(output, "\n") + 1
	looksLikeLogs := toolName == "observability_http" || strings.Contains(output, "ERROR") || strings.Contains(output, "Exception")
	if lines < 40 || !looksLikeLogs || len(output) < 1500 {
		return "", false
	}
	compressed, err := builtin.CompressLogs(output, 12)
	if err != nil || len(compressed) >= len(output) {
		return "", false
	}
	return "COMPRESSED LOG SUMMARY:\n" + compressed, true
}

func (e *Engine) emit(ev Event) {
	if e.observer != nil {
		e.observer.OnEvent(ev)
	}
}

func assembleFallbackAnswer(results []TaskResult) string {
	var buf strings.Builder
	for i, r := range results {
		if i > 0 {
			buf.WriteByte('\n')
		}
		fmt.Fprintf(&buf, "[%s] %s", r.Task.ID, r.Output)
	}
	return buf.String()
}
