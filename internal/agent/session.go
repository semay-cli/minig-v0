package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/semay-cli/minig-v0/internal/budget"
	"github.com/semay-cli/minig-v0/internal/textutil"
)

// Stage 0: session continuity. Every run is recorded in .minig/history.json
// as a task with its micro-tasks, changed files, decisions and open issues,
// updated after each step so a cancelled run can be resumed. A new prompt is
// then one of:
//   - continue ("continue", "keep going", "next"): resume the unfinished task
//     from its first micro-task that is not done;
//   - a related follow-up: a new task that starts from a COMPACT_CONTEXT of
//     the earlier tasks it builds on;
//   - an unrelated task: a fresh start with none of that history.

const (
	historyName       = "history.json"
	compactName       = "compact_context.md"
	maxHistoryTasks   = 40
	maxCompactBytes   = 2400
	maxRelatedTasks   = 3
	recentTaskWindow  = 6
	maxStepRecordText = 1500
)

// StepRecord is one micro-task of a recorded task.
type StepRecord struct {
	ID       string   `json:"id"`
	Goal     string   `json:"goal"`
	DoneWhen string   `json:"done_when,omitempty"`
	Tools    []string `json:"tools,omitempty"`
	// Status is done, failed, or pending (planned but not run).
	Status string `json:"status"`
	Result string `json:"result,omitempty"`
}

// TaskRecord is one user task in the session history.
type TaskRecord struct {
	ID      string       `json:"id"`
	Session string       `json:"session,omitempty"`
	Started string       `json:"started"`
	Updated string       `json:"updated"`
	Request string       `json:"request"`
	Fixed   *FixedPrompt `json:"fixed,omitempty"`
	// Brief is the working goal the steps ran under, so a resumed task runs
	// under the same one.
	Brief string `json:"brief,omitempty"`
	// Status is active (running or interrupted), done, incomplete, paused
	// (replaced by a newer task before it finished), or failed.
	Status    string       `json:"status"`
	Steps     []StepRecord `json:"steps,omitempty"`
	Files     []string     `json:"files,omitempty"`
	Decisions []string     `json:"decisions,omitempty"`
	Open      []string     `json:"open,omitempty"`
	Answer    string       `json:"answer,omitempty"`
	Related   []string     `json:"related,omitempty"`
}

type taskHistory struct {
	root      string
	Active    string       `json:"active,omitempty"`
	Compact   string       `json:"compact,omitempty"`
	CompactAt string       `json:"compact_at,omitempty"`
	Tasks     []TaskRecord `json:"tasks"`
}

func now() string { return time.Now().UTC().Format(time.RFC3339) }

// history loads the workspace history, or nil when run state is not kept
// (no workspace, or writes disabled).
func (e *Engine) history() *taskHistory {
	if !e.checkpointEnabled() {
		return nil
	}
	return loadHistory(e.cfg.WorkspaceRoot)
}

func loadHistory(root string) *taskHistory {
	h := &taskHistory{root: root}
	if raw, err := os.ReadFile(filepath.Join(root, ".minig", historyName)); err == nil {
		_ = json.Unmarshal(raw, h)
		h.root = root
	}
	return h
}

func (h *taskHistory) save() {
	if h == nil || h.root == "" {
		return
	}
	if len(h.Tasks) > maxHistoryTasks {
		h.Tasks = h.Tasks[len(h.Tasks)-maxHistoryTasks:]
	}
	raw, err := json.MarshalIndent(h, "", "  ")
	if err != nil {
		return
	}
	dir := filepath.Join(h.root, ".minig")
	if os.MkdirAll(dir, 0o755) != nil {
		return
	}
	tmp := filepath.Join(dir, historyName+".tmp")
	if os.WriteFile(tmp, raw, 0o644) == nil {
		_ = os.Rename(tmp, filepath.Join(dir, historyName))
	}
}

