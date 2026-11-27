package agent

import (
	"regexp"
	"time"

	"context"
	"encoding/json"
	"fmt"
	"github.com/semay-cli/minig-v0/internal/tool/builtin"
	"os"
	"path/filepath"
	"strings"
)

// When a pass ends the way the previous pass ended, running it again repeats
// the failure. diagnose does what a person does at that point: read the
// evidence, name the cause, apply one fix (a command or a file change), and
// only then let the next pass start. Fixes already tried are shown so the
// model tries something different.

const diagnoseSystemPrompt = `A build pass stopped with the same failure as the pass before it, so running the pass again will not help. Find the cause from the evidence and give one fix that removes it.
Return JSON only, one of:
{"cause":"one sentence","fix":{"type":"command","command":"..."}}
{"cause":"one sentence","fix":{"type":"file","path":"src/...","purpose":"exactly what to change in that file"}}
{"cause":"one sentence","fix":null} when the cause is outside the project and nothing in it can fix it.
Rules: commands run with sh in the project root, non-interactive, at most 5 minutes, no dev servers. A command that only re-runs a check (tsc, npm run build, lint) fixes nothing. Do not repeat a fix listed as already tried. Never touch .minig.
` + envFacts

const maxTriedFixes = 8

// failureSignature identifies how a pass ended: the stop reason plus the
// typecheck error count, so a gate that is still shrinking its errors counts
// as progress, not as a repeat.
func failureSignature(root, stopped string) string {
	sig := clip(strings.TrimSpace(stopped), 300)
	if raw, err := os.ReadFile(filepath.Join(root, ".minig", "check.out")); err == nil {
		sig += fmt.Sprintf(" | tsc errors: %d", strings.Count(string(raw), "): error TS"))
	}
	return sig
}

// noteStop records how the pass ended and diagnoses a repeat before the next
// pass runs.
func (r *authorRun) noteStop(ctx context.Context, finished bool, stopped string) {
	if r.plan == nil {
		return
	}
	if finished || stopped == "" {
		r.plan.LastStop, r.plan.Tried = "", nil
		r.save()
		return
	}
	sig := failureSignature(r.root, stopped)
	if sig == r.plan.LastStop && ctx.Err() == nil {
		r.diagnose(ctx, stopped)
	}
	r.plan.LastStop = sig
	r.save()
}

func (r *authorRun) diagnose(ctx context.Context, stopped string) {
	if !r.budgetLeft() {
		// The pass used its budget; the diagnosis gets its own.
		if l, err := r.e.newLedger(); err == nil {
			r.ledger = l
		}
	}
	raw, err := r.modelCall(ctx, "diagnose", "diagnose: "+clip(stopped, 80), diagnoseSystemPrompt, r.failureEvidence(stopped), 512)
	if err != nil {
		return
	}
	obj, ok := extractJSONObject(raw)
	if !ok {
		return
	}
	var v struct {
		Cause string `json:"cause"`
		Fix   *struct {
			Type    string `json:"type"`
			Command string `json:"command"`
			Path    string `json:"path"`
			Purpose string `json:"purpose"`
		} `json:"fix"`
	}
	if json.Unmarshal([]byte(obj), &v) != nil {
		return
	}
	cause := strings.TrimSpace(v.Cause)
	if v.Fix == nil {
		r.e.emit(Event{Kind: EventPlanReady, Message: "diagnosis: " + cause + " (no fix inside the project)", Stats: r.ledger.Stats()})
		r.tried("no fix: " + cause)
		return
	}
	switch strings.ToLower(strings.TrimSpace(v.Fix.Type)) {
	case "command":
		cmd := strings.TrimSpace(v.Fix.Command)
		if cmd == "" || isCheckCommand(cmd) {
			r.tried("rejected (re-runs a check): " + cmd)
			return
		}
		r.e.emit(Event{Kind: EventPlanReady, Message: "diagnosis: " + cause + " → $ " + clip(cmd, 160), Stats: r.ledger.Stats()})
		res, err := r.runCommand(ctx, agentStep{ID: "diagnose_fix", Type: "command", Command: cmd, Purpose: "fix: " + clip(cause, 120)})
		if err != nil {
			return
		}
		r.results = append(r.results, res)
		r.tried(fmt.Sprintf("$ %s → %s", cmd, res.Status))
	case "file":
		p, ok := cleanRelPath(v.Fix.Path)
		if !ok {
			return
		}
		r.e.emit(Event{Kind: EventPlanReady, Message: "diagnosis: " + cause + " → edit " + p, Stats: r.ledger.Stats()})
		step, found := r.plan.stepFor(p)
		if !found {
			step = agentStep{Type: "file", Path: p, Purpose: v.Fix.Purpose}
		}
		step.ID = "diagnose"
		last := &r.plan.Milestones[len(r.plan.Milestones)-1]
		res, err := r.writeFile(ctx, step, last, "Cause: "+cause+"\nChange: "+v.Fix.Purpose)
		if err != nil {
			return
		}
		r.results = append(r.results, res)
		r.tried(fmt.Sprintf("edit %s (%s) → %s", p, clip(v.Fix.Purpose, 100), res.Status))
	}
}

