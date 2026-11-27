package agent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/semay-cli/minig-v0/internal/budget"
	"github.com/semay-cli/minig-v0/internal/checkpoint"
)

// errWorkspaceBusy means another process holds the build lock; retrying in
// a loop would only wait on it, so the pass loop returns instead.
var errWorkspaceBusy = errors.New("workspace busy")

var (
	continueWords = regexp.MustCompile(`(?i)\b(continue|resume|re-?run|again|keep going|auto-?fix|fix (?:the )?errors|carry on|pick up|finish|left off|where (?:we|you) (?:stopped|were)|todo(?:\.md)?|plan\.json|mi\w*ton\w*|m\d+)\b`)
	// "milestone 17", "milestones 3-5", "m17", "m3 to m5"; the stem tolerates typos.
	focusRange = regexp.MustCompile(`(?i)\b(?:mi\w*ton\w*\s*#?|m)(\d+)(?:\s*(?:-|to|through|\.\.)\s*(?:m|mi\w*ton\w*\s*)?(\d+))?\b`)
	// "the last 3 milestones"
	focusLastN = regexp.MustCompile(`(?i)\blast\s+(\d+)\s+mi\w*ton\w*`)
	focusLast  = regexp.MustCompile(`(?i)\b(?:the\s+)?last\s+mi\w*ton\w*\b`)
	// "mile stone", "mile-stone"
	splitMilestone = regexp.MustCompile(`(?i)\bmile[\s-]+stone`)
	absPath        = regexp.MustCompile(`(?:^|[\s"'(=])(/[^\s"'()<>|;]+)`)
)

// continuation turns a short request such as "rerun milestone 17" or
// "continue from TODO.md" into the stored build goal of the plan in the
// workspace, plus the milestones it names. The model's plan, not the wording
// of the follow-up prompt, decides what the build is.
func (e *Engine) continuation(ctx context.Context, ledger *budget.Ledger, prompt string) (string, []string, bool) {
	if !e.checkpointEnabled() {
		return "", nil, false
	}
	if isBuildGoal(prompt) && firstURL(prompt) != "" {
		return "", nil, false // a full build request stands on its own
	}
	if len(prompt) > 1500 {
		return "", nil, false
	}
	plan, ok := loadAgentPlan(e.cfg.WorkspaceRoot)
	if !ok {
		return "", nil, false
	}
	goal := storedGoal(e.cfg.WorkspaceRoot, plan)
	if goal == "" {
		return "", nil, false
	}
	text := splitMilestone.ReplaceAllString(prompt, "milestone")
	if continueWords.MatchString(text) {
		return goal, parseFocus(text, plan.Milestones), true
	}
	// No clear wording: the model reads the request against the plan's state.
	if ledger == nil {
		return "", nil, false
	}
	focus, ok := e.routeToPlan(ctx, ledger, prompt, plan)
	if !ok {
		return "", nil, false
	}
	return goal, focus, true
}

// storedGoal is the request the plan was made for. Older plans kept only its
// hash, so the checkpoint's goal is used when the hashes agree.
func storedGoal(root string, plan *agentPlan) string {
	if strings.TrimSpace(plan.Goal) != "" {
		return plan.Goal
	}
	if st := checkpoint.Load(root); st.Goal != "" && checkpoint.Hash(st.Goal) == plan.GoalHash {
		return st.Goal
	}
	return ""
}

// parseFocus lists the milestone IDs a request names. Empty means the whole
// plan.
func parseFocus(prompt string, ms []milestone) []string {
	prompt = splitMilestone.ReplaceAllString(prompt, "milestone")
	n := len(ms)
	picked := map[int]bool{}
	add := func(i int) {
		if i >= 1 && i <= n {
			picked[i] = true
		}
	}
	if m := focusLastN.FindStringSubmatch(prompt); m != nil {
		k, _ := strconv.Atoi(m[1])
		if k >= n {
			return nil
		}
		for i := n - k + 1; i <= n; i++ {
			add(i)
		}
	} else {
		for _, m := range focusRange.FindAllStringSubmatch(prompt, -1) {
			a, _ := strconv.Atoi(m[1])
			b := a
			if m[2] != "" {
				b, _ = strconv.Atoi(m[2])
			}
			if b < a {
				a, b = b, a
			}
			for i := a; i <= b; i++ {
				add(i)
			}
		}
		if len(picked) == 0 && focusLast.MatchString(prompt) {
			add(n)
		}
	}
	if len(picked) == 0 || len(picked) == n {
		return nil
	}
	ids := make([]int, 0, len(picked))
	for i := range picked {
		ids = append(ids, i)
	}
	sort.Ints(ids)
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = ms[id-1].ID
	}
	return out
}

