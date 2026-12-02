package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// --- 5. findings ---

type signInReport struct {
	Summary  string `json:"summary"`
	Findings []struct {
		Text     string   `json:"text"`
		Evidence textList `json:"evidence"`
	} `json:"findings"`
	Causes []struct {
		Cause      string   `json:"cause"`
		Confidence string   `json:"confidence"`
		Evidence   textList `json:"evidence"`
		Fix        string   `json:"fix"`
	} `json:"causes"`
	NotConfirmed textList `json:"not_confirmed"`
	NextChecks   textList `json:"next_checks"`
}

// writeAdvice is a suggestion to change something through a source that may
// only be read. It is a last check; the prompt already rules it out.
var writeAdvice = regexp.MustCompile(`(?i)\bmutations?\b|\bgit\s+(?:push|revert|commit|reset)\b|\b(?:POST|PUT|PATCH|DELETE)\s+(?:https?:/)?/|\bUPDATE\s+[\w."]+\s+SET\b|\b(?:DELETE\s+FROM|INSERT\s+INTO|DROP\s+TABLE|ALTER\s+TABLE|TRUNCATE)\b|\b(?:create|open|merge|approve|close|revert|delete|edit|update)\s+(?:\w+\s+){0,3}(?:merge request|MR|branch|commit|pipeline|dashboard|alert rule|log (?:line|entr))`)

// evidenceID is E3 for a lookup, or E3.2 for one of its lines.
var evidenceID = regexp.MustCompile(`^E(\d+)(?:\.(\d+))?$`)

// cite finds what an id points to. An id that does not exist is not evidence.
func (q *inquiry) cite(id string) (kind, text string, ok bool) {
	m := evidenceID.FindStringSubmatch(strings.Trim(strings.TrimSpace(id), "[]()"))
	if m == nil {
		return "", "", false
	}
	n, _ := strconv.Atoi(m[1])
	if n < 1 || n > len(q.proofs) {
		return "", "", false
	}
	p := q.proofs[n-1]
	if m[2] == "" {
		return p.kind, p.head, true
	}
	line, _ := strconv.Atoi(m[2])
	if line < 1 || line > len(p.lines) {
		return "", "", false
	}
	return p.kind, p.lines[line-1], true
}

// valid keeps the ids that exist. runtime is true when a runtime result
// line, not just a lookup, is among them; mine when such a line is also known
// to be about the reported account or request.
func (q *inquiry) valid(ids []string) (out []string, runtime, mine bool) {
	for _, id := range ids {
		id = strings.Trim(strings.TrimSpace(id), "[]()")
		kind, _, ok := q.cite(id)
		if !ok || slices.Contains(out, id) {
			continue
		}
		out = append(out, id)
		if kind == kindRuntime && strings.Contains(id, ".") {
			runtime = true
			n, _ := strconv.Atoi(strings.TrimPrefix(strings.SplitN(id, ".", 2)[0], "E"))
			mine = mine || q.proofs[n-1].mine
		}
	}
	return out, runtime, mine
}