func (h *taskHistory) find(id string) *TaskRecord {
	for i := range h.Tasks {
		if h.Tasks[i].ID == id {
			return &h.Tasks[i]
		}
	}
	return nil
}

// archiveActive closes the task a new prompt replaces: an interrupted task
// becomes paused so it can still be resumed by name.
func (h *taskHistory) archiveActive() {
	if h.Active == "" {
		return
	}
	if rec := h.find(h.Active); rec != nil && rec.Status == "active" {
		rec.Status = "paused"
		rec.Updated = now()
	}
	h.Active = ""
}

// begin records a new active task.
func (h *taskHistory) begin(session, request string, related []string) *TaskRecord {
	h.archiveActive()
	rec := TaskRecord{
		ID:      fmt.Sprintf("task-%d", time.Now().UnixNano()),
		Session: session,
		Started: now(),
		Updated: now(),
		Request: clip(request, 2000),
		Status:  "active",
		Related: related,
	}
	h.Tasks = append(h.Tasks, rec)
	h.Active = rec.ID
	h.save()
	return &h.Tasks[len(h.Tasks)-1]
}

// pending lists the steps of a task that have not run yet.
func (r *TaskRecord) pending() []StepRecord {
	var out []StepRecord
	for _, s := range r.Steps {
		if s.Status == "pending" {
			out = append(out, s)
		}
	}
	return out
}

func (r *TaskRecord) unfinished() bool {
	return r.Status != "done" && r.Status != "failed" && (len(r.pending()) > 0 || len(r.Open) > 0 || r.Status == "active" || r.Status == "paused")
}

// goalLine is the shortest faithful description of a task.
func (r *TaskRecord) goalLine() string {
	if r.Fixed != nil && r.Fixed.Goal != "" {
		return r.Fixed.Goal
	}
	return firstLine(r.Request)
}

// --- recording ---

// taskTracker keeps the active task's record in step with the run.
type taskTracker struct {
	h   *taskHistory
	rec *TaskRecord
}

func (t *taskTracker) ok() bool { return t != nil && t.h != nil && t.rec != nil }

// sync rewrites the step list from the results so far and the steps still
// planned, and saves. Called after every step, so a cancelled run leaves an
// accurate record.
func (t *taskTracker) sync(brief string, fixed *FixedPrompt, tasks []MicroTask, next int, results []TaskResult) {
	if !t.ok() {
		return
	}
	rec := t.rec
	rec.Brief = textutil.TruncateBytes(brief, 6000)
	if fixed != nil {
		rec.Fixed = fixed
	}
	steps := make([]StepRecord, 0, len(results)+len(tasks))
	for _, r := range results {
		st := "done"
		if r.Status == "failed" {
			st = "failed"
		}
		steps = append(steps, StepRecord{ID: r.Task.ID, Goal: clip(r.Task.Goal, 400), DoneWhen: clip(r.Task.DoneWhen, 240), Tools: r.Task.Tools, Status: st, Result: clip(evidenceOf(r), maxStepRecordText)})
	}
	for i := next; i < len(tasks); i++ {
		task := tasks[i]
		steps = append(steps, StepRecord{ID: task.ID, Goal: clip(task.Goal, 400), DoneWhen: clip(task.DoneWhen, 240), Tools: task.Tools, Status: "pending"})
	}
	rec.Steps = steps
	rec.Files = mergeFiles(rec.Files, changedPaths(results))
	rec.Updated = now()
	t.h.save()
}

