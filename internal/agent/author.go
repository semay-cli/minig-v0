package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/semay-cli/minig-v0/internal/budget"
	"github.com/semay-cli/minig-v0/internal/checkpoint"
	"github.com/semay-cli/minig-v0/internal/llm"
	"github.com/semay-cli/minig-v0/internal/tool/builtin"
)

const (
	maxAuthorOutputTokens  = 6144
	maxPlanJSONTokens      = 3072
	maxStepAttempts        = 3
	repairRoundsPerGate    = 2
	maxRepairFilesPerRound = 4
	maxStepsPerMilestone   = 16
	maxReviewSteps         = 4
)

const architectSystemPrompt = `You are the lead architect. A small local coding model will build the project one step at a time: one shell command or one whole file per step.
Plan the whole project as ordered milestones. Return JSON only:
{"notes":"architecture decisions in at most 15 short lines: folder structure, naming, shared components, how API calls and types are organised, how auth tokens are stored and sent, routing, theming","milestones":[{"title":"short title","goal":"what exists and works when this milestone is done","services":["exact service names this milestone implements"]}]}
Rules:
- 8 to 20 milestones, in build order. Each milestone fits in at most 16 steps.
- The first milestone creates the project with non-interactive commands (for example: npm create vite@latest <dir> -- --template react-ts --no-interactive) and installs the libraries the user asked for.
- Every API service must appear in exactly one milestone's services. Put related services together; association services go with or after their parent.
- Include milestones for the design system and shared components, the app shell, auth (only if the API documents it), the dashboard, routing, README, and final verification.
- Use only API services and endpoints from the inventory. Never invent backend features.`

const expandSystemPrompt = `Break one milestone into concrete steps for a coding model that writes one whole file per step.
Return JSON only:
{"steps":[{"type":"command","command":"npm install zod","purpose":"why"},{"type":"file","path":"src/features/users/api.ts","purpose":"what the file must export and do, precisely","deps":["src/lib/api-client.ts"]}]}
Rules:
- At most 16 steps, in order. Commands run with sh in the project root, non-interactive, up to 5 minutes each. No dev servers.
- A file purpose names every export (functions, components, types, hooks) and the behaviour. Pages default-export their component.
- deps lists the project files this file imports. Only use files that exist already or are created by an earlier step.
- Follow the architecture notes. Use only the API operations given. Never invent endpoints or fields.
- Do not repeat a step for a file that already exists unless the milestone requires changing it.
Environment facts (true for this machine):
- The project root already holds spec/, .minig/ and TODO.md, so create-vite cannot scaffold into ".". Scaffold into a temporary folder and copy: npm create vite@latest .scaffold -- --template react-ts --no-interactive && cp -r .scaffold/. . && rm -rf .scaffold && npm install
- Commands get no terminal. Interactive CLIs (shadcn init, prompts without -y) are cancelled. Write shadcn-style components by hand under src/components/ui.
- Tailwind CSS is v4: npm install tailwindcss @tailwindcss/vite, add the plugin to vite.config.ts, and put @import "tailwindcss"; in src/index.css. There is no tailwind.config.js, no postcss setup, and no "npx tailwindcss init".
- Install several packages in one npm install command. Current package names: @tanstack/react-query (not react-query), react-router-dom, react-hook-form, @hookform/resolvers, zod, axios, lucide-react, recharts, clsx, tailwind-merge, class-variance-authority. React is 19.
- The create-vite template has tsconfig.app.json with strict, verbatimModuleSyntax, erasableSyntaxOnly, noUnusedLocals; TypeScript is checked with: npx tsc -p tsconfig.app.json --noEmit`

const fixCommandSystemPrompt = `A shell command in a project build failed. Return JSON only: {"command":"the corrected command"} that achieves the same purpose, or {"command":""} when the purpose is already met or cannot be met. Commands run with sh in the project root without a terminal.`

const reviewSystemPrompt = `You review one finished milestone of a project you planned.
Return JSON only: {"complete":true} when the milestone goal is fully met, or {"complete":false,"steps":[...]} with at most 4 more steps in the same step format ({"type":"file","path","purpose","deps"} or {"type":"command","command","purpose"}).
Judge from the goal, the services' operations, and the files and exports listed. Do not add steps for work that belongs to a later milestone.`

const authorSystemPrompt = `You write one complete source file for a React 19 + Vite + TypeScript app.
Reply with exactly one fenced code block that holds the whole file. No prose before or after.
Rules:
- TypeScript strict. Never use "any"; use unknown and narrow it.
- verbatimModuleSyntax is on: import types with "import type". erasableSyntaxOnly is on: no enums, no namespaces, no constructor parameter properties.
- noUnusedLocals and noUnusedParameters are on: import only what you use; prefix an unused parameter with _.
- Use relative imports without file extensions unless the architecture notes define an alias that the config files set up.
- Import only names that the "Available exports" section lists for local files.
- Tailwind CSS v4 utility classes. Dark mode uses the dark: variant. Mobile first: 320px, then sm, md, lg, xl.
- Use only the API operations and fields given. Never invent endpoints or fields.
- No TODO comments, no placeholder data, no alert() or confirm().`

var fencePattern = regexp.MustCompile("(?s)```[a-zA-Z0-9_.-]*\\s*\\n(.*?)\\n```")

// wantsAuthorLoop is true for a write-enabled UI build request that names an
// OpenAPI URL. The local model plans and writes the project; Go keeps the plan
// on disk, runs the steps, and gates milestones on objective checks.
func (e *Engine) wantsAuthorLoop(goal string) bool {
	if !e.checkpointEnabled() || !isBuildGoal(goal) || firstURL(goal) == "" {
		return false
	}
	_, ok := e.tools.Lookup("workspace_terminal")
	return ok
}

type authorRun struct {
	e       *Engine
	ledger  *budget.Ledger
	goal    string
	root    string
	spec    *apiSpec
	plan    *agentPlan
	results []TaskResult
	n       int
}