func (q *inquiry) report(ctx context.Context) (RunResult, error) {
	if q.reported() && !slices.ContainsFunc(q.proofs, func(p proof) bool { return p.mine && len(p.lines) > 0 }) && slices.ContainsFunc(q.proofs, func(p proof) bool { return p.kind == kindRuntime }) {
		q.gaps = append(q.gaps, "No log or trace line was found for the reported account or request. Failures in the evidence may be other people's.")
	}
	if len(q.proofs) == 0 {
		return q.result("incomplete", "Nothing could be checked, so there is no evidence about this login problem.\n\n"+q.gapText()), nil
	}
	evidence := schemaList(schemaText(12), 0, 6)
	texts := schemaList(schemaText(300), 0, 6)
	format := schemaFormat("findings", orderedObject([]string{"summary", "findings", "causes", "not_confirmed", "next_checks"}, schemaMap{
		"summary": schemaText(700),
		"findings": schemaList(orderedObject([]string{"text", "evidence"}, schemaMap{
			"text": schemaText(400), "evidence": evidence,
		}), 0, 8),
		"causes": schemaList(orderedObject([]string{"cause", "confidence", "evidence", "fix"}, schemaMap{
			"cause": schemaText(400), "confidence": schemaEnum("confirmed", "likely", "possible"), "evidence": evidence, "fix": schemaText(300),
		}), 0, 3),
		"not_confirmed": texts,
		"next_checks":   texts,
	}))
	user := q.reportText() + "\n\nEvidence:\n" + q.evidenceText()
	if len(q.gaps) > 0 {
		user += "\n\nNot read:\n- " + strings.Join(q.gaps, "\n- ")
	}
	var r signInReport
	parsed := false
	raw, err := q.e.planCall(ctx, q.ledger, findingsSystemPrompt, user, format, 0, 3072)
	if ctx.Err() != nil {
		return RunResult{}, ctx.Err()
	}
	if err == nil {
		if obj, ok := extractJSONObject(raw); ok {
			parsed = json.Unmarshal([]byte(obj), &r) == nil && strings.TrimSpace(r.Summary) != ""
		}
	}
	if !parsed {
		return q.result("incomplete", "The evidence was collected, but the model did not produce usable findings. No cause is claimed.\n\n"+q.gapText()+q.checksText()), nil
	}
	return q.result(q.status(), q.findings(r)), nil
}

// status is incomplete when something could not be read.
func (q *inquiry) status() string {
	if len(q.gaps) > 0 {
		return "incomplete"
	}
	return "completed"
}

// findings writes the answer. Everything in it is masked, and a claim is
// only as strong as the lines it cites.
func (q *inquiry) findings(r signInReport) string {
	var b strings.Builder
	var unproven, next []string
	// The model can repeat a point, or one that "Not checked" already
	// lists. Each is written once.
	said := map[string]bool{}
	for _, g := range q.gaps {
		said[sameText(g)] = true
	}
	fresh := func(text string) bool {
		key := sameText(text)
		for earlier := range said {
			if similar(key, earlier) {
				return false
			}
		}
		said[key] = true
		return true
	}
	// seen also covers model text that repeats a write suggestion.
	dropped := false
	keep := func(text string, most int) string {
		if text = strings.TrimSpace(text); writeAdvice.MatchString(text) {
			dropped = true
			return ""
		}
		return show(text, most)
	}
	quoted := map[string]bool{}
	quote := func(ids []string) {
		for _, id := range ids {
			if quoted[id] {
				fmt.Fprintf(&b, "  - %s (shown above)\n", id)
				continue
			}
			quoted[id] = true
			_, text, _ := q.cite(id)
			fmt.Fprintf(&b, "  - %s: `%s`\n", id, strings.ReplaceAll(show(text, 400), "`", "'"))
		}
	}

	b.WriteString("## What is happening\n\n" + show(r.Summary, 900) + "\n\n")
	b.WriteString("## Evidence\n\n")
	written := 0
	for _, f := range r.Findings {
		text := show(f.Text, 500)
		ids, _, _ := q.valid(f.Evidence)
		if text == "" {
			continue
		}
		if len(ids) == 0 {
			if fresh(text) {
				unproven = append(unproven, text)
			}
			continue
		}
		b.WriteString("- " + text + "\n")
		quote(ids)
		written++
	}
	if written == 0 {
		b.WriteString("No finding is backed by a result line.\n")
	}

	b.WriteString("\n## Most likely causes\n\n")
	written = 0
	for _, c := range r.Causes {
		text := show(c.Cause, 500)
		ids, shown, mine := q.valid(c.Evidence)
		if text == "" {
			continue
		}
		confidence := c.Confidence
		switch {
		case len(ids) == 0:
			confidence = "possible, without evidence"
		case confidence == "confirmed" && !shown:
			// Stored state and code show what could happen, not what did.
			confidence = "likely; no log, trace, or metric line confirms it"
		case confidence == "confirmed" && q.reported() && !mine:
			// Someone else's failure can look the same and still differ.
			confidence = "likely; the cited lines are not shown to be about this account or request"
		case confidence != "confirmed" && confidence != "likely":
			confidence = "possible"
		}
		written++
		fmt.Fprintf(&b, "%d. **%s** (%s)\n", written, text, confidence)
		quote(ids)
		if fix := keep(c.Fix, 400); fix != "" {
			b.WriteString("  - Direction: " + fix + "\n")
		}
	}
	if written == 0 {
		b.WriteString("The evidence does not point to a cause.\n")
	}

	for _, text := range r.NotConfirmed {
		if text = show(text, 400); text != "" && fresh(text) {
			unproven = append(unproven, text)
		}
	}
	if len(unproven) > 0 {
		b.WriteString("\n## Not confirmed\n\n- " + strings.Join(unproven, "\n- ") + "\n")
	}
	for _, text := range r.NextChecks {
		if text = keep(text, 400); text != "" && fresh(text) {
			next = append(next, text)
		}
	}
	if len(next) > 0 {
		b.WriteString("\n## Next checks\n\n- " + strings.Join(next, "\n- ") + "\n")
	}
	if dropped {
		b.WriteString("\nA suggestion to change data was left out: these sources are only read.\n")
	}
	b.WriteString("\n" + q.gapText() + q.checksText())
	return b.String()
}