// finish records how the task ended.
func (t *taskTracker) finish(status, answer, gap string, fixed *FixedPrompt) {
	if !t.ok() {
		return
	}
	rec := t.rec
	switch status {
	case "completed":
		rec.Status = "done"
	case "failed":
		rec.Status = "failed"
	default:
		rec.Status = "incomplete"
	}
	rec.Answer = clip(answer, 800)
	rec.Open = nil
	if gap != "" {
		rec.Open = append(rec.Open, clip(gap, 300))
	}
	// One line per distinct failure: retries and fix attempts of the same
	// step say the same thing again.
	seen := map[string]bool{}
	for i := len(rec.Steps) - 1; i >= 0 && len(rec.Open) < 4; i-- {
		st := rec.Steps[i]
		if st.Status != "failed" {
			continue
		}
		key := strings.ToLower(clip(st.Goal, 60))
		if seen[key] || fixStepID.MatchString(st.ID) {
			continue
		}
		seen[key] = true
		rec.Open = append(rec.Open, clip("step failed: "+clip(st.Goal, 120)+" — "+firstLine(st.Result), 240))
	}
	if fixed != nil {
		rec.Decisions = nil
		for _, m := range fixed.Missing {
			rec.Decisions = append(rec.Decisions, "assumed: "+m)
		}
		for _, c := range fixed.Constraints {
			rec.Decisions = append(rec.Decisions, "constraint: "+c)
		}
	}
	rec.Updated = now()
	t.h.save()
}

