package agent

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// A plan that still has problems after every planning round used to end the
// run. Most of what is left then is about size or neatness, such as one file
// over the limit, and the person can judge that. Such a plan is shown and
// built when they confirm it. A problem that makes the plan unsafe is never
// left to a confirmation; the commands are also checked again before each
// one runs.

// blockingIssue is a problem no confirmation can override: a command that
// reaches outside the project, installs packages outside the plan, holds
// credentials, or a file outside the project.
var blockingIssue = regexp.MustCompile(`(?i)is not allowed|system-wide|installs "[^"]*" by name|may download|not a source file inside the project|credentials|must be a local http URL|uses source|files is empty|has an empty command`)

// confirms is true for a reply made only of words that accept the plan,
// such as "yes", "ok go ahead", or "build it please". Any other word, as in
// "yes but use fewer files", is a change to plan.
func confirms(prompt string) bool {
	words := strings.FieldsFunc(strings.ToLower(prompt), func(r rune) bool {
		return !(r >= 'a' && r <= 'z')
	})
	accepted := false
	for _, w := range words {
		switch w {
		case "y", "yes", "yep", "yeah", "ok", "okay", "sure", "confirm", "confirmed", "approve", "approved", "accept", "accepted", "agree", "agreed", "proceed", "go", "build", "lgtm", "good", "fine", "start":
			accepted = true
		case "ahead", "do", "it", "the", "plan", "please", "thanks", "thank", "you", "looks":
		default:
			return false
		}
	}
	return accepted
}

// confirmable is true when only problems a person may accept are left.
func confirmable(bp *blueprint, issues []string) bool {
	if bp == nil || len(bp.Files) == 0 || bp.Scope != scopeProject {
		return false
	}
	for _, i := range issues {
		if blockingIssue.MatchString(i) {
			return false
		}
	}
	return true
}

// askToConfirm saves the plan as waiting for the person and says what it
// is, what is still wrong, and how to go on.
func (e *Engine) askToConfirm(bp *blueprint, issues []string) string {
	bp.Pending, bp.Approved = true, false
	_ = bp.save(e.cfg.WorkspaceRoot)
	var b strings.Builder
	fmt.Fprintf(&b, "Planning ended after %d round(s) with a plan that still has the problems below. Nothing is written yet. The whole plan is in .minig/%s.\n\n", bp.Rounds, planDocName)
	fmt.Fprintf(&b, "Goal: %s\n\nFiles (%d):\n%s\n", bp.Goal, len(bp.Files), bp.tree())
	for _, c := range bp.Setup {
		fmt.Fprintf(&b, "Setup: %s\n", c.Command)
	}
	if bp.Run.Command != "" {
		fmt.Fprintf(&b, "Run: %s %s\n", bp.Run.Command, bp.Run.URL)
	}
	fmt.Fprintf(&b, "Checks: %d for %d requirement(s)\n\nStill wrong with it:\n- %s\n\n", len(bp.Checks), len(bp.Requirements), strings.Join(issues, "\n- "))
	b.WriteString("Reply \"yes\" to build this plan as it is, or say what to change and it is planned again with your change.")
	return b.String()
}

// pendingBlueprint is the plan saved for a task that waits for the person.
func pendingBlueprint(root, taskID string) (*blueprint, bool) {
	raw, err := os.ReadFile(filepath.Join(root, ".minig", blueprintName))
	if err != nil {
		return nil, false
	}
	var bp blueprint
	if json.Unmarshal(raw, &bp) != nil || taskID == "" || bp.TaskID != taskID || !bp.Pending || bp.Scope != scopeProject {
		return nil, false
	}
	return &bp, true
}

// confirmedPlan approves the waiting plan of the last unfinished task when
// the prompt accepts it, and returns that task.
func (e *Engine) confirmedPlan(h *taskHistory, session, prompt string) *TaskRecord {
	if h == nil || len(prompt) > 200 || !confirms(prompt) {
		return nil
	}
	rec := lastUnfinished(h, session)
	if rec == nil {
		return nil
	}
	bp, ok := pendingBlueprint(e.cfg.WorkspaceRoot, rec.ID)
	if !ok {
		return nil
	}
	bp.Pending, bp.Approved = false, true
	if bp.save(e.cfg.WorkspaceRoot) != nil {
		return nil
	}
	return rec
}