func (r *authorRun) budgetLeft() bool {
	st := r.ledger.Stats()
	return st.TasksStarted < r.e.cfg.MaxMicroTasks && st.RemainingTokens > 10000
}

func (r *authorRun) save() { _ = saveAgentPlan(r.root, r.plan) }

func (e *Engine) runAuthor(ctx context.Context, ledger *budget.Ledger, goal string) (RunResult, error) {
	r := &authorRun{e: e, ledger: ledger, goal: goal, root: e.cfg.WorkspaceRoot}

	if !fileExists(r.root, filepath.Join("spec", "doc.json")) {
		res, err := e.runTask(ctx, ledger, goal, MicroTask{
			ID: "spec", Goal: "Download the API documentation into spec/doc.json",
			Tools: []string{"workspace_terminal"}, ForceCommand: "mkdir -p spec && curl -fsSL " + shellQuote(firstURL(goal)) + " -o spec/doc.json", ForceTimeout: 60,
		}, nil, 1)
		if err != nil {
			return RunResult{}, err
		}
		r.results = append(r.results, res)
		if res.Status == "failed" {
			return r.finish(ctx, false, "the API documentation could not be downloaded: "+res.Output), nil
		}
	}
	spec, err := loadAPISpec(r.root)
	if err != nil {
		return r.finish(ctx, false, "spec/doc.json is not a readable OpenAPI document: "+err.Error()), nil
	}
	r.spec = spec
	base := e.ensureAPIBase(ctx, r.root, firstURL(goal))
	if base == "" {
		base = originOf(firstURL(goal))
	}

	plan, ok := loadAgentPlan(r.root)
	if !ok || plan.GoalHash != checkpoint.Hash(goal) {
		plan, err = r.architect(ctx, base)
		if err != nil {
			return RunResult{}, err
		}
		if plan == nil {
			return r.finish(ctx, false, "the model did not return a usable project plan"), nil
		}
	}
	r.plan = plan
	r.save()

	stopped := ""
	for i := range r.plan.Milestones {
		m := &r.plan.Milestones[i]
		if m.Status == "done" {
			continue
		}
		if !r.budgetLeft() {
			stopped = "run budget used; run the same goal again to continue"
			break
		}
		m.Status = "active"
		r.save()
		ok, err := r.runMilestone(ctx, m)
		if err != nil {
			r.save()
			return RunResult{}, err
		}
		if !ok && !r.budgetLeft() {
			stopped = "run budget used during " + m.ID + "; run the same goal again to continue"
			r.save()
			break
		}
		r.save()
	}

	finished := false
	if stopped == "" {
		if r.plan.done() {
			finished, stopped = r.release(ctx)
		} else {
			stopped = "milestones need attention: " + strings.Join(r.plan.open(6), ", ")
			if r.budgetLeft() {
				// Final gate still runs so the report says where the build stands.
				_, _ = r.gate(ctx, "final")
			}
		}
	}
	r.save()
	return r.finish(ctx, finished, stopped), nil
}

// architect asks the model for the milestone plan, then once more if it left
// services out.
func (r *authorRun) architect(ctx context.Context, base string) (*agentPlan, error) {
	services := serviceNames(r.spec)
	user := fmt.Sprintf("User request:\n%s\n\n%s\nEnvironment: Node.js and npm are installed. The project root is %s and currently contains: %s.\n",
		clip(r.goal, 12000), r.inventory(base), "the workspace", strings.Join(r.projectFiles(30), ", "))
	var plan *agentPlan
	for attempt := 0; attempt < 2 && plan == nil; attempt++ {
		raw, err := r.modelCall(ctx, "plan", "architect: plan the project", architectSystemPrompt, user, maxPlanJSONTokens)
		if err != nil {
			return nil, err
		}
		notes, ms, ok := parseMilestones(raw, services)
		if !ok {
			continue
		}
		if missing := missingServices(ms, services); len(missing) > 0 && r.budgetLeft() {
			fix := user + "\nYour previous plan:\n" + clip(raw, 6000) + "\n\nThese services are in no milestone: " + strings.Join(missing, ", ") + ". Return the whole corrected plan."
			raw2, err := r.modelCall(ctx, "plan_fix", "architect: cover every service", architectSystemPrompt, fix, maxPlanJSONTokens)
			if err != nil {
				return nil, err
			}
			if n2, ms2, ok2 := parseMilestones(raw2, services); ok2 && len(missingServices(ms2, services)) < len(missing) {
				notes, ms = n2, ms2
			}
		}
		if missing := missingServices(ms, services); len(missing) > 0 {
			// Coverage is a hard rule of the request. The model still plans the
			// steps of every milestone when it starts.
			ms = r.coverServices(ms, missing)
		}
		plan = &agentPlan{GoalHash: checkpoint.Hash(r.goal), APIBase: base, Notes: notes, Milestones: ms}
	}
	if plan != nil {
		r.e.emit(Event{Kind: EventPlanReady, Message: fmt.Sprintf("model plan: %d milestones", len(plan.Milestones)), TaskTotal: len(plan.Milestones), Stats: r.ledger.Stats()})
	}
	return plan, nil
}