func mergeFiles(a, b []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, p := range append(append([]string{}, a...), b...) {
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	return out
}

// --- routing ---

type sessionRoute struct {
	kind    string // continue | related | new
	resume  *TaskRecord
	related []*TaskRecord
	compact string
	// moveOn leaves the plan's failed steps out instead of trying them
	// again: the person said to move on or skip.
	moveOn bool
}

// moveOnPrompt asks to leave a failed step and go on with the rest of the
// plan, in a person's words: "move on", "skip it", "the next step without
// psql". It only counts while an approved plan is unfinished.
var moveOnPrompt = regexp.MustCompile(`(?i)\b(?:move on|moving on|skip(?:ping|ped)?|next (?:step|stage|one|part|task|file|command)s?|other (?:task|step|stage|part)s?|go on|leave (?:it|that|those|them|out)|ignore (?:it|that|those|them|the)|without (?:it|that|those|them|the))\b`)

// resumeWords asks to carry on anywhere in a short message, such as "meant
// continue with the plan", not only at its start.
var resumeWords = regexp.MustCompile(`(?i)\b(?:continue|resume|keep going|carry on|proceed)\b`)

// continuePrompt is a request to carry on with the current task, not a new one.
var continuePrompt = regexp.MustCompile(`(?i)^\s*(?:please\s+)?(?:continue|keep going|next|go on|go ahead|resume|carry on|proceed)\b`)

// refersBack is wording that leans on earlier work.
var refersBack = regexp.MustCompile(`(?i)\b(it|that|this|those|these|same|again|also|too|previous(?:ly)?|earlier|last|above|before|instead|now|then|the fix|the change|you (?:just|did|made|changed|wrote|added|fixed|created))\b`)

const relateSystemPrompt = `You decide whether a new request builds on earlier tasks in the same project session.
Related means the new request continues, changes, fixes, tests, explains, or extends the result of an earlier task. A correction, an answer to a question, or an extra detail about an unfinished task also continues it, even without repeating its words: "there is no git here", "start from scratch", or "use port 8000". When the newest task is unfinished and the new request does not ask for a different job, it continues that task. Sharing a topic word is not enough. A different job in the same project is unrelated.
Return JSON only: {"related":["task ids it builds on"]}, or {"related":[]} when it is a new, unrelated task.`

// routeSession classifies a prompt against the history (stage 0).
func (e *Engine) routeSession(ctx context.Context, ledger *budget.Ledger, h *taskHistory, prompt string) sessionRoute {
	if h == nil || len(h.Tasks) == 0 {
		return sessionRoute{kind: "new"}
	}
	session, _ := ctx.Value(sessionKey{}).(string)
	if continuePrompt.MatchString(prompt) && len(prompt) <= 240 {
		if rec := lastUnfinished(h, session); rec != nil {
			return sessionRoute{kind: "continue", resume: rec, compact: compactContext([]*TaskRecord{rec}, ""), moveOn: moveOnPrompt.MatchString(prompt)}
		}
		// Nothing left to resume: the last task is the context to build on.
		last := &h.Tasks[len(h.Tasks)-1]
		return sessionRoute{kind: "related", related: []*TaskRecord{last}, compact: e.relatedCompact(h, []*TaskRecord{last})}
	}
	if len(prompt) <= 240 && (moveOnPrompt.MatchString(prompt) || resumeWords.MatchString(prompt)) {
		// A short message about going on, while an approved plan is not
		// built to the end, is about that plan, not a new task.
		if rec := lastUnfinished(h, session); rec != nil {
			if plan, ok := loadBlueprint(e.cfg.WorkspaceRoot, rec.ID); ok && plan.Approved {
				return sessionRoute{kind: "continue", resume: rec, compact: compactContext([]*TaskRecord{rec}, ""), moveOn: moveOnPrompt.MatchString(prompt)}
			}
		}
	}
	recent := recentTasks(h, recentTaskWindow)
	if rel := fileOverlap(prompt, recent); len(rel) > 0 {
		return sessionRoute{kind: "related", related: rel, compact: e.relatedCompact(h, rel)}
	}
	// A message after an unfinished task is often a correction of it that
	// shares no words with it, so the model is asked then too.
	if !refersBack.MatchString(prompt) && !wordOverlap(prompt, recent) && lastUnfinished(h, session) == nil {
		return sessionRoute{kind: "new"}
	}
	if rec := lastUnfinished(h, session); rec != nil && len(rec.Steps) == 0 && len(rec.Files) == 0 && e.addsTo(ctx, ledger, rec, prompt) {
		return sessionRoute{kind: "related", related: []*TaskRecord{rec}, compact: e.relatedCompact(h, []*TaskRecord{rec})}
	}
	rel := e.relatedTasks(ctx, ledger, prompt, recent)
	if len(rel) == 0 {
		return sessionRoute{kind: "new"}
	}
	return sessionRoute{kind: "related", related: rel, compact: e.relatedCompact(h, rel)}
}

const addsToSystemPrompt = `A request was not carried out yet: nothing was built or changed. Then the user sent a new message. Decide what the new message is. Return JSON only: {"message":"adds_to_it|new_job"}
- adds_to_it: it corrects, answers, or adds a detail to that request, such as which tools to use, that there is no git, to start from scratch, or a port. It need not repeat the request's words.
- new_job: it asks for something else, which could be done without that request.`

// addsTo asks whether a message adds to an unfinished request. The general
// relation question compares short summaries; a local model called the
// correction "there is no git involved here" unrelated every time.
func (e *Engine) addsTo(ctx context.Context, ledger *budget.Ledger, rec *TaskRecord, prompt string) bool {
	user := "Request not carried out yet:\n" + clip(rec.Request, 2500) + "\n\nNew message:\n" + clip(prompt, 1200)
	format := schemaFormat("message", orderedObject([]string{"message"}, schemaMap{"message": schemaEnum("adds_to_it", "new_job")}))
	raw, err := e.planCall(ctx, ledger, addsToSystemPrompt, user, format, 0, 128)
	if err != nil {
		return false
	}
	var v struct {
		Message string `json:"message"`
	}
	obj, ok := extractJSONObject(raw)
	return ok && json.Unmarshal([]byte(obj), &v) == nil && v.Message == "adds_to_it"
}

// clarified is the unfinished task a follow-up adds to, when that task never
// ran a step or changed a file: its planning stopped, so the follow-up only
// adds to its request, such as a correction after a rejected plan.
func (r sessionRoute) clarified() *TaskRecord {
	if r.kind != "related" {
		return nil
	}
	for _, rec := range r.related {
		if rec.unfinished() && len(rec.Steps) == 0 && len(rec.Files) == 0 && strings.TrimSpace(rec.Request) != "" {
			return rec
		}
	}
	return nil
}

// sessionKey carries the client session (an IDE thread) for the history.
type sessionKey struct{}

func withSession(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, sessionKey{}, id)
}

