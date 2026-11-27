package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"

	"github.com/semay-cli/minig-v0/internal/budget"
	"github.com/semay-cli/minig-v0/internal/llm"
)

// The two judgements below are what keeps a run honest about the request:
// what the request means given the project's state, and whether the work done
// actually answers it. Keyword rules miss phrasings ("run the last mile stone
// again and fix errors"); the model reads them against the real plan.

const routeSystemPrompt = `You route a request inside a project that has a saved build plan.
Return JSON only: {"resume":true|false,"milestones":["m17"],"reason":"short"}.
resume is true only when the request explicitly asks to continue, resume, rerun, or finish the saved plan, its milestones, or TODO.md. A new request about the same project (fix an error, add a feature, explain something) is resume=false: it is planned fresh as its own task. milestones lists the plan IDs the request names (empty for the whole plan; "the last milestone" is the last ID). resume is false for questions, explanations, or work unrelated to the plan.`

const outcomeSystemPrompt = `You check whether finished work answers a request.
Return JSON only: {"done":true|false,"missing":"what still has to be done, as one concrete instruction"}.
done is true only when the results carry out what the request asks and meet its "Done when" check if one is given.
Judge from the tool outputs, not from the step summaries: every fact the answer depends on (a name, a number, a path) must appear in a tool output. A tool that could not run (not found, refused, timed out, bad arguments) proves nothing. A check that ran and reported a failing result (page check failed, a test failed, a non-200 status) is evidence of that result. A summary that states facts no tool output shows is not done.
A comparison (largest, most, best, all, every) needs tool output that measures every candidate, not one of them.
When the request asks to check, verify, test, or report whether something holds, it is done once the check ran and its result is known: a failing result is the answer, not missing work. Never ask to fix or change what the request only asked to check.
Listing or reading files does not carry out a request to run, build, fix, or change something.`

// smallJSON makes one short JSON call. ok is false when the call could not be
// made or returned nothing usable; callers then keep their default.
func (e *Engine) smallJSON(ctx context.Context, ledger *budget.Ledger, system, user string, maxOut int) (string, bool) {
	messages := []llm.Message{{Role: llm.RoleSystem, Content: system}, {Role: llm.RoleUser, Content: user}}
	promptTokens, err := e.provider.CountTokens(ctx, e.cfg.Model, messages, nil)
	if err != nil || ledger.CheckPrompt(promptTokens) != nil {
		return "", false
	}
	out := e.clampCompletionTokens(promptTokens, maxOut)
	if out < 32 {
		return "", false
	}
	resp, err := e.provider.Chat(ctx, llm.ChatRequest{Model: e.cfg.Model, Messages: messages, MaxTokens: out, Temperature: 0, ResponseFormat: jsonObjectFormat})
	if err != nil {
		return "", false
	}
	_ = ledger.RecordTokens(resp.PromptTokens, resp.CompletionTokens)
	if os.Getenv("MINIG_DEBUG_PLAN") != "" {
		fmt.Fprintf(os.Stderr, "[debug judge] %s\n", modelJSON(resp))
	}
	obj, ok := extractJSONObject(modelJSON(resp))
	return obj, ok
}

// routeToPlan asks the model whether a request is about the saved plan, given
// the plan's milestones and their state.
func (e *Engine) routeToPlan(ctx context.Context, ledger *budget.Ledger, prompt string, plan *agentPlan) ([]string, bool) {
	var b strings.Builder
	fmt.Fprintf(&b, "Request: %s\n\nSaved plan milestones:\n", clip(prompt, 1500))
	for _, m := range plan.Milestones {
		fmt.Fprintf(&b, "%s [%s] %s\n", m.ID, m.Status, m.Title)
	}
	obj, ok := e.smallJSON(ctx, ledger, routeSystemPrompt, b.String(), 160)
	if !ok {
		return nil, false
	}
	var v struct {
		Resume     bool     `json:"resume"`
		Milestones []string `json:"milestones"`
	}
	if json.Unmarshal([]byte(obj), &v) != nil || !v.Resume {
		return nil, false
	}
	known := map[string]bool{}
	for _, m := range plan.Milestones {
		known[m.ID] = true
	}
	var focus []string
	for _, id := range v.Milestones {
		id = strings.ToLower(strings.TrimSpace(id))
		if !strings.HasPrefix(id, "m") {
			id = "m" + id
		}
		if known[id] {
			focus = append(focus, id)
		}
	}
	if len(focus) == len(plan.Milestones) {
		focus = nil
	}
	return focus, true
}

// outcomeGap asks whether the results answer the request. It returns the
// missing work, or "" when the request is met or the check cannot run.
func (e *Engine) outcomeGap(ctx context.Context, ledger *budget.Ledger, goal string, results []TaskResult) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Request: %s\n\nResults:\n", clip(goal, 1500))
	for _, r := range results {
		fmt.Fprintf(&b, "- Step: %s [%s]\n  Summary: %s\n", clip(r.Task.Goal, 160), r.Status, clip(r.Output, 300))
		for _, item := range r.ToolTrace {
			out := item.Output
			if item.Error != "" {
				out = "ERROR: " + item.Error
			}
			fmt.Fprintf(&b, "  Tool %s(%s) returned: %s\n", item.Tool, clip(item.Args, 160), clip(out, 700))
		}
	}
	obj, ok := e.smallJSON(ctx, ledger, outcomeSystemPrompt, clip(b.String(), 12000), 200)
	if !ok {
		return ""
	}
	var v struct {
		Done    *bool  `json:"done"`
		Missing string `json:"missing"`
	}
	if json.Unmarshal([]byte(obj), &v) != nil || v.Done == nil || *v.Done {
		return ""
	}
	return strings.TrimSpace(v.Missing)
}

var actionRequest = regexp.MustCompile(`(?i)\b(run|re-?run|build|fix|repair|create|implement|install|update|add|write|generate|make|change|refactor|deploy|finish|continue|resume|scaffold|migrate|delete|remove)\b`)

// needsOutcomeCheck is true when the request asks for action but the results
// changed nothing and ran no command: the case where a run "succeeds" by
// listing or reading files.
func needsOutcomeCheck(goal string, results []TaskResult) bool {
	if !actionRequest.MatchString(goal) || len(changedPaths(results)) > 0 {
		return false
	}
	for _, r := range results {
		for _, item := range r.ToolTrace {
			if item.Error == "" && (strings.Contains(item.Tool, "terminal") || strings.Contains(item.Tool, "command") || strings.Contains(item.Tool, "shell")) {
				return false
			}
		}
	}
	return true
}