// coverServices places services the model left out: an association joins the
// milestone that implements its parent; anything else gets a small milestone of
// its own before the final ones.
func (r *authorRun) coverServices(ms []milestone, missing []string) []milestone {
	parentOf := map[string]string{}
	for _, svc := range r.spec.Services {
		parentOf[svc.Tag] = svc.Parent
	}
	var orphans []string
	for _, name := range missing {
		placed := false
		if parent := parentOf[name]; parent != "" {
			for i := range ms {
				for _, s := range ms[i].Services {
					if s == parent {
						ms[i].Services = append(ms[i].Services, name)
						ms[i].Goal += " Includes the " + name + " association screens on the " + parent + " detail page."
						placed = true
					}
				}
				if placed {
					break
				}
			}
		}
		if !placed {
			orphans = append(orphans, name)
		}
	}
	insertAt := len(ms)
	for i := len(ms) - 1; i >= 0; i-- {
		if len(ms[i].Services) > 0 {
			insertAt = i + 1
			break
		}
	}
	var extra []milestone
	for i := 0; i < len(orphans); i += 2 {
		end := i + 2
		if end > len(orphans) {
			end = len(orphans)
		}
		group := orphans[i:end]
		extra = append(extra, milestone{Title: "Implement " + strings.Join(group, " and "), Goal: "List, create, detail, edit, and delete screens (or association screens) for " + strings.Join(group, ", ") + ", using only their documented operations.", Services: group, Status: "pending"})
	}
	ms = append(ms[:insertAt], append(extra, ms[insertAt:]...)...)
	for i := range ms {
		ms[i].ID = fmt.Sprintf("m%d", i+1)
	}
	return ms
}

func (r *authorRun) runMilestone(ctx context.Context, m *milestone) (bool, error) {
	if !m.Expanded {
		steps, err := r.expand(ctx, m)
		if err != nil {
			return false, err
		}
		if len(steps) == 0 {
			m.Status = "attention"
			m.Note = "the model returned no usable steps"
			return false, nil
		}
		m.Steps = steps
		m.Expanded = true
		r.save()
	}
	if !r.runSteps(ctx, m) {
		return false, nil
	}
	gateOK, err := r.gate(ctx, m.ID)
	if err != nil {
		return false, err
	}
	if !m.Reviewed && r.budgetLeft() {
		extra, err := r.review(ctx, m)
		if err != nil {
			return false, err
		}
		m.Reviewed = true
		if len(extra) > 0 {
			m.Steps = append(m.Steps, extra...)
			r.save()
			if !r.runSteps(ctx, m) {
				return false, nil
			}
			if gateOK, err = r.gate(ctx, m.ID); err != nil {
				return false, err
			}
		}
	}
	allDone := true
	for _, s := range m.Steps {
		if s.Status != "done" {
			allDone = false
		}
	}
	switch {
	case allDone && gateOK:
		m.Status = "done"
		m.Note = ""
	case allDone:
		m.Status = "attention"
		m.Note = "typecheck still fails after repairs"
	default:
		m.Status = "attention"
		m.Note = "some steps failed"
	}
	return m.Status == "done", nil
}

// runSteps executes pending steps; false means the run budget ran out.
func (r *authorRun) runSteps(ctx context.Context, m *milestone) bool {
	for i := range m.Steps {
		s := &m.Steps[i]
		if s.Status == "done" || s.Status == "attention" {
			continue
		}
		if !r.budgetLeft() {
			return false
		}
		var res TaskResult
		var err error
		if s.Type == "command" {
			res, err = r.runCommand(ctx, *s)
		} else {
			res, err = r.writeFile(ctx, *s, m, "")
		}
		if err != nil {
			s.Status, s.Note = "failed", err.Error()
			r.save()
			return false
		}
		r.results = append(r.results, res)
		s.Attempts++
		if res.Status == "failed" && s.Type == "command" && r.budgetLeft() {
			res, err = r.repairCommand(ctx, s, res)
			if err != nil {
				return false
			}
			r.results = append(r.results, res)
		}
		if res.Status == "failed" {
			s.Note = clip(res.Output, 300)
			s.Status = "failed"
			if s.Attempts >= maxStepAttempts {
				s.Status = "attention"
			}
		} else {
			s.Status, s.Note = "done", ""
		}
		r.save()
	}
	// One more pass for steps that failed once: later steps may have fixed their inputs.
	for i := range m.Steps {
		s := &m.Steps[i]
		if s.Status != "failed" || !r.budgetLeft() {
			continue
		}
		var res TaskResult
		var err error
		if s.Type == "command" {
			res, err = r.runCommand(ctx, *s)
		} else {
			res, err = r.writeFile(ctx, *s, m, "")
		}
		if err != nil {
			return false
		}
		r.results = append(r.results, res)
		s.Attempts++
		if res.Status == "failed" {
			s.Status, s.Note = "attention", clip(res.Output, 300)
		} else {
			s.Status, s.Note = "done", ""
		}
		r.save()
	}
	return true
}

// runCommand runs a model-planned shell step without a terminal. A command
// that exits 0 after a prompt was cancelled did not do its job.
func (r *authorRun) runCommand(ctx context.Context, s agentStep) (TaskResult, error) {
	r.n++
	cmd := "export CI=1; ( " + s.Command + " ) < /dev/null"
	res, err := r.e.runTask(ctx, r.ledger, r.goal, MicroTask{ID: s.ID, Goal: s.Purpose + " ($ " + clip(s.Command, 80) + ")", Tools: []string{"workspace_terminal"}, ForceCommand: cmd, ForceTimeout: 300}, nil, r.n)
	if err != nil {
		return res, err
	}
	lower := strings.ToLower(res.Output)
	if res.Status != "failed" && (strings.Contains(lower, "operation cancelled") || strings.Contains(lower, "operation canceled") || strings.Contains(lower, "aborted")) {
		res.Status = "failed"
		res.Output = "the command was cancelled (no terminal for prompts): " + clip(res.Output, 300)
	}
	return res, nil
}

// repairCommand asks the model to correct a failed command from its error
// output, then runs the corrected command once.
func (r *authorRun) repairCommand(ctx context.Context, s *agentStep, failed TaskResult) (TaskResult, error) {
	user := fmt.Sprintf("Purpose: %s\nFailed command: %s\nError output (end):\n%s\nProject files: %s\n", s.Purpose, s.Command, tail(failed.Output, 2500), strings.Join(r.projectFiles(40), ", "))
	raw, err := r.modelCall(ctx, s.ID+"_cmdfix", "fix command "+s.ID, fixCommandSystemPrompt, user, 512)
	if err != nil {
		return failed, err
	}
	obj, ok := extractJSONObject(raw)
	if !ok {
		return failed, nil
	}
	var fix struct {
		Command *string `json:"command"`
	}
	if json.Unmarshal([]byte(obj), &fix) != nil || fix.Command == nil {
		return failed, nil
	}
	next := strings.TrimSpace(*fix.Command)
	if next == "" {
		failed.Status = "ok"
		failed.Output = "the model judged the purpose already met: " + clip(failed.Output, 200)
		return failed, nil
	}
	if next == s.Command {
		return failed, nil
	}
	s.Command = next
	s.Attempts++
	r.save()
	return r.runCommand(ctx, *s)
}