func lastUnfinished(h *taskHistory, session string) *TaskRecord {
	var fallback *TaskRecord
	for i := len(h.Tasks) - 1; i >= 0 && i >= len(h.Tasks)-recentTaskWindow; i-- {
		rec := &h.Tasks[i]
		if !rec.unfinished() {
			continue
		}
		if session == "" || rec.Session == session {
			return rec
		}
		if fallback == nil {
			fallback = rec
		}
	}
	return fallback
}

func recentTasks(h *taskHistory, n int) []*TaskRecord {
	var out []*TaskRecord
	for i := len(h.Tasks) - 1; i >= 0 && len(out) < n; i-- {
		out = append(out, &h.Tasks[i])
	}
	return out
}

// fileOverlap finds tasks that changed a file the prompt names.
func fileOverlap(prompt string, recent []*TaskRecord) []*TaskRecord {
	low := strings.ToLower(prompt)
	var out []*TaskRecord
	for _, rec := range recent {
		for _, f := range rec.Files {
			base := strings.ToLower(filepath.Base(f))
			if len(base) >= 4 && strings.Contains(base, ".") && strings.Contains(low, base) {
				out = append(out, rec)
				break
			}
		}
		if len(out) == maxRelatedTasks {
			break
		}
	}
	return out
}

// wordOverlap is true when the prompt shares at least two distinctive words
// with a recent task; only then is the model asked.
func wordOverlap(prompt string, recent []*TaskRecord) bool {
	words := keywordSet(prompt)
	for _, rec := range recent {
		n := 0
		for w := range keywordSet(rec.Request + " " + rec.goalLine()) {
			if words[w] {
				n++
			}
		}
		if n >= 2 {
			return true
		}
	}
	return false
}

func keywordSet(s string) map[string]bool {
	out := map[string]bool{}
	for _, w := range searchTerms(s, 20) {
		out[strings.ToLower(w)] = true
	}
	return out
}

// relatedTasks asks the model which recent tasks the prompt builds on.
func (e *Engine) relatedTasks(ctx context.Context, ledger *budget.Ledger, prompt string, recent []*TaskRecord) []*TaskRecord {
	var b strings.Builder
	fmt.Fprintf(&b, "New request: %s\n\nEarlier tasks (newest first):\n", clip(prompt, 1200))
	for _, rec := range recent {
		fmt.Fprintf(&b, "%s [%s] %s", rec.ID, rec.Status, clip(rec.goalLine(), 200))
		if len(rec.Files) > 0 {
			fmt.Fprintf(&b, " | files: %s", strings.Join(firstN(rec.Files, 6), ", "))
		}
		if rec.Answer != "" {
			fmt.Fprintf(&b, " | result: %s", clip(rec.Answer, 160))
		}
		if rec.unfinished() {
			b.WriteString(" | UNFINISHED")
			if len(rec.Open) > 0 {
				b.WriteString(", still needs: " + clip(strings.Join(rec.Open, "; "), 160))
			}
		}
		b.WriteString("\n")
	}
	obj, ok := e.smallJSON(ctx, ledger, relateSystemPrompt, b.String(), 120)
	if !ok {
		return nil
	}
	var v struct {
		Related []string `json:"related"`
	}
	if json.Unmarshal([]byte(obj), &v) != nil {
		return nil
	}
	var out []*TaskRecord
	for _, id := range v.Related {
		for _, rec := range recent {
			if rec.ID == strings.TrimSpace(id) {
				out = append(out, rec)
			}
		}
		if len(out) == maxRelatedTasks {
			break
		}
	}
	return out
}

// relatedCompact is the COMPACT_CONTEXT for a follow-up: the saved /compact
// block when it already covers those tasks, else one built from them.
func (e *Engine) relatedCompact(h *taskHistory, rel []*TaskRecord) string {
	if h.Compact != "" {
		covered := true
		for _, r := range rel {
			if r.Updated > h.CompactAt {
				covered = false
			}
		}
		if covered {
			return h.Compact
		}
	}
	return compactContext(rel, "")
}

