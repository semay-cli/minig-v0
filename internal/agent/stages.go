package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/semay-cli/minig-v0/internal/budget"
	"github.com/semay-cli/minig-v0/internal/textutil"
)

// Every run follows three stages:
//  1. fix the prompt: restate the request on its own terms (goal, task type,
//     completion check, constraints, missing information) without assuming it
//     resembles an earlier request;
//  2. plan from that fixed prompt, not from the raw wording;
//  3. execute, re-plan the remaining steps when a step fails, and check the
//     result against the completion check before reporting done.
// Stages 1 and 2 share one planner call so a small local model pays for them once.

// FixedPrompt is the stage-1 restatement of a request.
type FixedPrompt struct {
	Goal        string   `json:"goal"`
	Type        string   `json:"type"`
	DoneWhen    string   `json:"done_when"`
	Constraints []string `json:"constraints"`
	Missing     []string `json:"missing"`
}

const fixedPromptInstructions = `Before planning, restate the request on its own terms. Judge it only by its own words: it may be a different kind of task from anything earlier.
Put the restatement first in the JSON as "fixed": {"goal":"what done looks like","type":"question|research|coding|analysis|writing|troubleshooting|data|build|other","done_when":"one objective check that proves the goal is met","constraints":["limits the request sets"],"missing":["each ambiguity, with the assumption you will make"]}.
Then plan the tasks from the fixed goal, not from the raw wording.
`

func parseFixedPrompt(raw string) *FixedPrompt {
	obj, ok := extractJSONObject(raw)
	if !ok {
		return nil
	}
	var env struct {
		Fixed *FixedPrompt `json:"fixed"`
	}
	if json.Unmarshal([]byte(obj), &env) != nil || env.Fixed == nil {
		return nil
	}
	f := env.Fixed
	f.Goal = textutil.CompactWhitespace(f.Goal)
	f.Type = strings.ToLower(textutil.CompactWhitespace(f.Type))
	f.DoneWhen = textutil.CompactWhitespace(f.DoneWhen)
	f.Constraints = compactList(f.Constraints)
	f.Missing = compactList(f.Missing)
	if f.Goal == "" {
		return nil
	}
	return f
}

func compactList(in []string) []string {
	var out []string
	for _, s := range in {
		if s = textutil.CompactWhitespace(s); s != "" {
			out = append(out, clip(s, 240))
		}
	}
	return out
}

// Brief renders the fixed prompt as the working goal for later stages. The
// original request follows it so no detail of the user's wording is lost.
func (f *FixedPrompt) Brief(original string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Goal: %s\n", f.Goal)
	if f.Type != "" {
		fmt.Fprintf(&b, "Task type: %s\n", f.Type)
	}
	if f.DoneWhen != "" {
		fmt.Fprintf(&b, "Done when: %s\n", f.DoneWhen)
	}
	if len(f.Constraints) > 0 {
		fmt.Fprintf(&b, "Constraints: %s\n", strings.Join(f.Constraints, "; "))
	}
	if len(f.Missing) > 0 {
		fmt.Fprintf(&b, "Assumptions for missing info: %s\n", strings.Join(f.Missing, "; "))
	}
	if strings.TrimSpace(original) != "" && !strings.Contains(original, f.Goal) {
		fmt.Fprintf(&b, "Original request: %s\n", clip(original, 1200))
	}
	return b.String()
}

// Summary is the one-line form shown to the user when the run starts.
func (f *FixedPrompt) Summary() string {
	s := "understood as"
	if f.Type != "" {
		s += " (" + f.Type + ")"
	}
	s += ": " + f.Goal
	if f.DoneWhen != "" {
		s += " — done when " + f.DoneWhen
	}
	if len(f.Missing) > 0 {
		s += " — assuming " + strings.Join(f.Missing, "; ")
	}
	return s
}

// maxReplans bounds how often one run rewrites its remaining steps after a
// failure.
const maxReplans = 3

// replanRest replaces the steps after a failed one with steps planned from
// the fixed goal, the work done so far, and the failure.
func (e *Engine) replanRest(ctx context.Context, ledger *budget.Ledger, active string, results []TaskResult, failed MicroTask, res TaskResult) ([]MicroTask, error) {
	prompt := nextSlicePrompt(active, results) +
		"\nThe step \"" + clip(failed.Goal, 160) + "\" failed: " + clip(res.Output, 400) +
		"\nPlan the remaining steps again so the goal is still reached. Take a different route around the failure."
	next, _, err := e.planTasks(ctx, ledger, prompt, maxSliceTasks, false)
	if err != nil {
		return nil, err
	}
	return freshTasks(next, results), nil
}

// withStages adds to the answer what stage 1 assumed and, when the final
// completion check still found a gap, what is not done.
func withStages(answer string, f *FixedPrompt, gap string) string {
	answer = strings.TrimRight(answer, "\n")
	if f != nil && len(f.Missing) > 0 {
		answer += "\n\nAssumptions made: " + strings.Join(f.Missing, "; ")
	}
	if gap != "" {
		answer += "\n\nNot done yet: " + gap
	}
	return answer
}

// gapTools binds the tools a missing-work step can call: those its text
// names, plus a small core for finding and reading things and running code.
// A step without bound tools can only describe the work.
func gapTools(text string, available []string) []string {
	core := map[string]bool{"glob_files": true, "read_range": true, "list_dir": true, "search_text": true, "file_info": true, "workspace_code": true, "workspace_terminal": true, "sandbox_python": true}
	lower := strings.ToLower(text)
	var out []string
	for _, name := range available {
		if core[name] || strings.Contains(lower, strings.ToLower(name)) {
			out = append(out, name)
		}
	}
	return out
}

var claimedPath = regexp.MustCompile(`(?:[A-Za-z0-9_.-]+/)*[A-Za-z0-9_-]+\.(?:go|ts|tsx|js|jsx|json|md|py|yaml|yml|toml|txt|css|html|sql|sh)\b`)

// ungroundedPaths lists file paths an answer states that no tool output or
// task goal shows. A small model's judge can miss an invented file name; this
// check cannot.
func ungroundedPaths(answer string, results []TaskResult) []string {
	var evidence strings.Builder
	for _, r := range results {
		evidence.WriteString(r.Task.Goal + "\n")
		for _, item := range r.ToolTrace {
			if item.Error == "" {
				evidence.WriteString(item.Output + "\n" + item.Args + "\n")
			}
		}
	}
	ev := evidence.String()
	seen := map[string]bool{}
	var out []string
	for _, p := range claimedPath.FindAllString(answer, -1) {
		if seen[p] || strings.Contains(ev, p) {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	return out
}