func (r *authorRun) expand(ctx context.Context, m *milestone) ([]agentStep, error) {
	// A milestone with several services is planned one service at a time so
	// each service gets a full step budget.
	if len(m.Services) > 2 {
		var all []agentStep
		for i, svc := range m.Services {
			sub := *m
			sub.Services = []string{svc}
			sub.Goal = m.Goal + " This part: service " + svc + " only."
			steps, err := r.expandOne(ctx, &sub, fmt.Sprintf("%s_%d", m.ID, i+1))
			if err != nil {
				return all, err
			}
			all = append(all, steps...)
			if !r.budgetLeft() {
				break
			}
		}
		for i := range all {
			all[i].ID = fmt.Sprintf("%s.s%d", m.ID, i+1)
		}
		return all, nil
	}
	return r.expandOne(ctx, m, m.ID)
}

func (r *authorRun) expandOne(ctx context.Context, m *milestone, id string) ([]agentStep, error) {
	user := r.milestoneContext(m) + "\nPlan the steps for this milestone now."
	raw, err := r.modelCall(ctx, id+"_plan", "plan steps for "+id+" "+m.Title, expandSystemPrompt, user, maxPlanJSONTokens)
	if err != nil {
		return nil, err
	}
	steps, _, ok := parseSteps(raw, m.ID)
	if !ok || len(steps) == 0 {
		raw, err = r.modelCall(ctx, id+"_plan2", "plan steps for "+id+" (retry)", expandSystemPrompt, user+"\nYour previous reply was not valid JSON with steps. Reply with the JSON object only.", maxPlanJSONTokens)
		if err != nil {
			return nil, err
		}
		steps, _, _ = parseSteps(raw, m.ID)
	}
	if len(steps) > maxStepsPerMilestone {
		steps = steps[:maxStepsPerMilestone]
	}
	return steps, nil
}

func (r *authorRun) review(ctx context.Context, m *milestone) ([]agentStep, error) {
	var buf strings.Builder
	buf.WriteString(r.milestoneContext(m))
	buf.WriteString("\nSteps that ran:\n")
	for _, s := range m.Steps {
		fmt.Fprintf(&buf, "- [%s] %s: %s\n", s.Status, s.label(), clip(s.Purpose, 120))
	}
	buf.WriteString("\nExports of the files this milestone wrote:\n")
	var paths []string
	for _, s := range m.Steps {
		if s.Type == "file" {
			paths = append(paths, s.Path)
		}
	}
	buf.WriteString(depExports(r.root, "src/x.ts", paths, 5000))
	raw, err := r.modelCall(ctx, m.ID+"_review", "review "+m.ID+" "+m.Title, reviewSystemPrompt, buf.String(), 2048)
	if err != nil {
		return nil, err
	}
	steps, complete, ok := parseSteps(raw, m.ID+"r")
	if !ok || (complete != nil && *complete) {
		return nil, nil
	}
	if len(steps) > maxReviewSteps {
		steps = steps[:maxReviewSteps]
	}
	return steps, nil
}

// milestoneContext is what the model sees when it plans or reviews a milestone.
func (r *authorRun) milestoneContext(m *milestone) string {
	var buf strings.Builder
	fmt.Fprintf(&buf, "Project goal (short): %s\n\nArchitecture notes (yours):\n%s\n\n", clip(r.goal, 1500), r.plan.Notes)
	buf.WriteString("All milestones:\n")
	for _, x := range r.plan.Milestones {
		fmt.Fprintf(&buf, "- [%s] %s %s\n", mark(x.Status), x.ID, x.Title)
	}
	fmt.Fprintf(&buf, "\nCurrent milestone %s: %s\nGoal: %s\n", m.ID, m.Title, m.Goal)
	fmt.Fprintf(&buf, "API base URL (env VITE_API_BASE_URL): %s. Endpoint paths are relative to it.\n", r.plan.APIBase)
	buf.WriteString("Response envelope:\n" + r.spec.Envelope + "\n")
	if r.spec.Login != nil {
		fmt.Fprintf(&buf, "Login: POST %s, body:\n%s\nToken shape:\n%s\n", r.spec.Login.Path, r.spec.renderModel(r.spec.Login.Body), r.spec.renderModel("controllers.TokenResponse"))
	}
	if c := r.contracts(m.Services, 6000); c != "" {
		buf.WriteString("\nAPI contracts for this milestone:\n" + c + "\n")
	}
	buf.WriteString("\nProject files now: " + strings.Join(r.projectFiles(160), ", ") + "\n")
	return buf.String()
}

func (r *authorRun) contracts(services []string, limit int) string {
	var buf strings.Builder
	for _, name := range services {
		for _, svc := range r.spec.Services {
			if svc.Tag != name {
				continue
			}
			c := r.spec.contract(svc)
			if svc.Parent != "" {
				c += "\n(association of " + svc.Parent + ")"
			}
			if buf.Len()+len(c) > limit {
				fmt.Fprintf(&buf, "Service %s: %d operations (contract omitted for length; it is in spec/API.md).\n", svc.Tag, len(svc.Ops))
				continue
			}
			buf.WriteString(c + "\n\n")
		}
	}
	return strings.TrimSpace(buf.String())
}