func firstN(in []string, n int) []string {
	if len(in) > n {
		return in[:n]
	}
	return in
}

// --- compaction ---

// compactContext is the factual COMPACT_CONTEXT block: tasks, modified files,
// decisions, and open issues, taken from the records (never invented).
func compactContext(tasks []*TaskRecord, title string) string {
	if len(tasks) == 0 {
		return ""
	}
	sorted := append([]*TaskRecord(nil), tasks...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Started < sorted[j].Started })
	var b strings.Builder
	b.WriteString("COMPACT_CONTEXT")
	if title != "" {
		b.WriteString(" (" + title + ")")
	}
	b.WriteString("\nTasks:\n")
	var files, decisions, open []string
	for _, rec := range sorted {
		done, total := 0, 0
		for _, s := range rec.Steps {
			if s.Status != "pending" {
				total++
			}
			if s.Status == "done" {
				done++
			}
		}
		fmt.Fprintf(&b, "- %s [%s, %d/%d steps done] %s", rec.ID, rec.Status, done, total, clip(rec.goalLine(), 200))
		if rec.Answer != "" {
			fmt.Fprintf(&b, " => %s", clip(textutil.CompactWhitespace(rec.Answer), 240))
		}
		b.WriteString("\n")
		files = mergeFiles(files, rec.Files)
		decisions = append(decisions, rec.Decisions...)
		if rec.Status != "done" {
			open = append(open, rec.Open...)
			for _, s := range rec.pending() {
				open = append(open, "not run: "+clip(s.Goal, 160))
			}
		}
	}
	if len(files) > 0 {
		fmt.Fprintf(&b, "Modified files: %s\n", strings.Join(firstN(files, 20), ", "))
	}
	if len(decisions) > 0 {
		fmt.Fprintf(&b, "Decisions: %s\n", strings.Join(firstN(decisions, 8), "; "))
	}
	if len(open) > 0 {
		fmt.Fprintf(&b, "Open issues: %s\n", strings.Join(firstN(open, 8), "; "))
	} else {
		b.WriteString("Open issues: none recorded\n")
	}
	return b.String()
}

const compressSystemPrompt = `Compress this session record into a COMPACT_CONTEXT block of at most 25 lines.
Keep every modified file path, every decision, and every open issue exactly as written. Drop repetition and step detail. Do not add anything that is not in the record.
Return JSON only: {"compact":"COMPACT_CONTEXT\n..."}`

// compactSession builds COMPACT_CONTEXT for the given tasks; a record too
// long to inject is compressed by the model, and kept only if it names no
// file the record does not.
func (e *Engine) compactSession(ctx context.Context, ledger *budget.Ledger, tasks []*TaskRecord, title string) string {
	facts := compactContext(tasks, title)
	if len(facts) <= maxCompactBytes {
		return facts
	}
	obj, ok := e.smallJSON(ctx, ledger, compressSystemPrompt, facts, 700)
	if !ok {
		return textutil.TruncateBytes(facts, maxCompactBytes)
	}
	var v struct {
		Compact string `json:"compact"`
	}
	if json.Unmarshal([]byte(obj), &v) != nil || len(strings.TrimSpace(v.Compact)) < 40 {
		return textutil.TruncateBytes(facts, maxCompactBytes)
	}
	for _, p := range claimedPath.FindAllString(v.Compact, -1) {
		if !strings.Contains(facts, p) {
			return textutil.TruncateBytes(facts, maxCompactBytes) // a file the record never named
		}
	}
	out := strings.TrimSpace(v.Compact)
	if !strings.HasPrefix(out, "COMPACT_CONTEXT") {
		out = "COMPACT_CONTEXT\n" + out
	}
	return out
}

