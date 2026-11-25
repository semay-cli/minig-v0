package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/semay-cli/minig-v0/internal/budget"
	"github.com/semay-cli/minig-v0/internal/checkpoint"
	"github.com/semay-cli/minig-v0/internal/llm"
	"github.com/semay-cli/minig-v0/internal/textutil"
	"github.com/semay-cli/minig-v0/internal/tool/builtin"
)

const verifierSystemPrompt = "You are the verifier. You did not do the work. Judge only the check output below.\n" +
	"Return JSON only: {\"confirmed\":true,\"evidence\":\"the exact line or fact that proves it\"}.\n" +
	"Set confirmed to false when the output shows an error, a failing test, or does not show the change."

// mutatingTools change workspace files. A run that used one of them must pass
// the Verifier before it may report success.
var mutatingTools = map[string]bool{
	"write_file":  true,
	"edit_file":   true,
	"append_file": true,
	"create_file": true,
	"delete_file": true,
	"generate_ui": true,
}

var tracePathPattern = regexp.MustCompile(`"(?:path|spec_path)"\s*:\s*"([^"]+)"`)

// changedPaths lists workspace paths written by successful tool calls, in order.
func changedPaths(results []TaskResult) []string {
	var out []string
	seen := map[string]bool{}
	for _, res := range results {
		for _, item := range res.ToolTrace {
			if !mutatingTools[item.Tool] || item.Error != "" {
				continue
			}
			path := ""
			if m := tracePathPattern.FindStringSubmatch(item.Args); m != nil {
				path = m[1]
			}
			if path == "" {
				path = "(" + item.Tool + ")"
			}
			if !seen[path] {
				seen[path] = true
				out = append(out, path)
			}
		}
	}
	return out
}

// verifyPlan picks one objective check for the changed files. A build or test
// command is preferred; reading back the last written file is the fallback.
func (e *Engine) verifyPlan(paths []string) (MicroTask, bool) {
	root := e.cfg.WorkspaceRoot
	_, hasTerminal := e.tools.Lookup("workspace_terminal")
	has := func(ext ...string) bool {
		for _, p := range paths {
			for _, x := range ext {
				if strings.HasSuffix(p, x) {
					return true
				}
			}
		}
		return false
	}
	task := MicroTask{ID: "verify", DoneWhen: "the check output proves or disproves the change", NoFollow: true}
	if hasTerminal && root != "" {
		switch {
		case has(".go") && fileExists(root, "go.mod"):
			task.Tools, task.ForceCommand = []string{"workspace_terminal"}, "go build ./... && go test ./..."
		case has(".ts", ".tsx") && fileExists(root, "tsconfig.json"):
			task.Tools, task.ForceCommand = []string{"workspace_terminal"}, "npx tsc --noEmit"
		case fileExists(root, "package.json") && packageHasBuild(root):
			task.Tools, task.ForceCommand = []string{"workspace_terminal"}, "npm run build"
		}
		if task.ForceCommand != "" {
			task.ForceTimeout = 300
			task.Goal = "Verifier: run " + task.ForceCommand
			return task, true
		}
	}
	if _, ok := e.tools.Lookup("read_range"); !ok {
		return MicroTask{}, false
	}
	for i := len(paths) - 1; i >= 0; i-- {
		p := paths[i]
		if strings.HasPrefix(p, "(") || root == "" {
			continue
		}
		if info, err := os.Stat(filepath.Join(root, p)); err == nil && !info.IsDir() {
			task.Tools, task.ForceCommand = []string{"read_range"}, p
			task.Goal = "Verifier: read back " + p
			return task, true
		}
	}
	return MicroTask{}, false
}

func packageHasBuild(root string) bool {
	raw, err := os.ReadFile(filepath.Join(root, "package.json"))
	if err != nil {
		return false
	}
	var pkg struct {
		Scripts map[string]string `json:"scripts"`
	}
	return json.Unmarshal(raw, &pkg) == nil && pkg.Scripts["build"] != ""
}