// sameText reduces a text to its words, so that a repeat in other words is
// found too: each word of four letters or more, without case or punctuation,
// in a fixed order.
func sameText(text string) string {
	var words []string
	for _, w := range wordPattern.FindAllString(strings.ToLower(text), -1) {
		if len(w) >= 4 && !slices.Contains(words, w) && w != "because" && w != "could" {
			words = append(words, w)
		}
	}
	slices.Sort(words)
	return strings.Join(words, " ")
}

// similar is true when most of the words of the shorter text are in the
// other one.
func similar(a, b string) bool {
	x, y := strings.Fields(a), strings.Fields(b)
	if len(x) > len(y) {
		x, y = y, x
	}
	if len(x) == 0 {
		return len(y) == 0
	}
	shared := 0
	for _, w := range x {
		if slices.Contains(y, w) {
			shared++
		}
	}
	return shared*10 >= len(x)*7
}

func (q *inquiry) gapText() string {
	if len(q.gaps) == 0 {
		return ""
	}
	var out []string
	for _, g := range q.gaps {
		out = append(out, show(g, 500))
	}
	return "## Not checked\n\n- " + strings.Join(out, "\n- ") + "\n\n"
}

// checksText lists every lookup, also the ones no finding uses.
func (q *inquiry) checksText() string {
	var b strings.Builder
	b.WriteString("## What was checked\n\nTime window: " + q.windowText() + "\n\n")
	for _, p := range q.proofs {
		fmt.Fprintf(&b, "- %s (%s): `%s`\n", p.id, p.tool, strings.ReplaceAll(show(p.head, 400), "`", "'"))
	}
	b.WriteString("\nEvery source was only read. Known secrets and personal data are masked by pattern, so check before sharing this.\n")
	return b.String()
}

// result records each lookup as a step. Result lines stay out of the trace,
// so they are not saved with it.
func (q *inquiry) result(status, answer string) RunResult {
	res := RunResult{Status: status, Answer: strings.TrimSpace(answer), Stats: q.ledger.Stats(), Planned: len(q.proofs)}
	for _, p := range q.proofs {
		head, found := show(p.head, 240), fmt.Sprintf("%d line(s)", len(p.lines))
		res.Tasks = append(res.Tasks, TaskResult{
			Task:      MicroTask{ID: p.id, Goal: head, Tools: []string{p.tool}},
			Status:    "ok",
			Output:    found,
			ToolCalls: 1,
			ToolTrace: []ToolTraceItem{{TaskID: p.id, Tool: p.tool, Args: head, Output: found}},
		})
	}
	return res
}
