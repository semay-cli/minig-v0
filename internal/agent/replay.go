package agent

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/semay-cli/minig-v0/internal/tool/builtin"
)

var (
	replayFilePattern = regexp.MustCompile(`(?i)[\w./-]+\.md\b`)
	replayLastPattern = regexp.MustCompile(`(?i)\blast\s+(\d+)\b`)
)

// milestoneReplay turns "rerun the last N milestones" of a named file into
// concrete tasks. The file on disk is the list. .minig/state.json is an
// earlier run record and is not consulted.
// ok is false when the goal is not a replay request.
// A non-empty answer means the file cannot supply milestones and the run
// should stop with that answer.
func (e *Engine) milestoneReplay(goal string) (tasks []MicroTask, answer string, ok bool) {
	file, n, ok := replayRequest(goal)
	if !ok {
		return nil, "", false
	}
	root := strings.TrimSpace(e.cfg.WorkspaceRoot)
	if root == "" {
		return nil, "There is no working directory to read " + file + " from.", true
	}
	rel, text, err := builtin.ProjectText(root, file)
	if err != nil {
		return nil, fmt.Sprintf("%s was not found in %s. %s", file, root, err.Error()), true
	}
	if strings.TrimSpace(text) == "" {
		shown := rel
		if shown == "" {
			shown = file
		}
		return nil, fmt.Sprintf("%s in %s is empty, so there are no milestones to rerun. .minig/state.json is an earlier run record and is not that list.", shown, root), true
	}
	items := milestoneItems(text)
	if len(items) == 0 {
		return nil, fmt.Sprintf("%s in %s has no milestone lines to rerun.", rel, root), true
	}
	if n > 0 && n < len(items) {
		items = items[len(items)-n:]
	}
	if capN := e.cfg.MaxMicroTasks; capN > 0 && len(items) > capN {
		items = items[len(items)-capN:]
	}
	tasks = make([]MicroTask, 0, len(items))
	for i, item := range items {
		tasks = append(tasks, MicroTask{
			ID:       fmt.Sprintf("m%d", i+1),
			Goal:     "Carry out this milestone from " + rel + ": " + clip(item, 400),
			DoneWhen: "that milestone has been carried out in this run",
			Tools:    []string{"read_range", "edit_file", "workspace_terminal"},
		})
	}
	return tasks, "", true
}

func replayRequest(goal string) (file string, n int, ok bool) {
	g := strings.ToLower(goal)
	if !containsAny(g, "rerun", "re-run", "re run", "redo") {
		return "", 0, false
	}
	file = replayFilePattern.FindString(goal)
	if file == "" && strings.Contains(g, "todo") {
		file = "Todo.md"
	}
	if file == "" {
		return "", 0, false
	}
	if m := replayLastPattern.FindStringSubmatch(goal); m != nil {
		n, _ = strconv.Atoi(m[1])
	}
	return file, n, true
}

func milestoneItems(text string) []string {
	var items []string
	for _, line := range strings.Split(text, "\n") {
		raw := strings.TrimSpace(line)
		if raw == "" || strings.HasPrefix(raw, "#") || strings.HasPrefix(raw, "```") {
			continue
		}
		lower := strings.ToLower(raw)
		if strings.HasPrefix(lower, "profile:") || strings.HasPrefix(lower, "continuation:") || strings.HasPrefix(lower, "next:") {
			continue
		}
		item := strings.TrimLeft(raw, "-*+")
		item = strings.TrimSpace(item)
		if len(item) > 3 && item[0] == '[' && item[2] == ']' {
			item = strings.TrimSpace(item[3:])
		}
		if i := numberedItem(item); i != "" {
			item = i
		}
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		items = append(items, item)
	}
	return items
}

func numberedItem(line string) string {
	i := 0
	for i < len(line) && line[i] >= '0' && line[i] <= '9' {
		i++
	}
	if i == 0 || i >= len(line) {
		return ""
	}
	if line[i] != '.' && line[i] != ')' {
		return ""
	}
	return strings.TrimSpace(line[i+1:])
}
