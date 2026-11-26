package agent

import (
	"fmt"
	"strings"
	"time"

	"github.com/semay-cli/minig-v0/internal/checkpoint"
)

const maxCompletedMilestones = 40

// checkpointEnabled is true only for a writable local workspace. Read-only runs
// never create .minig/state.json.
func (e *Engine) checkpointEnabled() bool {
	return e.cfg.AllowWrite && e.cfg.WorkspaceMode == "local" && strings.TrimSpace(e.cfg.WorkspaceRoot) != ""
}

// resumeNote is appended to the working goal when .minig/state.json holds
// unfinished milestones for the same goal.
func (e *Engine) resumeNote(goal string) string {
	if strings.TrimSpace(e.cfg.WorkspaceRoot) == "" || e.cfg.WorkspaceMode == "none" {
		return ""
	}
	st := checkpoint.Load(e.cfg.WorkspaceRoot)
	if st.PromptHash != checkpoint.Hash(goal) || (len(st.Pending) == 0 && len(st.Completed) == 0) {
		return ""
	}
	var buf strings.Builder
	buf.WriteString("\nEarlier run of this same request, already summarized here. Do not open .minig/state.json.")
	if n := len(st.Completed); n > 0 {
		from := n - 5
		if from < 0 {
			from = 0
		}
		var done []string
		for _, m := range st.Completed[from:] {
			done = append(done, clip(m.Goal, 80))
		}
		fmt.Fprintf(&buf, " Done (%d): %s.", n, strings.Join(done, "; "))
	}
	if len(st.Pending) > 0 {
		var todo []string
		for i, m := range st.Pending {
			if i == 3 {
				break
			}
			todo = append(todo, clip(m.Goal, 120))
		}
		fmt.Fprintf(&buf, " Pending: %s.", strings.Join(todo, "; "))
	}
	return buf.String()
}

// saveCheckpoint records completed and pending milestones and the Verifier
// verdict so the next run of the same goal can continue.
func (e *Engine) saveCheckpoint(goal string, results []TaskResult, more bool, v *checkpoint.Verification) {
	if !e.checkpointEnabled() {
		return
	}
	root := e.cfg.WorkspaceRoot
	st := checkpoint.Load(root)
	hash := checkpoint.Hash(goal)
	if st.PromptHash != hash {
		st = checkpoint.State{}
	}
	st.PromptHash = hash
	st.Goal = clip(goal, 2000)
	var pending []checkpoint.Milestone
	for _, res := range results {
		if res.Task.ID == "verify" {
			continue
		}
		m := checkpoint.Milestone{ID: res.Task.ID, Goal: clip(res.Task.Goal, 200), Summary: clip(firstNonEmpty(res.Artifact, res.Output), 200)}
		if len(res.ToolTrace) > 0 {
			m.Tool = res.ToolTrace[len(res.ToolTrace)-1].Tool
		}
		if res.Status == "failed" {
			pending = append(pending, m)
			continue
		}
		st.Completed = append(st.Completed, m)
	}
	if n := len(st.Completed); n > maxCompletedMilestones {
		st.Completed = st.Completed[n-maxCompletedMilestones:]
	}
	if more {
		pending = append(pending, checkpoint.Milestone{ID: "next", Goal: "continue the goal from the last completed milestone"})
	}
	if v != nil {
		v.At = time.Now().UTC().Format(time.RFC3339)
		st.Verification = v
		if !v.Confirmed {
			pending = append(pending, checkpoint.Milestone{ID: "verify", Goal: "make the check pass: " + clip(v.Evidence, 160), Tool: v.Tool})
		}
	}
	st.Pending = pending
	_ = checkpoint.Save(root, st)
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