// sessionTasks are the tasks /compact summarizes: this client session's, or
// the most recent ones when the session has none (a CLI run).
func sessionTasks(h *taskHistory, session string) []*TaskRecord {
	var out []*TaskRecord
	if session != "" {
		for i := range h.Tasks {
			if h.Tasks[i].Session == session {
				out = append(out, &h.Tasks[i])
			}
		}
	}
	if len(out) == 0 {
		out = recentTasks(h, 8)
	}
	return out
}

// compactCommand is /compact: compress the session history into
// COMPACT_CONTEXT, save it, and confirm.
func (e *Engine) compactCommand(ctx context.Context, ledger *budget.Ledger) RunResult {
	h := e.history()
	if h == nil {
		return RunResult{Status: "failed", Answer: "/compact keeps its result in .minig/, which needs a local workspace with writes enabled (--write)."}
	}
	if len(h.Tasks) == 0 {
		return RunResult{Status: "completed", Answer: "Nothing to compact: no task has run in " + e.cfg.WorkspaceRoot + " yet."}
	}
	session, _ := ctx.Value(sessionKey{}).(string)
	tasks := sessionTasks(h, session)
	block := e.compactSession(ctx, ledger, tasks, fmt.Sprintf("%d task(s), %s", len(tasks), now()))
	h.Compact, h.CompactAt = block, now()
	h.save()
	path := filepath.Join(e.cfg.WorkspaceRoot, ".minig", compactName)
	_ = os.WriteFile(path, []byte(block+"\n"), 0o644)
	return RunResult{Status: "completed", Answer: block + "\nSaved to .minig/" + compactName + ". A related follow-up task starts from it.", Stats: ledger.Stats()}
}

// resumeTasks turns a recorded task back into the steps still to run and
// the results already in hand.
func resumeTasks(rec *TaskRecord) ([]MicroTask, []TaskResult) {
	var tasks []MicroTask
	var results []TaskResult
	for _, s := range rec.Steps {
		task := MicroTask{ID: s.ID, Goal: s.Goal, DoneWhen: s.DoneWhen, Tools: append([]string{}, s.Tools...)}
		switch s.Status {
		case "pending":
			tasks = append(tasks, task)
		case "done":
			results = append(results, TaskResult{Task: task, Status: "completed", Output: s.Result, Check: "met (earlier run)"})
		}
	}
	return tasks, results
}

// engineCommand recognises the slash commands the engine runs itself
// because they need the model: /agentmd and /compact.
func engineCommand(goal string) (string, string, bool) {
	goal = strings.TrimSpace(goal)
	if !strings.HasPrefix(goal, "/") {
		return "", "", false
	}
	name, args, _ := strings.Cut(goal[1:], " ")
	name = strings.ToLower(strings.TrimSpace(name))
	switch name {
	case "agentmd", "agents.md", "agentsmd":
		return "agentmd", strings.TrimSpace(args), true
	case "compact":
		return "compact", strings.TrimSpace(args), true
	}
	return "", "", false
}

// describe is the routing decision as the user sees it.
func (r sessionRoute) describe() string {
	switch r.kind {
	case "continue":
		return "session: continuing " + r.resume.ID + " (" + clip(r.resume.goalLine(), 120) + ")"
	case "related":
		var ids []string
		for _, t := range r.related {
			ids = append(ids, t.ID+" ("+clip(t.goalLine(), 60)+")")
		}
		return "session: follow-up of " + strings.Join(ids, ", ") + "; starting from its COMPACT_CONTEXT"
	}
	return "session: new task"
}

// priorLine is the short reminder of earlier work a follow-up keeps in its
// working goal (the full COMPACT_CONTEXT goes to the planner).
func (r sessionRoute) priorLine() string {
	if r.kind != "related" || len(r.related) == 0 {
		return ""
	}
	var goals, files []string
	for _, t := range r.related {
		goals = append(goals, clip(t.goalLine(), 120))
		files = mergeFiles(files, t.Files)
	}
	line := "Builds on earlier work: " + strings.Join(goals, "; ")
	if len(files) > 0 {
		line += " (files it changed: " + strings.Join(firstN(files, 8), ", ") + ")"
	}
	return line
}
