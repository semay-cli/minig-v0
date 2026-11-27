package agent

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/semay-cli/minig-v0/internal/jsonschema"
	"github.com/semay-cli/minig-v0/internal/textutil"
)

const (
	maxBoundTools     = 3
	maxStepSummary    = 180
	maxStateGoalBytes = 240
	maxObservation    = 8192
)

const workerSystemPrompt = `Do the active task in one step.
The working_directory in the user message is the directory the agent was called from. Paths are relative to it.
.minig/state.json is an internal record of an earlier run. It is not the user's milestone list. Do not open it.
If the source file has no text, status is failed. Do not say the milestones were rerun.
If a tool is bound, call it immediately. Do not describe the call in reasoning.
After the tool result arrives, answer in one sentence and stop. Do not call the tool again.
If no tool is bound and the user asked a question, answer in prose.
Do not call generate_ui. Read the existing file or change one file yourself.
JSON when a tool ran: {"status":"ok","summary":"one sentence","artifact":"fact the next step needs"}
status is "ok" or "failed". A sentence about later work is not a result.`

const taskContractSchema = `{
	"type": "object",
	"required": ["status", "summary"],
	"properties": {
		"status": {"type": "string", "enum": ["ok", "failed"]},
		"summary": {"type": "string"},
		"artifact": {"type": "string"}
	}
}`

func (e *Engine) toolIndex() string {
	specs := e.tools.Specs(nil)
	var buf strings.Builder
	for _, spec := range specs {
		fmt.Fprintf(&buf, "%s: %s\n", spec.Name, clip(spec.Description, 80))
	}
	return strings.TrimRight(buf.String(), "\n")
}

func renderTaskPrompt(root, goal string, task MicroTask, done []TaskResult, observation, toolIndex, nudge, checklist string) string {
	var buf strings.Builder
	buf.WriteString(workspaceContext(root))
	if item := checklistFocus(checklist); item != "" {
		fmt.Fprintf(&buf, "next_checklist_item: %s\n", clip(item, maxStateGoalBytes))
	}
	fmt.Fprintf(&buf, "current_goal: %s\n", clip(goal, maxStateGoalBytes))
	fmt.Fprintf(&buf, "active_task: [%s] %s\n", task.ID, clip(task.Goal, maxStateGoalBytes))
	if strings.TrimSpace(task.DoneWhen) != "" {
		fmt.Fprintf(&buf, "done_when: %s\n", clip(task.DoneWhen, maxStepSummary))
	}
	if len(task.Tools) == 0 {
		buf.WriteString("bound_tools: none\n")
	} else {
		fmt.Fprintf(&buf, "bound_tools: %s\n", strings.Join(task.Tools, ", "))
	}
	buf.WriteString("completed_steps:\n")
	if len(done) == 0 {
		buf.WriteString("- none\n")
	} else {
		for _, res := range done {
			fmt.Fprintf(&buf, "- %s: %s\n", res.Task.ID, clip(res.Output, maxStepSummary))
		}
	}
	if art := dependencyArtifacts(task, done); art != "" {
		fmt.Fprintf(&buf, "relevant_artifacts:\n%s\n", art)
	}
	if strings.TrimSpace(task.Context) != "" {
		fmt.Fprintf(&buf, "failure_evidence:\n%s\n", task.Context)
	}
	if strings.TrimSpace(observation) != "" {
		fmt.Fprintf(&buf, "last_observation:\n%s\n", clip(observation, maxObservation))
	}
	if strings.TrimSpace(nudge) != "" {
		fmt.Fprintf(&buf, "instruction: %s\n", nudge)
	}
	if strings.TrimSpace(toolIndex) != "" {
		fmt.Fprintf(&buf, "available_tools_summary:\n%s\n", toolIndex)
	}
	return buf.String()
}

func checklistFocus(raw string) string {
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "- [ ]") {
			return strings.TrimSpace(strings.TrimPrefix(line, "- [ ]"))
		}
	}
	return ""
}

func dependencyArtifacts(task MicroTask, done []TaskResult) string {
	byID := make(map[string]TaskResult, len(done))
	for _, res := range done {
		byID[res.Task.ID] = res
	}
	var buf strings.Builder
	refs := append(append([]string(nil), task.DependsOn...), task.Uses...)
	for _, dep := range refs {
		res, ok := byID[dep]
		if !ok {
			continue
		}
		if text := evidenceOf(res); text != "" {
			fmt.Fprintf(&buf, "- %s: %s\n", dep, text)
		}
	}
	// Without named dependencies the step still sees what the previous step
	// found: a file list or a read result is what the next action needs, and
	// a one-line summary of it leads to guessed paths.
	if buf.Len() == 0 && len(done) > 0 && len(task.DependsOn) == 0 {
		last := done[len(done)-1]
		if text := evidenceOf(last); text != "" {
			fmt.Fprintf(&buf, "- %s (previous step): %s\n", last.Task.ID, text)
		}
	}
	return strings.TrimRight(buf.String(), "\n")
}