func (r *authorRun) tried(s string) {
	r.plan.Tried = append(r.plan.Tried, clip(s, 240))
	if len(r.plan.Tried) > maxTriedFixes {
		r.plan.Tried = r.plan.Tried[len(r.plan.Tried)-maxTriedFixes:]
	}
}

// failureEvidence gathers what a person would look at: the stop reason, the
// failed steps of this pass with their output, the typecheck head, the
// package scripts, and the fixes already tried.
func (r *authorRun) failureEvidence(stopped string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "The pass stopped with: %s\n(The previous pass stopped the same way.)\n\n", stopped)
	shown := 0
	for i := len(r.results) - 1; i >= 0 && shown < 6; i-- {
		res := r.results[i]
		if res.Status != "failed" && i < len(r.results)-2 {
			continue
		}
		shown++
		cmd := res.Task.ForceCommand
		fmt.Fprintf(&b, "Step: %s [%s]\n", res.Task.Goal, res.Status)
		if cmd != "" {
			fmt.Fprintf(&b, "Command: %s\n", clip(cmd, 300))
		}
		fmt.Fprintf(&b, "Output:\n%s\n\n", tail(res.Output, 1500))
	}
	if raw, err := os.ReadFile(filepath.Join(r.root, ".minig", "check.out")); err == nil && strings.Contains(string(raw), "error TS") {
		lines := strings.Split(string(raw), "\n")
		if len(lines) > 30 {
			lines = lines[:30]
		}
		fmt.Fprintf(&b, "Typecheck (first lines):\n%s\n\n", strings.Join(lines, "\n"))
	}
	if raw, err := os.ReadFile(filepath.Join(r.root, "package.json")); err == nil {
		var pkg struct {
			Scripts map[string]string `json:"scripts"`
		}
		if json.Unmarshal(raw, &pkg) == nil && len(pkg.Scripts) > 0 {
			s, _ := json.Marshal(pkg.Scripts)
			fmt.Fprintf(&b, "package.json scripts: %s\n\n", s)
		}
	}
	if q := keyErrorLine(stopped, r.results); q != "" {
		// Search before guessing: what others found for this exact error.
		sctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		hits, err := builtin.WebSearch(sctx, q, 4)
		cancel()
		if err == nil && len(hits) > 0 {
			fmt.Fprintf(&b, "Web search for %q:\n%s\n\n", builtin.SanitizeQuery(q), strings.Join(hits, "\n"))
		}
	}
	if len(r.plan.Tried) > 0 {
		b.WriteString("Fixes already tried (do not repeat):\n- " + strings.Join(r.plan.Tried, "\n- ") + "\n")
	}
	return b.String()
}

var errorLine = regexp.MustCompile(`(?i)(error|exception|failed|cannot|uncaught)[^\n]{8,}`)

// keyErrorLine picks the error message worth searching: the first error line
// of the failed steps, else of the stop reason.
func keyErrorLine(stopped string, results []TaskResult) string {
	for i := len(results) - 1; i >= 0 && i >= len(results)-6; i-- {
		if results[i].Status != "failed" {
			continue
		}
		if m := errorLine.FindString(results[i].Output); m != "" {
			return clip(m, 160)
		}
	}
	return clip(errorLine.FindString(stopped), 160)
}