// runAuthorUntilDone repeats author passes, each with a fresh budget, until
// the requested work is finished or the caller cancels. A client stops it with
// session/cancel (ACP) or Ctrl-C (CLI); MaxAuthorPasses > 0 caps it.
func (e *Engine) runAuthorUntilDone(ctx context.Context, goal string, focus []string) (RunResult, error) {
	var last RunResult
	failures := 0
	for pass := 1; ; pass++ {
		if err := ctx.Err(); err != nil {
			return last, err
		}
		ledger, err := e.newLedger()
		if err != nil {
			return RunResult{}, err
		}
		if pass > 1 {
			e.emit(Event{Kind: EventPlanReady, Message: fmt.Sprintf("pass %d: continuing the plan (cancel to stop)", pass), Stats: ledger.Stats()})
		}
		res, err := e.runAuthor(ctx, ledger, goal, focus)
		res.Stats = ledger.Stats()
		switch {
		case err != nil && (errors.Is(err, context.Canceled) || ctx.Err() != nil):
			return res, err
		case errors.Is(err, errWorkspaceBusy):
			return RunResult{Status: "incomplete", Answer: err.Error(), Stats: res.Stats}, nil
		case err != nil:
			// The model server restarting or timing out is not the end of the
			// build; wait and pick the plan up again.
			failures++
			wait := time.Duration(min(failures, 6)) * 10 * time.Second
			e.emit(Event{Kind: EventError, Message: fmt.Sprintf("pass %d failed: %v; retrying in %s", pass, err, wait)})
			select {
			case <-ctx.Done():
				return last, ctx.Err()
			case <-time.After(wait):
			}
			continue
		}
		failures = 0
		last = res
		if res.Status == "completed" {
			return res, nil
		}
		if e.cfg.MaxAuthorPasses > 0 && pass >= e.cfg.MaxAuthorPasses {
			return res, nil
		}
		e.emit(Event{Kind: EventPlanReady, Message: fmt.Sprintf("pass %d ended: %s", pass, clip(firstLine(res.Answer), 200)), Stats: res.Stats})
	}
}

func (e *Engine) newLedger() (*budget.Ledger, error) {
	return budget.NewLedger(budget.Limits{
		MaxTotalTokens:       e.cfg.TotalRunTokens,
		MaxTaskContextTokens: e.cfg.TaskContextTokens,
		MaxMicroTasks:        e.cfg.MaxMicroTasks,
		MaxStepsPerTask:      e.cfg.MaxStepsPerTask,
	})
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// ResolveWorkspace picks the project folder for a request from the folder the
// client is in: a directory named in the prompt wins; otherwise a follow-up
// request goes to the nearest folder holding a minig plan (the client folder,
// a parent, or a subfolder). A new build stays in the client folder.
func ResolveWorkspace(cwd, prompt string) string {
	cwd = strings.TrimSpace(cwd)
	if abs, err := filepath.Abs(cwd); err == nil {
		cwd = abs
	}
	for _, m := range absPath.FindAllStringSubmatch(prompt, -1) {
		p := strings.TrimRight(m[1], ".,:;)")
		info, err := os.Stat(p)
		if err != nil {
			continue
		}
		if !info.IsDir() {
			p = filepath.Dir(p)
		}
		if root := planRootAbove(p, 6); root != "" {
			return root
		}
		return p
	}
	if hasPlan(cwd) || (isBuildGoal(prompt) && firstURL(prompt) != "") {
		return cwd
	}
	if root := planRootAbove(cwd, 4); root != "" {
		return root
	}
	found := plansBelow(cwd, 3)
	switch len(found) {
	case 0:
		return cwd
	case 1:
		return found[0]
	}
	lower := strings.ToLower(prompt)
	for _, dir := range found {
		if strings.Contains(lower, strings.ToLower(filepath.Base(dir))) {
			return dir
		}
	}
	sort.Slice(found, func(i, j int) bool { return planTime(found[i]).After(planTime(found[j])) })
	return found[0]
}

func hasPlan(dir string) bool {
	info, err := os.Stat(agentPlanPath(dir))
	return err == nil && !info.IsDir()
}

func planTime(dir string) time.Time {
	info, err := os.Stat(agentPlanPath(dir))
	if err != nil {
		return time.Time{}
	}
	return info.ModTime()
}

func planRootAbove(dir string, levels int) string {
	home, _ := os.UserHomeDir()
	for i := 0; i <= levels; i++ {
		if hasPlan(dir) {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir || dir == home {
			return ""
		}
		dir = parent
	}
	return ""
}

func plansBelow(root string, depth int) []string {
	var out []string
	base := strings.Count(root, string(filepath.Separator))
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return nil
		}
		if p != root {
			name := d.Name()
			if strings.HasPrefix(name, ".") || name == "node_modules" || name == "vendor" || name == "dist" {
				return filepath.SkipDir
			}
			if strings.Count(p, string(filepath.Separator))-base > depth {
				return filepath.SkipDir
			}
		}
		if p != root && hasPlan(p) {
			out = append(out, p)
			return filepath.SkipDir
		}
		return nil
	})
	return out
}