// verify runs one objective check and asks the model to judge its output.
// Go overrides the judge: a failed command is never confirmed.
func (e *Engine) verify(ctx context.Context, ledger *budget.Ledger, goal string, results []TaskResult) (*checkpoint.Verification, TaskResult, bool, error) {
	task, ok := e.verifyPlan(changedPaths(results))
	if !ok {
		v := &checkpoint.Verification{Check: "none", Evidence: "no objective check is available for the changed files"}
		return v, TaskResult{}, false, nil
	}
	if ledger.Stats().TasksStarted >= e.cfg.MaxMicroTasks {
		v := &checkpoint.Verification{Check: task.ForceCommand, Tool: task.Tools[0], Evidence: "micro-task budget exhausted before verification"}
		return v, TaskResult{}, false, nil
	}
	tb, err := ledger.StartTask(task.ID)
	if err != nil {
		return nil, TaskResult{}, false, err
	}
	e.emit(Event{Kind: EventTaskStart, TaskID: task.ID, Message: task.Goal, Stats: ledger.Stats()})
	res, err := e.executeMicroTask(ctx, tb, goal, task, results)
	if err != nil {
		return nil, TaskResult{}, false, err
	}
	tb.Complete()
	output := res.Output
	if len(res.ToolTrace) > 0 && res.ToolTrace[len(res.ToolTrace)-1].Error != "" {
		res.Status = "failed"
	}

	v := &checkpoint.Verification{Check: task.ForceCommand, Tool: task.Tools[0]}
	confirmed, evidence := e.judge(ctx, ledger, goal, task, output)
	switch {
	case res.Status == "failed":
		v.Confirmed = false
		if evidence == "" {
			evidence = textutil.TruncateBytes(output, 600)
		}
	case evidence == "" && task.Tools[0] == "workspace_terminal":
		// The judge reply was unreadable; a zero exit code is still objective proof.
		v.Confirmed = true
		evidence = "exit 0: " + tail(output, 400)
	default:
		v.Confirmed = confirmed
	}
	v.Evidence = evidence
	if v.Confirmed {
		builtin.MarkVerified(ctx, "verifier")
		res.Status = "ok"
	} else {
		res.Status = "failed"
	}
	res.Output = taskOutput(res.Status, "verifier: "+v.Evidence, v.Check)
	e.emit(Event{Kind: EventTaskDone, TaskID: task.ID, Message: res.Output, Stats: ledger.Stats()})
	return v, res, true, nil
}

func (e *Engine) judge(ctx context.Context, ledger *budget.Ledger, goal string, task MicroTask, output string) (bool, string) {
	user := fmt.Sprintf("Goal: %s\nCheck: %s %s\nOutput:\n%s", clip(goal, 400), task.Tools[0], task.ForceCommand, tail(output, 3000))
	messages := []llm.Message{
		{Role: llm.RoleSystem, Content: verifierSystemPrompt},
		{Role: llm.RoleUser, Content: user},
	}
	promptTokens, err := e.provider.CountTokens(ctx, e.cfg.Model, messages, nil)
	if err != nil || ledger.CheckPrompt(promptTokens) != nil {
		return false, ""
	}
	maxOut := e.clampCompletionTokens(promptTokens, 192)
	if maxOut < 32 {
		return false, ""
	}
	resp, err := e.provider.Chat(ctx, llm.ChatRequest{
		Model:          e.cfg.Model,
		Messages:       messages,
		MaxTokens:      maxOut,
		Temperature:    0.0,
		ResponseFormat: jsonObjectFormat,
	})
	if err != nil {
		return false, ""
	}
	_ = ledger.RecordTokens(resp.PromptTokens, resp.CompletionTokens)
	return parseVerdict(modelJSON(resp))
}

func parseVerdict(raw string) (bool, string) {
	obj, ok := extractJSONObject(raw)
	if !ok {
		return false, ""
	}
	var v struct {
		Confirmed *bool  `json:"confirmed"`
		Evidence  string `json:"evidence"`
	}
	if json.Unmarshal([]byte(obj), &v) != nil || v.Confirmed == nil {
		return false, ""
	}
	evidence := strings.TrimSpace(v.Evidence)
	if evidence == "" {
		return false, ""
	}
	return *v.Confirmed, textutil.TruncateBytes(evidence, 600)
}

func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return "..." + s[len(s)-n:]
}

// verifyAndPatch runs the Verifier and, when it fails, plans one patch step
// from the failure evidence and verifies again.
func (e *Engine) verifyAndPatch(ctx context.Context, ledger *budget.Ledger, goal string, results []TaskResult) (*checkpoint.Verification, []TaskResult, error) {
	v, res, ran, err := e.verify(ctx, ledger, goal, results)
	if err != nil || !ran {
		return v, results, err
	}
	results = append(results, res)
	if v.Confirmed || ledger.Stats().TasksStarted+2 > e.cfg.MaxMicroTasks {
		return v, results, nil
	}
	prompt := fmt.Sprintf("%s\nVerification failed (%s): %s\nPlan one step that fixes this failure.", clip(goal, 400), v.Check, clip(v.Evidence, 500))
	patch, _, err := e.planTasks(ctx, ledger, prompt, 1, false)
	if err != nil || len(patch) == 0 {
		return v, results, err
	}
	task := patch[0]
	task.ID = "patch"
	task.NoFollow = true
	tb, err := ledger.StartTask(task.ID)
	if err != nil {
		return v, results, nil
	}
	e.emit(Event{Kind: EventTaskStart, TaskID: task.ID, Message: task.Goal, Stats: ledger.Stats()})
	pres, err := e.executeMicroTask(ctx, tb, goal, task, results)
	if err != nil {
		return v, results, err
	}
	tb.Complete()
	results = append(results, pres)
	e.emit(Event{Kind: EventTaskDone, TaskID: task.ID, Message: pres.Output, Stats: ledger.Stats()})
	v2, res2, ran2, err := e.verify(ctx, ledger, goal, results)
	if err != nil || !ran2 {
		return v, results, err
	}
	return v2, append(results, res2), nil
}