// inventory is the API analysis the architect plans from.
func (r *authorRun) inventory(base string) string {
	var buf strings.Builder
	fmt.Fprintf(&buf, "API inventory (from spec/doc.json, %d services). Base URL: %s\n", len(r.spec.Services), base)
	for _, svc := range r.spec.Services {
		var ops []string
		for _, op := range svc.Ops {
			ops = append(ops, op.Method+" "+op.Path)
		}
		extra := ""
		if svc.Parent != "" {
			extra = ", association of " + svc.Parent
		}
		fmt.Fprintf(&buf, "- %s (%s%s): %s\n", svc.Tag, svc.Kind, extra, strings.Join(ops, "; "))
	}
	buf.WriteString("Response envelope:\n" + r.spec.Envelope + "\n")
	if r.spec.Login != nil {
		fmt.Fprintf(&buf, "Auth: POST %s with %s. Operations reference a bearer-style ApiKeyAuth scheme that the spec does not define.\n", r.spec.Login.Path, typeName(r.spec.Login.Body))
	}
	buf.WriteString("No analytics, notification, or permission-catalog endpoints are documented.\n")
	return buf.String()
}

func (r *authorRun) projectFiles(limit int) []string {
	var out []string
	_ = filepath.WalkDir(r.root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		name := d.Name()
		if d.IsDir() {
			switch name {
			case "node_modules", "dist", ".git", ".minig":
				return filepath.SkipDir
			}
			return nil
		}
		rel, _ := filepath.Rel(r.root, p)
		out = append(out, filepath.ToSlash(rel))
		return nil
	})
	sort.Strings(out)
	if len(out) == 0 {
		return []string{"(empty)"}
	}
	if len(out) > limit {
		out = append(out[:limit], fmt.Sprintf("... %d more", len(out)-limit))
	}
	return out
}

// modelCall runs one planning call that must return JSON.
func (r *authorRun) modelCall(ctx context.Context, id, label, system, user string, maxOut int) (string, error) {
	tb, err := r.ledger.StartTask(id)
	if err != nil {
		return "", err
	}
	r.n++
	r.e.emit(Event{Kind: EventTaskStart, TaskID: id, Message: label, TaskIndex: r.n, TaskTotal: r.n, Stats: r.ledger.Stats()})
	messages := []llm.Message{{Role: llm.RoleSystem, Content: system}, {Role: llm.RoleUser, Content: user}}
	promptTokens, err := r.e.provider.CountTokens(ctx, r.e.cfg.Model, messages, nil)
	if err != nil {
		return "", err
	}
	out := r.e.clampCompletionTokens(promptTokens, maxOut)
	if out < 256 {
		tb.Complete()
		return "", nil
	}
	resp, err := r.e.provider.Chat(ctx, llm.ChatRequest{Model: r.e.cfg.Model, Messages: messages, MaxTokens: out, Temperature: 0.1, ResponseFormat: jsonObjectFormat})
	if err != nil {
		return "", err
	}
	_ = tb.RecordTokens(resp.PromptTokens, resp.CompletionTokens)
	tb.Complete()
	text := modelJSON(resp)
	r.logReply(id, user, resp)
	r.e.emit(Event{Kind: EventTaskDone, TaskID: id, Message: clip(text, 200), Stats: r.ledger.Stats()})
	return text, nil
}

// writeFile asks the model for one whole file and writes it.
func (r *authorRun) writeFile(ctx context.Context, s agentStep, m *milestone, repair string) (TaskResult, error) {
	id := s.ID
	label := "write " + s.Path
	if repair != "" {
		id += "_fix"
		label = "fix " + s.Path
	}
	tb, err := r.ledger.StartTask(id)
	if err != nil {
		return TaskResult{}, err
	}
	r.n++
	r.e.emit(Event{Kind: EventTaskStart, TaskID: id, Message: label, TaskIndex: r.n, TaskTotal: r.n, Stats: r.ledger.Stats()})
	task := MicroTask{ID: id, Goal: label}

	var services []string
	if m != nil {
		services = m.Services
	}
	messages := []llm.Message{
		{Role: llm.RoleSystem, Content: authorSystemPrompt},
		{Role: llm.RoleUser, Content: r.filePrompt(s, services, repair, 9000, 6000)},
	}
	promptTokens, err := r.e.provider.CountTokens(ctx, r.e.cfg.Model, messages, nil)
	if err != nil {
		return TaskResult{}, err
	}
	if promptTokens > r.e.cfg.TaskContextTokens-3000 {
		messages[1].Content = r.filePrompt(s, services, repair, 2500, 2500)
		promptTokens, _ = r.e.provider.CountTokens(ctx, r.e.cfg.Model, messages, nil)
	}
	maxOut := r.e.clampCompletionTokens(promptTokens, maxAuthorOutputTokens)
	if maxOut < 1024 {
		tb.Complete()
		return failedTask(task, "prompt too large for the task context"), nil
	}
	resp, err := r.e.provider.Chat(ctx, llm.ChatRequest{Model: r.e.cfg.Model, Messages: messages, MaxTokens: maxOut, Temperature: r.e.cfg.Temperature})
	if err != nil {
		return TaskResult{}, err
	}
	_ = tb.RecordTokens(resp.PromptTokens, resp.CompletionTokens)
	tb.Complete()

	r.logReply(id, messages[1].Content, resp)
	content, ok := extractFile(resp.Content)
	var res TaskResult
	switch {
	case resp.FinishReason == "length":
		res = failedTask(task, fmt.Sprintf("output hit the %d token limit; split the file or keep it shorter", maxOut))
	case !ok:
		res = failedTask(task, "the reply had no fenced code block")
	default:
		abs := filepath.Join(r.root, filepath.FromSlash(s.Path))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			return TaskResult{}, err
		}
		if err := os.WriteFile(abs, []byte(content), 0o644); err != nil {
			return TaskResult{}, err
		}
		res = TaskResult{
			Task: task, Status: "ok",
			Output:     fmt.Sprintf("wrote %s (%d lines)", s.Path, strings.Count(content, "\n")+1),
			Artifact:   s.Path,
			TokensUsed: resp.PromptTokens + resp.CompletionTokens,
			ToolCalls:  1,
			ToolTrace:  []ToolTraceItem{{TaskID: id, Tool: "write_file", Args: fmt.Sprintf(`{"path":%q}`, s.Path), Output: "ok"}},
		}
	}
	r.e.emit(Event{Kind: EventTaskDone, TaskID: id, Message: res.Output, Stats: r.ledger.Stats()})
	return res, nil
}