// evidenceOf is what a finished step found: its successful tool outputs, or
// its artifact or summary when it called no tool.
func evidenceOf(res TaskResult) string {
	var parts []string
	for _, item := range res.ToolTrace {
		if item.Error == "" && strings.TrimSpace(item.Output) != "" {
			parts = append(parts, item.Tool+": "+item.Output)
		}
	}
	text := strings.Join(parts, "\n")
	if text == "" {
		text = res.Artifact
	}
	if strings.TrimSpace(text) == "" {
		text = res.Output
	}
	return clip(text, 1500)
}

func classifyAnswer(content string) (status, summary, artifact, kind string) {
	trimmed := strings.TrimSpace(content)
	if trimmed == "" {
		return "", "", "", "empty"
	}
	if !strings.HasPrefix(trimmed, "{") {
		return "ok", textutil.CompactWhitespace(trimmed), "", "prose"
	}
	blob, ok := extractJSONObject(trimmed)
	if !ok {
		return "", "", "", "invalid"
	}
	raw := json.RawMessage(blob)
	if err := jsonschema.Validate(raw, json.RawMessage(taskContractSchema)); err != nil {
		return "", "", "", "invalid"
	}
	var doc struct {
		Status   string `json:"status"`
		Summary  string `json:"summary"`
		Artifact string `json:"artifact"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return "", "", "", "invalid"
	}
	return strings.ToLower(strings.TrimSpace(doc.Status)), textutil.CompactWhitespace(doc.Summary), textutil.CompactWhitespace(doc.Artifact), "contract"
}

func taskOutput(status, summary, artifact string) string {
	summary = clip(summary, 1000)
	if summary == "" {
		summary = "(no output)"
	}
	if status == "failed" {
		if artifact != "" {
			return clip("failed: "+summary+" | "+artifact, 1000)
		}
		return clip("failed: "+summary, 1000)
	}
	return summary
}

// splitAtomic gives each micro-task at most one tool. Tasks that listed several
// tools become a chain so a small model never sees more than one schema.
func splitAtomic(tasks []MicroTask) []MicroTask {
	lastID := make(map[string]string, len(tasks))
	var out []MicroTask
	for _, task := range tasks {
		tools := append([]string(nil), task.Tools...)
		if len(tools) > maxBoundTools {
			tools = tools[:maxBoundTools]
		}
		if len(tools) == 0 {
			task.Tools = []string{}
			out = append(out, task)
			lastID[task.ID] = task.ID
			continue
		}
		prev := append([]string(nil), task.DependsOn...)
		var last string
		for i, name := range tools {
			child := task
			child.Tools = []string{name}
			if i == 0 {
				child.ID = task.ID
				child.DependsOn = prev
			} else {
				child.ID = uniqueTaskID(task.ID+"_"+name, out)
				child.Goal = task.Goal + " [" + name + "]"
				child.DependsOn = []string{last}
			}
			out = append(out, child)
			last = child.ID
		}
		lastID[task.ID] = last
	}
	for i := range out {
		rewritten := make([]string, 0, len(out[i].DependsOn))
		seen := map[string]struct{}{}
		for _, dep := range out[i].DependsOn {
			if mapped, ok := lastID[dep]; ok && !strings.HasPrefix(out[i].ID, dep+"_") {
				dep = mapped
			}
			if dep == "" || dep == out[i].ID {
				continue
			}
			if _, ok := seen[dep]; ok {
				continue
			}
			seen[dep] = struct{}{}
			rewritten = append(rewritten, dep)
		}
		out[i].DependsOn = rewritten
	}
	return out
}

func uniqueTaskID(base string, existing []MicroTask) string {
	used := map[string]struct{}{}
	for _, task := range existing {
		used[task.ID] = struct{}{}
	}
	if _, ok := used[base]; !ok {
		return base
	}
	for n := 2; ; n++ {
		id := fmt.Sprintf("%s_%d", base, n)
		if _, ok := used[id]; !ok {
			return id
		}
	}
}

func exactToolName(text string, names []string) (string, bool) {
	text = strings.Trim(strings.TrimSpace(text), "`\"'")
	if text == "" {
		return "", false
	}
	for _, name := range names {
		if text == name {
			return name, true
		}
	}
	if i := strings.LastIndex(text, "|"); i >= 0 {
		return exactToolName(text[i+1:], names)
	}
	return "", false
}

func clip(s string, max int) string {
	s = textutil.CompactWhitespace(s)
	if max <= 0 || len(s) <= max {
		return s
	}
	return textutil.TruncateBytes(s, max)
}

func boundToolNames(tools []string) []string {
	if len(tools) == 0 {
		return []string{}
	}
	if len(tools) > maxBoundTools {
		tools = tools[:maxBoundTools]
	}
	out := make([]string, 0, len(tools))
	seen := map[string]struct{}{}
	for _, name := range tools {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	return out
}