func (r *authorRun) filePrompt(s agentStep, services []string, repair string, depBudget, contractBudget int) string {
	var buf strings.Builder
	fmt.Fprintf(&buf, "Architecture notes:\n%s\n\nAPI base URL comes from import.meta.env.VITE_API_BASE_URL (%s). Endpoint paths are relative to it.\nResponse envelope:\n%s\n\n", r.plan.Notes, r.plan.APIBase, r.spec.Envelope)
	fmt.Fprintf(&buf, "File: %s\nPurpose: %s\n\n", s.Path, s.Purpose)
	if c := r.contracts(relevantServices(s, services, r.spec), contractBudget); c != "" {
		buf.WriteString("API contract:\n" + c + "\n\n")
	}
	if strings.Contains(strings.ToLower(s.Path+s.Purpose), "login") || strings.Contains(strings.ToLower(s.Path), "auth") {
		if r.spec.Login != nil {
			fmt.Fprintf(&buf, "Login: POST %s, body:\n%s\nToken shape:\n%s\n\n", r.spec.Login.Path, r.spec.renderModel(r.spec.Login.Body), r.spec.renderModel("controllers.TokenResponse"))
		}
	}
	if d := depExports(r.root, s.Path, s.Deps, depBudget); d != "" {
		buf.WriteString("Available exports (local files you may import, with their exact exports):\n" + d + "\n")
	}
	if repair != "" {
		cur, _ := os.ReadFile(filepath.Join(r.root, filepath.FromSlash(s.Path)))
		buf.WriteString("The current file fails the check. Errors:\n" + repair + "\n\nCurrent file:\n```\n" + string(cur) + "\n```\nReturn the whole corrected file.\n")
	} else if cur, err := os.ReadFile(filepath.Join(r.root, filepath.FromSlash(s.Path))); err == nil && len(cur) < 8000 {
		buf.WriteString("The file exists already. Current content:\n```\n" + string(cur) + "\n```\nReturn the whole updated file.\n")
	} else {
		buf.WriteString("Write the whole file now.\n")
	}
	return buf.String()
}

// relevantServices narrows a milestone's contracts to the services a file is about.
func relevantServices(s agentStep, services []string, spec *apiSpec) []string {
	text := strings.ToLower(s.Path + " " + s.Purpose)
	var hit []string
	for _, name := range services {
		for _, svc := range spec.Services {
			if svc.Tag == name && (strings.Contains(text, strings.ToLower(svc.Tag)) || strings.Contains(text, svc.Slug) || strings.Contains(text, strings.ToLower(strings.TrimSuffix(svc.Tag, "s")))) {
				hit = append(hit, name)
			}
		}
	}
	if len(hit) == 0 && len(services) <= 2 {
		return services
	}
	return hit
}

// logReply keeps the prompt and raw reply of every planning and authoring call
// in .minig/log, so a bad plan or file can be traced to what the model saw.
func (r *authorRun) logReply(id, prompt string, resp llm.ChatResponse) {
	dir := filepath.Join(r.root, ".minig", "log")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return
	}
	name := strings.NewReplacer("/", "_", " ", "_").Replace(id)
	body := fmt.Sprintf("finish_reason: %s\nprompt_tokens: %d\ncompletion_tokens: %d\n\n=== PROMPT ===\n%s\n\n=== REPLY ===\n%s\n", resp.FinishReason, resp.PromptTokens, resp.CompletionTokens, prompt, resp.Content)
	if strings.TrimSpace(resp.Reasoning) != "" {
		body += "\n=== REASONING ===\n" + resp.Reasoning + "\n"
	}
	for i := 1; ; i++ {
		path := filepath.Join(dir, fmt.Sprintf("%s.%d.txt", name, i))
		if _, err := os.Stat(path); err != nil {
			_ = os.WriteFile(path, []byte(body), 0o644)
			return
		}
	}
}

func failedTask(task MicroTask, why string) TaskResult {
	return TaskResult{Task: task, Status: "failed", Output: why}
}

// extractFile returns the largest fenced block, or the whole reply when it
// clearly is code without fences.
func extractFile(reply string) (string, bool) {
	matches := fencePattern.FindAllStringSubmatch(reply, -1)
	best := ""
	for _, m := range matches {
		if len(m[1]) > len(best) {
			best = m[1]
		}
	}
	if best == "" {
		trimmed := strings.TrimSpace(reply)
		if strings.HasPrefix(trimmed, "import ") || strings.HasPrefix(trimmed, "export ") {
			best = trimmed
		}
	}
	best = strings.TrimSpace(best)
	if best == "" {
		return "", false
	}
	return best + "\n", true
}

var exportLine = regexp.MustCompile(`^export\s`)

// depExports lists the exported declarations of each dependency file, with
// type bodies, so the model imports names that exist.
func depExports(root, self string, deps []string, budget int) string {
	var buf strings.Builder
	for _, dep := range deps {
		raw, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(dep)))
		if err != nil {
			continue
		}
		rel, _ := filepath.Rel(filepath.Dir(filepath.FromSlash(self)), filepath.FromSlash(strings.TrimSuffix(strings.TrimSuffix(dep, ".tsx"), ".ts")))
		rel = filepath.ToSlash(rel)
		if !strings.HasPrefix(rel, ".") {
			rel = "./" + rel
		}
		var lines []string
		src := strings.Split(string(raw), "\n")
		for i := 0; i < len(src); i++ {
			line := src[i]
			if !exportLine.MatchString(line) {
				continue
			}
			isType := strings.HasPrefix(line, "export type ") || strings.HasPrefix(line, "export interface ")
			if isType && strings.Contains(line, "{") && !strings.Contains(line, "}") {
				block := []string{line}
				for j := i + 1; j < len(src) && j < i+30; j++ {
					block = append(block, src[j])
					if strings.HasPrefix(src[j], "}") {
						i = j
						break
					}
				}
				lines = append(lines, block...)
				continue
			}
			sig := line
			if k := strings.Index(sig, "=>"); k > 0 && strings.HasPrefix(sig, "export const ") {
				sig = sig[:k+2] + " ..."
			} else if k := strings.LastIndex(sig, "{"); k > 0 && !isType {
				sig = strings.TrimSpace(sig[:k])
			}
			lines = append(lines, sig)
		}
		if len(lines) == 0 {
			continue
		}
		entry := fmt.Sprintf("--- import from %q (%s)\n%s\n", rel, dep, strings.Join(lines, "\n"))
		if buf.Len()+len(entry) > budget {
			entry = fmt.Sprintf("--- import from %q (%s): %s\n", rel, dep, clip(strings.Join(exportNames(lines), ", "), 300))
			if buf.Len()+len(entry) > budget {
				break
			}
		}
		buf.WriteString(entry)
	}
	return buf.String()
}

var exportName = regexp.MustCompile(`^export\s+(?:default\s+)?(?:async\s+)?(?:function|const|let|class|type|interface)\s+([A-Za-z0-9_$]+)`)

func exportNames(lines []string) []string {
	var out []string
	for _, l := range lines {
		if m := exportName.FindStringSubmatch(l); m != nil {
			out = append(out, m[1])
		}
	}
	return out
}

var tscError = regexp.MustCompile(`^((?:src/)?[^(:\s]+\.tsx?)[(:](\d+)[,:](\d+)\)?:? ?-? ?error (TS\d+): (.*)$`)

// projectReady reports whether a TypeScript check can run.
func (r *authorRun) projectReady() (string, bool) {
	if !fileExists(r.root, "package.json") || !fileExists(r.root, filepath.Join("node_modules", "typescript", "package.json")) {
		return "", false
	}
	if fileExists(r.root, "tsconfig.app.json") {
		return tscCommand, true
	}
	if fileExists(r.root, "tsconfig.json") {
		return strings.Replace(tscCommand, "-p tsconfig.app.json", "-p tsconfig.json", 1), true
	}
	return "", false
}

// gate runs the TypeScript check. Files with errors are rewritten by the model
// with their errors, then the check runs again. No project yet means no gate.
func (r *authorRun) gate(ctx context.Context, label string) (bool, error) {
	cmd, ok := r.projectReady()
	if !ok {
		return true, nil
	}
	for round := 0; ; round++ {
		r.n++
		res, err := r.e.runTask(ctx, r.ledger, r.goal, MicroTask{ID: label + "_tsc", Goal: "typecheck after " + label, Tools: []string{"workspace_terminal"}, ForceCommand: cmd, ForceTimeout: 300}, nil, r.n)
		if err != nil {
			return false, err
		}
		r.results = append(r.results, res)
		if res.Status != "failed" {
			return true, nil
		}
		if round >= repairRoundsPerGate || !r.budgetLeft() {
			return false, nil
		}
		if err := r.repair(ctx, cmd); err != nil {
			return false, err
		}
	}
}

func (r *authorRun) repair(ctx context.Context, cmd string) error {
	byFile := groupTSErrors(r.fullCheckOutput(ctx, cmd))
	files := make([]string, 0, len(byFile))
	for f := range byFile {
		files = append(files, f)
	}
	sort.Strings(files)
	if len(files) > maxRepairFilesPerRound {
		files = files[:maxRepairFilesPerRound]
	}
	for _, f := range files {
		if !r.budgetLeft() {
			return nil
		}
		step, ok := r.plan.stepFor(f)
		if !ok {
			step = agentStep{ID: "fix", Type: "file", Path: f, Purpose: "Existing project file. Keep its behaviour and exports; only fix the errors."}
		}
		step.ID = "fix_" + kebab(strings.ReplaceAll(f, "/", "_"))
		step.Deps = append(step.Deps, importedFiles(r.root, f)...)
		res, err := r.writeFile(ctx, step, r.milestoneOf(f), strings.Join(byFile[f], "\n"))
		if err != nil {
			return err
		}
		r.results = append(r.results, res)
	}
	return nil
}

func (r *authorRun) milestoneOf(file string) *milestone {
	for i := range r.plan.Milestones {
		for _, s := range r.plan.Milestones[i].Steps {
			if s.Path == file {
				return &r.plan.Milestones[i]
			}
		}
	}
	return nil
}

var importFrom = regexp.MustCompile(`from\s+["'](\.[^"']+)["']`)

// importedFiles resolves the relative imports of a file so a repair sees the
// real exports it uses.
func importedFiles(root, file string) []string {
	raw, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(file)))
	if err != nil {
		return nil
	}
	var out []string
	for _, m := range importFrom.FindAllStringSubmatch(string(raw), -1) {
		base := filepath.ToSlash(filepath.Join(filepath.Dir(file), m[1]))
		for _, ext := range []string{"", ".ts", ".tsx", "/index.ts", "/index.tsx"} {
			if fileExists(root, base+ext) && (strings.HasSuffix(base+ext, ".ts") || strings.HasSuffix(base+ext, ".tsx")) {
				out = append(out, base+ext)
				break
			}
		}
	}
	return out
}

// fullCheckOutput reruns a check to read every error line; the task output is
// clipped and keeps only the tail of long logs.
func (r *authorRun) fullCheckOutput(ctx context.Context, command string) string {
	raw, _ := json.Marshal(map[string]any{"command": command + " 2>&1 | head -n 150", "timeout_seconds": 300})
	out, _ := r.e.tools.Execute(ctx, nil, "workspace_terminal", raw)
	return out
}

func groupTSErrors(output string) map[string][]string {
	byFile := map[string][]string{}
	for _, line := range strings.Split(output, "\n") {
		m := tscError.FindStringSubmatch(strings.TrimSpace(line))
		if m == nil {
			continue
		}
		if len(byFile[m[1]]) < 15 {
			byFile[m[1]] = append(byFile[m[1]], fmt.Sprintf("line %s col %s %s: %s", m[2], m[3], m[4], m[5]))
		}
	}
	return byFile
}

// release runs the final gates: typecheck, production build (with repairs),
// lint (recorded only), preview HTTP 200, and finish_task.
func (r *authorRun) release(ctx context.Context) (bool, string) {
	if ok, err := r.gate(ctx, "final"); err != nil || !ok {
		return false, "final typecheck does not pass"
	}
	for round := 0; ; round++ {
		r.n++
		res, err := r.e.runTask(ctx, r.ledger, r.goal, MicroTask{ID: "build", Goal: "production build", Tools: []string{"workspace_terminal"}, ForceCommand: buildCommand, ForceTimeout: 300}, nil, r.n)
		if err != nil {
			return false, err.Error()
		}
		r.results = append(r.results, res)
		if res.Status != "failed" {
			break
		}
		if round >= repairRoundsPerGate || !r.budgetLeft() {
			return false, "npm run build fails: " + clip(res.Output, 300)
		}
		if err := r.repair(ctx, buildCommand); err != nil {
			return false, err.Error()
		}
	}
	r.n++
	lint, err := r.e.runTask(ctx, r.ledger, r.goal, MicroTask{ID: "lint", Goal: "lint", Tools: []string{"workspace_terminal"}, ForceCommand: lintCommand, ForceTimeout: 300}, nil, r.n)
	if err == nil {
		if lint.Status == "failed" {
			lint.Status = "ok"
			lint.Output = "lint findings (not a gate): " + clip(lint.Output, 400)
		}
		r.results = append(r.results, lint)
	}
	steps := []MicroTask{
		{ID: "preview", Goal: "Start vite preview on 127.0.0.1:4173", Tools: []string{"workspace_terminal"}, ForceCommand: "npm run preview -- --host 127.0.0.1 --port 4173 --strictPort", ForceTimeout: 20, ForceBackground: true},
		{ID: "preview_check", Goal: "Check that the preview returns HTTP 200", Tools: []string{"workspace_terminal"}, ForceCommand: `ok=1; for i in $(seq 1 20); do code=$(curl -s -o /dev/null -w '%{http_code}' http://127.0.0.1:4173/ || true); if [ "$code" = "200" ]; then echo status:200; ok=0; break; fi; sleep 1; done; exit $ok`, ForceTimeout: 40},
	}
	for _, st := range steps {
		r.n++
		res, err := r.e.runTask(ctx, r.ledger, r.goal, st, nil, r.n)
		if err != nil {
			return false, err.Error()
		}
		r.results = append(r.results, res)
		if res.Status == "failed" {
			return false, st.Goal + " failed"
		}
	}
	builtin.MarkVerified(ctx, "tsc")
	builtin.MarkVerified(ctx, "build")
	r.n++
	fin, err := r.e.runTask(ctx, r.ledger, r.goal, MicroTask{ID: "finish", Goal: "Call finish_task", Tools: []string{"finish_task"}, ForceCommand: "Model-planned and model-written React app: all milestones done, tsc and npm run build passed, preview returned HTTP 200."}, nil, r.n)
	if err != nil {
		return false, err.Error()
	}
	r.results = append(r.results, fin)
	if fin.Status == "failed" || !builtin.FinishAccepted(ctx) {
		return false, "finish_task refused"
	}
	return true, ""
}

func (r *authorRun) finish(ctx context.Context, finished bool, stopped string) RunResult {
	probe := probeBackend(ctx, r.root)
	writeVerification(r.root, r.results, finished, probe)
	v := &checkpoint.Verification{Check: "tsc; npm run build; preview HTTP 200", Tool: "workspace_terminal"}
	status := "completed"
	if finished {
		v.Confirmed = true
		v.Evidence = builtin.FinishSummary(ctx)
	} else {
		status = "incomplete"
		v.Evidence = stopped
	}
	r.e.saveCheckpoint(r.goal, r.results, !finished, v)
	var buf strings.Builder
	if finished {
		buf.WriteString("The app is planned, written, and verified by the local model: every milestone is done, tsc and npm run build pass, and the preview returned HTTP 200.\n")
	} else {
		buf.WriteString("Not finished yet: " + stopped + "\nRun the same goal again to continue from .minig/plan.json.\n")
	}
	if r.plan != nil {
		done, steps, stepsDone := 0, 0, 0
		for _, m := range r.plan.Milestones {
			if m.Status == "done" {
				done++
			}
			for _, s := range m.Steps {
				steps++
				if s.Status == "done" {
					stepsDone++
				}
			}
		}
		fmt.Fprintf(&buf, "Milestones: %d/%d done. Steps planned so far: %d, done: %d (TODO.md).\n", done, len(r.plan.Milestones), steps, stepsDone)
	}
	buf.WriteString("Live backend probe: " + probe + "\n")
	return RunResult{Status: status, Answer: strings.TrimSpace(buf.String()), Tasks: r.results, Planned: len(r.results), Verification: v}
}

func serviceNames(spec *apiSpec) []string {
	var out []string
	for _, s := range spec.Services {
		out = append(out, s.Tag)
	}
	return out
}

func originOf(raw string) string {
	if i := strings.Index(raw, "://"); i > 0 {
		rest := raw[i+3:]
		if j := strings.Index(rest, "/"); j > 0 {
			return raw[:i+3+j]
		}
		return raw
	}
	return ""
}
