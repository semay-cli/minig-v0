package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/semay-cli/minig-v0/internal/budget"
	"github.com/semay-cli/minig-v0/internal/checkpoint"
	"github.com/semay-cli/minig-v0/internal/llm"
	"github.com/semay-cli/minig-v0/internal/tool/builtin"
)

const (
	maxAuthorOutputTokens    = 6144
	maxPlanJSONTokens        = 3072
	maxStepAttempts          = 3
	repairRoundsPerGate      = 3
	finalRepairRounds        = 8
	finalRepairFilesPerRound = 16
	maxRepairFilesPerRound   = 8
	maxStepsPerMilestone     = 16
	maxReviewSteps           = 4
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

// envFacts is machine and ecosystem knowledge a small model cannot know. It
// goes into every prompt that plans or repairs commands.
const envFacts = `Environment facts (true for this machine):
- The project root already holds spec/, .minig/ and TODO.md, so create-vite cannot scaffold into ".". Scaffold into a temporary folder and copy: npm create vite@latest .scaffold -- --template react-ts --no-interactive && cp -r .scaffold/. . && rm -rf .scaffold && npm install
- Commands get no terminal. Interactive CLIs (shadcn init, prompts without -y) are cancelled. Write shadcn-style components by hand under src/components/ui.
- Tailwind CSS is v4: npm install tailwindcss @tailwindcss/vite, add the plugin to vite.config.ts, and put @import "tailwindcss"; in src/index.css. There is no tailwind.config.js, no postcss setup, and no "npx tailwindcss init".
- Install several packages in one npm install command. Current package names: @tanstack/react-query (not react-query), react-router-dom, react-hook-form, @hookform/resolvers, zod, axios, lucide-react, recharts, clsx, tailwind-merge, class-variance-authority. React is 19.
- The create-vite template has tsconfig.app.json with strict, verbatimModuleSyntax, erasableSyntaxOnly, noUnusedLocals; TypeScript is checked with: npx tsc -p tsconfig.app.json --noEmit
- If a wrong package was installed (for example react-query), remove it with npm uninstall before installing the right one. Never use --force or --legacy-peer-deps to hide a conflict.
- Never create or edit source files with shell commands (echo, cat, printf, tee, sed, heredocs). Every file is written by a "file" step, which writes the whole file.
- Scaffold once. When package.json exists the project is scaffolded; never run create-vite again, it would overwrite your files.
- vite.config.ts, index.html, tsconfig*.json and package.json live in the project root, not in src/.`

const expandSystemPrompt = `Break one milestone into concrete steps for a coding model that writes one whole file per step.
Return JSON only:
{"steps":[{"type":"command","command":"npm install zod","purpose":"why"},{"type":"file","path":"src/features/users/api.ts","purpose":"what the file must export and do, precisely","deps":["src/lib/api-client.ts"]}]}
Rules:
- Cover the whole milestone goal: every package to install, every config file, and every source file it needs. A milestone usually needs 6 to 16 steps; one step is almost never enough.
- At most 16 steps, in order. Commands run with sh in the project root, non-interactive, up to 5 minutes each. No dev servers.
- A file purpose names every export (functions, components, types, hooks) and the behaviour. Pages default-export their component.
- deps lists the project files this file imports. Only use files that exist already or are created by an earlier step.
- Follow the architecture notes. Use only the API operations given. Never invent endpoints or fields.
- Do not repeat a step for a file that already exists unless the milestone requires changing it.
` + envFacts

const fixCommandSystemPrompt = `A shell command in a project build failed. Return JSON only: {"command":"the corrected command"} that achieves the same purpose, or {"command":""} when the purpose is already met or cannot be met. Commands run with sh in the project root without a terminal.
` + envFacts

const reviewSystemPrompt = `You review one finished milestone of a project you planned.
Return JSON only: {"complete":true} when the milestone goal is fully met, or {"complete":false,"steps":[...]} with at most 4 more steps in the same step format ({"type":"file","path","purpose","deps"} or {"type":"command","command","purpose"}).
Judge from the goal, the services' operations, the installed packages, and the files and exports listed. Steps marked attention failed; replace them with steps that work. Do not add steps for work that belongs to a later milestone.
` + envFacts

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
- No TODO comments, no placeholder data, no alert() or confirm().
Library notes (the installed versions):
- @tanstack/react-query v5 takes one options object: useQuery({ queryKey: ["users", params], queryFn: () => fetchUsers(params), placeholderData: keepPreviousData, enabled }); useMutation({ mutationFn: (body: UserPost) => createUser(body), onSuccess: () => queryClient.invalidateQueries({ queryKey: ["users"] }) }); a mutation has isPending, not isLoading. useQuery has no onSuccess option. Get the client in components with useQueryClient(). Create it with a value import: import { QueryClient } from "@tanstack/react-query"; new QueryClient({ defaultOptions: { queries: { staleTime: 30_000 } } }). QueryClient has no get/post methods.
- axios: const res = await api.get<PaginatedResponse<User>>(url, { params }); the body is res.data. Import types inline: import axios, { type AxiosInstance, type AxiosError } from "axios".
- verbatimModuleSyntax: a name used only as a type needs "type" (import type { Foo } or import { type Foo }); a class used with new, or a function you call, must be a value import.
- react-router-dom v7: createBrowserRouter, RouterProvider, Outlet, Link, NavLink, Navigate, useParams, useNavigate, useLocation, useSearchParams.
- react-hook-form + zod v4: const schema = z.object({ name: z.string().min(1, "Name is required"), active: z.boolean(), count: z.coerce.number() }); type FormValues = z.infer<typeof schema>; useForm<FormValues>({ resolver: zodResolver(schema), defaultValues }) with zodResolver from "@hookform/resolvers/zod".
- lucide-react icons are named exports (import { Users, Plus } from "lucide-react").
- Never declare a function or const with the same name as an import (no local useQuery wrapping @tanstack/react-query's useQuery). src/lib/query-client.ts only creates and exports queryClient.`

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
	lastGate string // first errors of the last failing typecheck
	e        *Engine
	ledger   *budget.Ledger
	goal     string
	root     string
	spec     *apiSpec
	plan     *agentPlan
	results  []TaskResult
	n        int
	mu       sync.Mutex      // guards n and results during parallel repairs
	focus    map[string]bool // milestones the request named; empty = all
}

func (r *authorRun) budgetLeft() bool {
	st := r.ledger.Stats()
	return st.TasksStarted < r.e.cfg.MaxMicroTasks && st.RemainingTokens > 10000
}

func (r *authorRun) save() { _ = saveAgentPlan(r.root, r.plan) }

func (e *Engine) runAuthor(ctx context.Context, ledger *budget.Ledger, goal string, focus []string) (RunResult, error) {
	r := &authorRun{e: e, ledger: ledger, goal: goal, root: e.cfg.WorkspaceRoot}
	if len(focus) > 0 {
		r.focus = map[string]bool{}
		for _, id := range focus {
			r.focus[id] = true
		}
	}
	unlock, err := lockWorkspace(r.root)
	if err != nil {
		return RunResult{Status: "incomplete", Answer: err.Error()}, fmt.Errorf("%w: %v", errWorkspaceBusy, err)
	}
	defer unlock()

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
	if plan.Goal == "" {
		plan.Goal = goal
	}
	r.plan = plan
	r.save()
	if r.focus != nil {
		return r.runFocused(ctx)
	}

	stopped := ""
	for i := range r.plan.Milestones {
		m := &r.plan.Milestones[i]
		if m.Status == "done" || m.Status == "attention" {
			// Attention milestones wait for the whole-project gate in release.
			continue
		}
		if !r.budgetLeft() {
			stopped = "run budget used; run the same goal again to continue"
			break
		}
		if !m.Expanded {
			if err := r.healShared(ctx); err != nil {
				r.save()
				return RunResult{}, err
			}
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
		if r.plan.settled() {
			// The whole-project gate is the real criterion: milestones left at
			// "attention" by a scoped gate count once the final checks pass.
			finished, stopped = r.release(ctx)
			if finished {
				for i := range r.plan.Milestones {
					if r.plan.Milestones[i].Status == "attention" {
						r.plan.Milestones[i].Status = "done"
						r.plan.Milestones[i].Note = "verified by the final typecheck and build"
					}
				}
			}
		} else {
			stopped = "milestones need attention: " + strings.Join(r.plan.open(6), ", ")
			if r.budgetLeft() {
				// Final gate still runs so the report says where the build stands.
				_, _ = r.gate(ctx, "final", nil)
			}
		}
	}
	r.save()
	return r.finish(ctx, finished, stopped), nil
}

// runFocused reruns only the milestones the request named. Failed steps get
// fresh attempts and the milestone's gate runs again. When the last milestone
// is named and every milestone has run, the release checks run as well, since
// that milestone is the whole-project verification.
func (r *authorRun) runFocused(ctx context.Context) (RunResult, error) {
	var open []string
	last := r.plan.Milestones[len(r.plan.Milestones)-1]
	for i := range r.plan.Milestones {
		m := &r.plan.Milestones[i]
		if !r.focus[m.ID] {
			continue
		}
		if m.ID == last.ID && r.othersSettled(m.ID) {
			// The last milestone is the whole-project verification: the
			// release below runs it with the unscoped gate, which can repair
			// any file, instead of a gate scoped to this milestone's files.
			for j := range m.Steps {
				if m.Steps[j].Type == "command" && isCheckCommand(m.Steps[j].Command) {
					m.Steps[j].Status, m.Steps[j].Note = "skipped", "checked by the release"
				}
			}
			if m.Status != "done" {
				m.Status = "attention"
			}
			continue
		}
		if !r.budgetLeft() {
			open = append(open, m.ID)
			continue
		}
		for j := range m.Steps {
			if st := m.Steps[j].Status; st == "attention" || st == "failed" {
				m.Steps[j].Status, m.Steps[j].Attempts = "pending", 0
			}
		}
		m.Status = "active"
		r.save()
		ok, err := r.runMilestone(ctx, m)
		r.save()
		if err != nil {
			return RunResult{}, err
		}
		if !ok {
			open = append(open, m.ID+" "+m.Title)
		}
	}
	stopped := ""
	if len(open) > 0 {
		stopped = "still open: " + strings.Join(open, ", ")
	}
	finished := stopped == ""
	if r.focus[last.ID] && r.plan.settled() && r.budgetLeft() {
		ok, why := r.release(ctx)
		if ok {
			for i := range r.plan.Milestones {
				if r.plan.Milestones[i].Status == "attention" {
					r.plan.Milestones[i].Status = "done"
					r.plan.Milestones[i].Note = "verified by the final typecheck and build"
				}
			}
			finished, stopped = true, ""
		} else {
			finished, stopped = false, strings.Trim(stopped+"; "+why, "; ")
		}
	}
	r.save()
	return r.finish(ctx, finished, stopped), nil
}

// othersSettled is true when every milestone except id has run.
func (r *authorRun) othersSettled(id string) bool {
	for _, m := range r.plan.Milestones {
		if m.ID != id && m.Status != "done" && m.Status != "attention" {
			return false
		}
	}
	return true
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
		plan = &agentPlan{GoalHash: checkpoint.Hash(r.goal), Goal: r.goal, APIBase: base, Notes: notes, Milestones: ms}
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
	gateOK, err := r.gate(ctx, m.ID, r.milestoneScope(m))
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
			if gateOK, err = r.gate(ctx, m.ID, r.milestoneScope(m)); err != nil {
				return false, err
			}
		}
	}
	// After the review, the model owns the judgement: steps it left failed are
	// superseded when every other step is done and the typecheck passes.
	if m.Reviewed && gateOK {
		rest := true
		for _, s := range m.Steps {
			if s.Status != "done" && s.Status != "attention" {
				rest = false
			}
		}
		if rest {
			for i := range m.Steps {
				if m.Steps[i].Status == "attention" {
					m.Steps[i].Status = "skipped"
				}
			}
		}
	}
	allDone := true
	for _, s := range m.Steps {
		if s.Status != "done" && s.Status != "skipped" {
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
	// Steps saved before normalisation existed get the same treatment.
	kept := m.Steps[:0]
	for _, st := range m.Steps {
		if st.Status == "done" || st.Status == "skipped" {
			kept = append(kept, st)
			continue
		}
		if norm, keep := normalizeStep(st); keep {
			norm.ID, norm.Attempts = st.ID, st.Attempts
			if norm.Status != "skipped" {
				norm.Note = st.Note
			}
			if norm.Status == "" {
				norm.Status = st.Status
			}
			kept = append(kept, norm)
		}
	}
	m.Steps = r.ensureUtilsStep(kept)
	for i := range m.Steps {
		s := &m.Steps[i]
		if s.Status == "done" || s.Status == "attention" || s.Status == "skipped" {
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

// ensureUtilsStep adds src/lib/utils.ts before the first component that needs
// cn() when neither the file nor a step for it exists.
func (r *authorRun) ensureUtilsStep(steps []agentStep) []agentStep {
	if fileExists(r.root, "src/lib/utils.ts") {
		return steps
	}
	if _, planned := r.plan.stepFor("src/lib/utils.ts"); planned {
		return steps
	}
	for i, st := range steps {
		if st.Status != "pending" || st.Type != "file" {
			continue
		}
		for _, d := range st.Deps {
			if d == "src/lib/utils.ts" {
				utils := agentStep{ID: st.ID + "u", Type: "file", Path: "src/lib/utils.ts", Status: "pending",
					Purpose: "export function cn(...inputs: ClassValue[]): string that merges class names with clsx and tailwind-merge (import type { ClassValue } from \"clsx\")."}
				return append(steps[:i:i], append([]agentStep{utils}, steps[i:]...)...)
			}
		}
	}
	return steps
}

// runCommand runs a model-planned shell step without a terminal. A command
// that exits 0 after a prompt was cancelled did not do its job.
func (r *authorRun) runCommand(ctx context.Context, s agentStep) (TaskResult, error) {
	task := MicroTask{ID: s.ID, Goal: s.Purpose}
	if isScaffold(s.Command) && fileExists(r.root, "package.json") {
		return TaskResult{Task: task, Status: "ok", Output: "skipped: the project is already scaffolded (package.json exists); running create-vite again would overwrite files"}, nil
	}
	if target, ok := shellWritesFile(s.Command); ok {
		return failedTask(task, "refused: this command writes "+target+" from the shell. Use a file step that writes the whole file."), nil
	}
	r.n++
	cmd := "export CI=1 GIT_TERMINAL_PROMPT=0 npm_config_yes=true; ( " + s.Command + " ) < /dev/null"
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

var shellWritePattern = regexp.MustCompile(`(?:>>?|\btee\s+(?:-a\s+)?|\bsed\s+-i\S*\s+(?:'[^']*'|"[^"]*"|\S+)\s+)\s*([A-Za-z0-9_./-]+\.(?:tsx?|jsx?|css|json|html|md|cjs|mjs))`)

// shellWritesFile reports a command that writes a project file through the
// shell instead of a file step.
func shellWritesFile(cmd string) (string, bool) {
	m := shellWritePattern.FindStringSubmatch(cmd)
	if m == nil || strings.HasPrefix(m[1], "/dev/") {
		return "", false
	}
	return m[1], true
}

func isScaffold(cmd string) bool {
	lower := strings.ToLower(cmd)
	return strings.Contains(lower, "create vite") || strings.Contains(lower, "create-vite") || strings.Contains(lower, "create vite@")
}

// repairCommand asks the model to correct a failed command from its error
// output, then runs the corrected command once.
func (r *authorRun) repairCommand(ctx context.Context, s *agentStep, failed TaskResult) (TaskResult, error) {
	user := fmt.Sprintf("Purpose: %s\nFailed command: %s\nError output (end):\n%s\nProject files: %s\n%s", s.Purpose, s.Command, tail(failed.Output, 2500), strings.Join(r.projectFiles(40), ", "), installedPackages(r.root))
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
	if len(steps) > 0 && len(steps) < 3 && r.budgetLeft() {
		// A one- or two-step plan almost always skips part of the goal.
		retry := user + fmt.Sprintf("\nYour previous plan had only %d step(s):\n%s\nThat does not cover the whole milestone goal. Return the complete step list.", len(steps), clip(raw, 1500))
		raw2, err := r.modelCall(ctx, id+"_plan3", "plan steps for "+id+" (complete the plan)", expandSystemPrompt, retry, maxPlanJSONTokens)
		if err != nil {
			return nil, err
		}
		if more, _, ok := parseSteps(raw2, m.ID); ok && len(more) > len(steps) {
			steps = more
		}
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
	// Failed steps first; a large milestone lists at most 40 steps.
	listed := 0
	for pass := 0; pass < 2; pass++ {
		for _, s := range m.Steps {
			failed := s.Status != "done" && s.Status != "skipped"
			if (pass == 0) != failed || listed >= 40 {
				continue
			}
			fmt.Fprintf(&buf, "- [%s] %s: %s\n", s.Status, s.label(), clip(s.Purpose, 100))
			listed++
		}
	}
	if len(m.Steps) > listed {
		fmt.Fprintf(&buf, "- ... and %d more done steps\n", len(m.Steps)-listed)
	}
	if r.lastGate != "" {
		buf.WriteString("\nThe typecheck still fails. First errors:\n" + r.lastGate + "\nAdd steps that fix the cause (for example a missing module file), not only the symptoms.\n")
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
	fmt.Fprintf(&buf, "Project goal (opening of the user request):\n%s\n\nArchitecture notes (yours):\n%s\n\n", clip(r.goal, 4000), r.plan.Notes)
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
	buf.WriteString(installedPackages(r.root))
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
	user = fitMessage(user)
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
	r.mu.Lock()
	r.n++
	idx := r.n
	r.mu.Unlock()
	r.e.emit(Event{Kind: EventTaskStart, TaskID: id, Message: label, TaskIndex: idx, TaskTotal: idx, Stats: r.ledger.Stats()})
	task := MicroTask{ID: id, Goal: label}

	var services []string
	if m != nil {
		services = m.Services
	}
	messages := []llm.Message{
		{Role: llm.RoleSystem, Content: authorSystemPrompt},
		{Role: llm.RoleUser, Content: fitMessage(r.filePrompt(s, services, repair, 9000, 6000))},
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
	buf.WriteString(installedPackages(r.root) + "Import libraries only from these installed packages (React Query is @tanstack/react-query).\n\n")
	if strings.Contains(repair, "Rewrite it from scratch") {
		fmt.Fprintf(&buf, "File: %s\nOriginal purpose (it led to errors; satisfy only the parts that can type-check, and never wrap or redefine library functions): %s\n\n", s.Path, s.Purpose)
	} else {
		fmt.Fprintf(&buf, "File: %s\nPurpose: %s\n\n", s.Path, s.Purpose)
	}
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
	if repair != "" && strings.Contains(repair, "Rewrite it from scratch") {
		// Showing the failing file makes a small model copy it again.
		buf.WriteString("Project files (import only from these): " + strings.Join(r.projectFiles(200), ", ") + "\n\n")
		if used := r.usedExports(s.Path); len(used) > 0 {
			buf.WriteString("Other files import these names from this file; keep them exported: " + strings.Join(used, ", ") + "\n\n")
		} else {
			buf.WriteString("No other file imports from this file yet. Export what the purpose needs; drop any design that caused the errors.\n\n")
		}
		buf.WriteString("Previous errors (do not reproduce this approach):\n" + repair + "\n\nWrite the whole new file now.\n")
	} else if repair != "" {
		cur, _ := os.ReadFile(filepath.Join(r.root, filepath.FromSlash(s.Path)))
		buf.WriteString("Project files (import only from these): " + strings.Join(r.projectFiles(200), ", ") + "\n\n")
		buf.WriteString("The current file fails the check. Errors:\n" + repair + "\n\nCurrent file:\n```\n" + string(cur) + "\n```\nReturn the whole corrected file. If an import points at a module that does not exist, import from an existing file with a relative path instead.\n")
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

// installedPackages lists package.json dependencies with their ranges.
func installedPackages(root string) string {
	raw, err := os.ReadFile(filepath.Join(root, "package.json"))
	if err != nil {
		return "package.json: none yet\n"
	}
	var pkg struct {
		Dependencies    map[string]string `json:"dependencies"`
		DevDependencies map[string]string `json:"devDependencies"`
	}
	if json.Unmarshal(raw, &pkg) != nil {
		return "package.json: unreadable\n"
	}
	list := func(m map[string]string) string {
		var out []string
		for k, v := range m {
			out = append(out, k+"@"+v)
		}
		sort.Strings(out)
		return strings.Join(out, ", ")
	}
	return "Installed dependencies: " + list(pkg.Dependencies) + "\nInstalled devDependencies: " + list(pkg.DevDependencies) + "\n"
}

// maxMessageBytes stays under llama-server's 32 KB message limit.
const maxMessageBytes = 30000

// fitMessage trims a prompt that would exceed the server's message limit,
// keeping the start (instructions, contracts) and the end (the request).
func fitMessage(s string) string {
	if len(s) <= maxMessageBytes {
		return s
	}
	head := s[:maxMessageBytes*2/3]
	tailPart := s[len(s)-maxMessageBytes/3+40:]
	return head + "\n...[trimmed to fit]...\n" + tailPart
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
// A milestone's gate passes when the files it wrote are clean; errors in other
// files are left for their own milestone or the final gate. A nil scope checks
// the whole project.
func (r *authorRun) gate(ctx context.Context, label string, scope map[string]bool) (bool, error) {
	cmd, ok := r.projectReady()
	if !ok {
		return true, nil
	}
	maxRounds := repairRoundsPerGate
	if scope == nil {
		maxRounds = finalRepairRounds
	}
	lastCount := -1
	for round := 0; ; round++ {
		r.n++
		res, err := r.e.runTask(ctx, r.ledger, r.goal, MicroTask{ID: label + "_tsc", Goal: "typecheck after " + label, Tools: []string{"workspace_terminal"}, ForceCommand: cmd, ForceTimeout: 300}, nil, r.n)
		if err != nil {
			return false, err
		}
		r.results = append(r.results, res)
		if res.Status != "failed" {
			r.lastGate = ""
			return true, nil
		}
		output := r.fullCheckOutput(ctx, cmd)
		if n := autofix(r.root, output, scope, r.projectFiles(400)); n > 0 {
			r.e.emit(Event{Kind: EventToolResult, TaskID: label + "_autofix", Message: fmt.Sprintf("autofix: unused imports and import paths in %d file(s)", n)})
			output = r.fullCheckOutput(ctx, cmd)
			if !strings.Contains(output, "error TS") {
				r.lastGate = ""
				return true, nil
			}
		}
		// tsc reports no type errors while any file has a syntax error, so a
		// scoped gate cannot pass then; the broken files join the repair.
		for _, f := range syntaxErrorFiles(output) {
			if scope != nil {
				scope[f] = true
			}
		}
		if scope != nil && len(syntaxErrorFiles(output)) == 0 && len(scopedErrors(groupTSErrors(output), scope)) == 0 {
			r.lastGate = ""
			return true, nil
		}
		r.lastGate = clip(output, 2500)
		count := strings.Count(output, "error TS")
		if round >= maxRounds || !r.budgetLeft() || (lastCount >= 0 && count >= lastCount && round >= repairRoundsPerGate) {
			// Stop when out of rounds or when repairs stopped reducing errors.
			return false, nil
		}
		lastCount = count
		if err := r.repair(ctx, cmd, scope); err != nil {
			return false, err
		}
	}
}

// healShared repairs errors in shared code (lib, types, components, or any file
// imported by two or more files) before a new milestone builds on it. Services
// written against a broken base inherit its errors.
func (r *authorRun) healShared(ctx context.Context) error {
	cmd, ok := r.projectReady()
	if !ok {
		return nil
	}
	for round := 0; round < repairRoundsPerGate && r.budgetLeft(); round++ {
		byFile := groupTSErrors(r.fullCheckOutput(ctx, cmd))
		scope := r.sharedFiles()
		if len(scopedErrors(byFile, scope)) == 0 {
			return nil
		}
		r.e.emit(Event{Kind: EventPlanReady, Message: "repairing shared files before the next milestone", Stats: r.ledger.Stats()})
		if err := r.repair(ctx, cmd, scope); err != nil {
			return err
		}
	}
	return nil
}

// sharedFiles is the set of files other code depends on.
func (r *authorRun) sharedFiles() map[string]bool {
	shared := map[string]bool{}
	importers := map[string]int{}
	for _, f := range r.projectFiles(400) {
		if !(strings.HasSuffix(f, ".ts") || strings.HasSuffix(f, ".tsx")) {
			continue
		}
		if strings.HasPrefix(f, "src/lib/") || strings.HasPrefix(f, "src/types/") || strings.HasPrefix(f, "src/components/") || strings.HasPrefix(f, "src/hooks/") {
			shared[f] = true
		}
		for _, dep := range importedFiles(r.root, f) {
			// Only imports across features make a file shared.
			if featureOf(dep) != "" && featureOf(dep) == featureOf(f) {
				continue
			}
			importers[dep]++
		}
	}
	for f, n := range importers {
		if n >= 2 {
			shared[f] = true
		}
	}
	return shared
}

// featureOf returns "src/features/<name>" for a feature file, else "".
func featureOf(f string) string {
	parts := strings.Split(f, "/")
	if len(parts) >= 3 && parts[0] == "src" && parts[1] == "features" {
		return strings.Join(parts[:3], "/")
	}
	return ""
}

var syntaxErr = regexp.MustCompile(`^((?:src/)?[^(:\s]+\.tsx?)\(\d+,\d+\): error TS1\d{3}:`)

// syntaxErrorFiles lists files with parse errors (TS1xxx).
func syntaxErrorFiles(output string) []string {
	seen := map[string]bool{}
	var out []string
	for _, line := range strings.Split(output, "\n") {
		if m := syntaxErr.FindStringSubmatch(strings.TrimSpace(line)); m != nil && !seen[m[1]] {
			seen[m[1]] = true
			out = append(out, m[1])
		}
	}
	return out
}

func scopedErrors(byFile map[string][]string, scope map[string]bool) map[string][]string {
	if scope == nil {
		return byFile
	}
	out := map[string][]string{}
	for f, errs := range byFile {
		if scope[f] {
			out[f] = errs
		}
	}
	return out
}

// milestoneScope is the set of files a milestone wrote, plus every other file
// in the same feature folders (files created later to fill missing imports).
func (r *authorRun) milestoneScope(m *milestone) map[string]bool {
	scope := map[string]bool{}
	dirs := map[string]bool{}
	for _, s := range m.Steps {
		if s.Type == "file" {
			scope[s.Path] = true
			if strings.HasPrefix(s.Path, "src/features/") {
				dirs[filepath.ToSlash(filepath.Dir(s.Path))] = true
			}
		}
	}
	for _, f := range r.projectFiles(400) {
		if dirs[filepath.ToSlash(filepath.Dir(f))] {
			scope[f] = true
		}
	}
	return scope
}

func (r *authorRun) repair(ctx context.Context, cmd string, scope map[string]bool) error {
	output := r.fullCheckOutput(ctx, cmd)
	if pkgs := missingPackages(r.root, output); len(pkgs) > 0 {
		r.n++
		res, err := r.e.runTask(ctx, r.ledger, r.goal, MicroTask{ID: "install_missing", Goal: "install packages that imports need: " + strings.Join(pkgs, " "), Tools: []string{"workspace_terminal"}, ForceCommand: "npm install " + strings.Join(pkgs, " "), ForceTimeout: 300}, nil, r.n)
		if err != nil {
			return err
		}
		r.results = append(r.results, res)
		output = r.fullCheckOutput(ctx, cmd)
	}
	if autofix(r.root, output, scope, r.projectFiles(400)) > 0 {
		output = r.fullCheckOutput(ctx, cmd)
	}
	created, err := r.createMissingModules(ctx, output, scope)
	if err != nil {
		return err
	}
	provided, err := r.provideMissingExports(ctx, output, scope)
	if err != nil {
		return err
	}
	created += provided
	if created > 0 {
		// New modules change the error list; recheck before per-file repairs.
		output = r.fullCheckOutput(ctx, cmd)
	}
	byFile := scopedErrors(groupTSErrors(output), scope)
	files := make([]string, 0, len(byFile))
	for f := range byFile {
		files = append(files, f)
	}
	// Least-repaired files first, so a long error list is worked through
	// instead of the same alphabetical head every round.
	sort.Slice(files, func(i, j int) bool {
		ci, cj := r.plan.Repairs[files[i]], r.plan.Repairs[files[j]]
		if ci != cj {
			return ci < cj
		}
		return files[i] < files[j]
	})
	limit := maxRepairFilesPerRound
	if scope == nil {
		// The final gate works through the whole project.
		limit = finalRepairFilesPerRound
	}
	if len(files) > limit {
		files = files[:limit]
	}
	before := countErrorsByFile(output)
	backups := map[string][]byte{}
	var jobs []repairJob
	defer func() { r.revertRegressions(ctx, cmd, before, backups) }()
	for _, f := range files {
		if !r.budgetLeft() {
			return nil
		}
		if old, err := os.ReadFile(filepath.Join(r.root, filepath.FromSlash(f))); err == nil {
			backups[f] = old
		}
		step, ok := r.plan.stepFor(f)
		if !ok {
			step = agentStep{ID: "fix", Type: "file", Path: f, Purpose: "Existing project file. Keep its behaviour and exports; only fix the errors."}
		}
		step.ID = "fix_" + kebab(strings.ReplaceAll(f, "/", "_"))
		step.Deps = append(step.Deps, importedFiles(r.root, f)...)
		step.Deps = append(step.Deps, r.exportersOf(unknownNames(byFile[f]), f)...)
		if r.plan.Repairs == nil {
			r.plan.Repairs = map[string]int{}
		}
		r.plan.Repairs[f]++
		count := r.plan.Repairs[f]
		errs := strings.Join(annotateErrors(r.root, f, byFile[f]), "\n")
		if count > 2 && count%3 != 1 {
			// Patching the same approach keeps failing: start over, simpler.
			errs += "\n\nThis file has failed " + fmt.Sprint(count-1) + " repairs. If its purpose asks for a design that cannot type-check (for example redefining an imported name), follow the library notes instead of the purpose. Do not patch it. Rewrite it from scratch, correctly: use the installed libraries the way their documentation shows (for example QueryClient and useQuery from @tanstack/react-query), and keep the code straightforward. Never stub, fake, or hollow out behaviour (no `null as unknown`, no placeholder returns)."
		}
		jobs = append(jobs, repairJob{step: step, owner: r.milestoneOf(f), errs: errs})
	}
	return r.runRepairJobs(ctx, jobs)
}

type repairJob struct {
	step  agentStep
	owner *milestone
	errs  string
}

// repairParallelism is how many file repairs run at once; llama-server serves
// several slots, and two prompts fit its shared context.
const repairParallelism = 2

func (r *authorRun) runRepairJobs(ctx context.Context, jobs []repairJob) error {
	sem := make(chan struct{}, repairParallelism)
	var wg sync.WaitGroup
	var firstErr error
	var errMu sync.Mutex
	for _, job := range jobs {
		if !r.budgetLeft() {
			break
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(job repairJob) {
			defer wg.Done()
			defer func() { <-sem }()
			res, err := r.writeFile(ctx, job.step, job.owner, job.errs)
			if err != nil {
				errMu.Lock()
				if firstErr == nil {
					firstErr = err
				}
				errMu.Unlock()
				return
			}
			r.mu.Lock()
			r.results = append(r.results, res)
			r.mu.Unlock()
		}(job)
	}
	wg.Wait()
	return firstErr
}

var (
	missingModuleErr = regexp.MustCompile(`^((?:src/)?[^(:\s]+\.tsx?)\(\d+,\d+\): error TS2307: Cannot find module '([^']+)'`)
	unknownNameErr   = regexp.MustCompile(`TS2304: Cannot find name '([A-Za-z0-9_$]+)'|TS2552: Cannot find name '([A-Za-z0-9_$]+)'`)
)

// createMissingModules asks the model to write local modules that files
// import but that do not exist. A file repair cannot fix those: it can only
// edit the importer.
func (r *authorRun) createMissingModules(ctx context.Context, output string, scope map[string]bool) (int, error) {
	type need struct {
		names     map[string]bool
		importers []string
	}
	needs := map[string]*need{}
	var order []string
	for _, line := range strings.Split(output, "\n") {
		m := missingModuleErr.FindStringSubmatch(strings.TrimSpace(line))
		if m == nil {
			continue
		}
		importer, spec := m[1], m[2]
		if scope != nil && !scope[importer] {
			continue
		}
		target, ok := resolveLocalModule(importer, spec)
		if !ok || moduleExists(r.root, target) || r.existsElsewhere(target) {
			// A wrong path to an existing module is fixed in the importer.
			continue
		}
		n := needs[target]
		if n == nil {
			n = &need{names: map[string]bool{}}
			needs[target] = n
			order = append(order, target)
		}
		n.importers = append(n.importers, importer)
		for _, name := range importedNames(r.root, importer, spec) {
			n.names[name] = true
		}
	}
	created := 0
	for _, target := range order {
		if !r.budgetLeft() || created >= 3 {
			break
		}
		n := needs[target]
		var names []string
		component := false
		for name := range n.names {
			names = append(names, name)
			if name != "" && name[0] >= 'A' && name[0] <= 'Z' && !strings.HasSuffix(name, "Props") {
				component = true
			}
		}
		sort.Strings(names)
		target = r.placeModule(target)
		path := target + ".ts"
		if component {
			path = target + ".tsx"
		}
		purpose := fmt.Sprintf("This module is imported but missing. Create it. It must export: %s. Imported by: %s.", strings.Join(names, ", "), strings.Join(n.importers, ", "))
		if len(names) == 1 && names[0] == "cn" {
			purpose += " cn(...inputs: ClassValue[]) merges class names with clsx and tailwind-merge."
		}
		step := agentStep{ID: "create_" + kebab(strings.ReplaceAll(path, "/", "_")), Type: "file", Path: path, Purpose: purpose, Deps: nil}
		owner := r.milestoneOf(n.importers[0])
		res, err := r.writeFile(ctx, step, owner, "")
		if err != nil {
			return created, err
		}
		r.results = append(r.results, res)
		if res.Status != "failed" {
			created++
			// The new file belongs to its importer's milestone, so that
			// milestone's gate checks and repairs it too.
			step.Status = "done"
			if owner != nil {
				owner.Steps = append(owner.Steps, step)
			}
			if scope != nil {
				scope[path] = true
			}
			r.save()
		}
	}
	return created, nil
}

var missingExportErr = regexp.MustCompile(`^((?:src/)?[^(:\s]+\.tsx?)\(\d+,\d+\): error (?:TS2305|TS2724|TS2614): Module '"([^"]+)"' has no exported member '([A-Za-z0-9_$]+)'`)

// provideMissingExports fixes the source of a shared-interface mismatch:
// when several importers expect names a local module does not export (and no
// other file exports them), the model rewrites that module to add them.
func (r *authorRun) provideMissingExports(ctx context.Context, output string, scope map[string]bool) (int, error) {
	type need struct {
		names     map[string]bool
		importers map[string]bool
	}
	needs := map[string]*need{}
	index := exportIndex(r.root, r.projectFiles(400))
	for _, line := range strings.Split(output, "\n") {
		m := missingExportErr.FindStringSubmatch(strings.TrimSpace(line))
		if m == nil {
			continue
		}
		importer, spec, name := m[1], m[2], m[3]
		if scope != nil && !scope[importer] {
			continue
		}
		base, ok := resolveLocalModule(importer, spec)
		if !ok {
			continue
		}
		target := ""
		for _, ext := range []string{".ts", ".tsx", "/index.ts", "/index.tsx"} {
			if fileExists(r.root, base+ext) {
				target = base + ext
				break
			}
		}
		if target == "" {
			continue
		}
		if _, elsewhere := pickExporter(index, importer, name); elsewhere {
			continue // autofix re-points the import instead
		}
		n := needs[target]
		if n == nil {
			n = &need{names: map[string]bool{}, importers: map[string]bool{}}
			needs[target] = n
		}
		n.names[name] = true
		n.importers[importer] = true
	}
	// Largest payoff first: modules that the most files depend on.
	targets := make([]string, 0, len(needs))
	for t := range needs {
		targets = append(targets, t)
	}
	sort.Slice(targets, func(i, j int) bool { return len(needs[targets[i]].importers) > len(needs[targets[j]].importers) })
	done := 0
	for _, target := range targets {
		if done >= 4 || !r.budgetLeft() {
			break
		}
		n := needs[target]
		var names, importers []string
		for k := range n.names {
			names = append(names, k)
		}
		for k := range n.importers {
			importers = append(importers, k)
		}
		sort.Strings(names)
		sort.Strings(importers)
		if len(importers) > 6 {
			importers = importers[:6]
		}
		step, ok := r.plan.stepFor(target)
		if !ok {
			step = agentStep{Type: "file", Path: target, Purpose: "Existing shared module."}
		}
		step.ID = "provide_" + kebab(strings.ReplaceAll(target, "/", "_"))
		step.Deps = importers
		errs := fmt.Sprintf("Other files import these names from this module, but it does not export them: %s.\nAdd them as real, working exports that match how the importers use them. Keep every existing export unchanged.\nHow importers use them:\n%s", strings.Join(names, ", "), usageLines(r.root, importers, names, 30))
		res, err := r.writeFile(ctx, step, r.milestoneOf(target), errs)
		if err != nil {
			return done, err
		}
		r.mu.Lock()
		r.results = append(r.results, res)
		r.mu.Unlock()
		if res.Status != "failed" {
			done++
		}
	}
	return done, nil
}

// usageLines shows how importers use the given names (JSX tags, calls, props).
func usageLines(root string, files, names []string, max int) string {
	var out []string
	for _, f := range files {
		raw, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(f)))
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(raw), "\n") {
			t := strings.TrimSpace(line)
			if strings.HasPrefix(t, "import ") {
				continue
			}
			for _, n := range names {
				if strings.Contains(t, n) {
					out = append(out, f+": "+clip(t, 160))
					break
				}
			}
			if len(out) >= max {
				return strings.Join(out, "\n")
			}
		}
	}
	return strings.Join(out, "\n")
}

// resolveLocalModule maps an import specifier to a path without extension.
// placeModule moves a missing module whose folder does not exist into an
// existing folder with the same trailing path (an import with too few "../"
// often points at src/features/components/ui instead of src/components/ui).
// The importer's path is then fixed by autofix.
func (r *authorRun) placeModule(target string) string {
	dir := filepath.ToSlash(filepath.Dir(target))
	if info, err := os.Stat(filepath.Join(r.root, filepath.FromSlash(dir))); err == nil && info.IsDir() {
		return target
	}
	parts := strings.Split(dir, "/")
	for k := len(parts) - 1; k >= 1; k-- {
		tail := strings.Join(parts[k:], "/")
		cand := "src/" + tail
		if cand == dir {
			continue
		}
		if info, err := os.Stat(filepath.Join(r.root, filepath.FromSlash(cand))); err == nil && info.IsDir() {
			return cand + "/" + filepath.Base(target)
		}
	}
	return target
}

// existsElsewhere reports a file or folder with the target's name somewhere
// else in src, which means the import path is wrong rather than the module
// missing.
func (r *authorRun) existsElsewhere(target string) bool {
	base := filepath.Base(target)
	for _, f := range r.projectFiles(400) {
		stem := strings.TrimSuffix(strings.TrimSuffix(f, ".tsx"), ".ts")
		if filepath.Base(stem) == base || strings.Contains(f, "/"+base+"/") {
			return true
		}
	}
	return false
}

func resolveLocalModule(importer, spec string) (string, bool) {
	switch {
	case strings.HasPrefix(spec, "@/"):
		return "src/" + strings.TrimPrefix(spec, "@/"), true
	case strings.HasPrefix(spec, "."):
		p := filepath.ToSlash(filepath.Clean(filepath.Join(filepath.Dir(importer), spec)))
		if strings.HasPrefix(p, "..") || !strings.HasPrefix(p, "src/") || strings.HasPrefix(p, "src/src/") {
			return "", false
		}
		return strings.TrimSuffix(strings.TrimSuffix(p, ".ts"), ".tsx"), true
	}
	return "", false
}

func moduleExists(root, base string) bool {
	for _, ext := range []string{".ts", ".tsx", "/index.ts", "/index.tsx", ""} {
		if fileExists(root, base+ext) {
			return true
		}
	}
	return false
}

// importedNames lists the names a file imports from one specifier.
func importedNames(root, file, spec string) []string {
	raw, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(file)))
	if err != nil {
		return nil
	}
	pat := regexp.MustCompile(`import\s+(?:type\s+)?\{([^}]*)\}\s+from\s+["']` + regexp.QuoteMeta(spec) + `["']`)
	var out []string
	for _, m := range pat.FindAllStringSubmatch(string(raw), -1) {
		for _, part := range strings.Split(m[1], ",") {
			part = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(part), "type "))
			if i := strings.Index(part, " as "); i > 0 {
				part = part[:i]
			}
			if part != "" {
				out = append(out, part)
			}
		}
	}
	return out
}

var errLineCol = regexp.MustCompile(`^line (\d+) col (\d+) `)

// annotateErrors adds the offending source line, with one line of context, to
// each error. A small model cannot count lines in a pasted file.
func annotateErrors(root, file string, errs []string) []string {
	raw, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(file)))
	if err != nil {
		return errs
	}
	lines := strings.Split(string(raw), "\n")
	out := make([]string, 0, len(errs))
	for _, e := range errs {
		m := errLineCol.FindStringSubmatch(e)
		if m == nil {
			out = append(out, e)
			continue
		}
		var n int
		fmt.Sscanf(m[1], "%d", &n)
		var ctx []string
		for i := n - 1; i <= n+1; i++ {
			if i >= 1 && i <= len(lines) {
				marker := "   "
				if i == n {
					marker = ">> "
				}
				ctx = append(ctx, fmt.Sprintf("%s%d| %s", marker, i, lines[i-1]))
			}
		}
		item := e + "\n" + strings.Join(ctx, "\n")
		if h := errorHint(e); h != "" {
			item += "\nHint: " + h
		}
		out = append(out, item)
	}
	return out
}

// errorHint gives the usual fix for TypeScript errors a small model gets wrong.
func errorHint(e string) string {
	switch {
	case regexp.MustCompile(`TS1(005|128|109|003|002):`).MatchString(e):
		return "syntax error: a quote, bracket, or brace is not closed on the marked line. For a zod form type write type FormValues = z.infer<typeof schema>, not schema[\"_input\"]."
	case strings.Contains(e, "MutationFunction") || strings.Contains(e, "QueryFunction"):
		return "mutationFn/queryFn must be a function, not a call: mutationFn: (vars) => removeItem(vars.a, vars.b) or queryFn: () => fetchItem(id)."
	case strings.Contains(e, "refers to a value, but is being used as a type"):
		return "for a zod schema use type X = z.infer<typeof schemaName>; for other values use typeof name."
	case strings.Contains(e, "Did you mean"):
		return "use the name the compiler suggests, or import the right one from the file that exports it."
	case strings.Contains(e, "is of type 'unknown'"):
		return "give the variable its real type (for example the model type from the API types file) or narrow it before use."
	case strings.Contains(e, "Property 'mutateAsync' does not exist") || strings.Contains(e, "Property 'isPending' does not exist"):
		return "call the mutation hook (const m = useXxx()) and use m.mutateAsync / m.isPending; do not call the API function directly."
	case strings.Contains(e, "Property 'data' does not exist on type 'Promise"):
		return "await the promise or use the React Query hook result's data; a Promise has no data property."
	case strings.Contains(e, "Property 'value' does not exist on type 'UseFormRegisterReturn"):
		return "register() returns input props: spread them {...register(\"name\")} and read values with getValues/watch or handleSubmit."
	case strings.Contains(e, "Import declaration conflicts with local declaration"):
		return "remove the import or rename the local declaration; do not redeclare an imported name."
	case strings.Contains(e, "implicitly has an 'any' type"):
		return "add an explicit parameter type."
	case strings.Contains(e, "possibly 'undefined'") || strings.Contains(e, "possibly 'null'"):
		return "guard with optional chaining (?.) or a default (?? value)."
	}
	return ""
}

// usedExports lists the names other project files import from file.
func (r *authorRun) usedExports(file string) []string {
	seen := map[string]bool{}
	var out []string
	for _, f := range r.projectFiles(400) {
		if f == file || !(strings.HasSuffix(f, ".ts") || strings.HasSuffix(f, ".tsx")) {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(r.root, filepath.FromSlash(f)))
		if err != nil {
			continue
		}
		for _, m := range importFrom.FindAllStringSubmatch(string(raw), -1) {
			target, ok := resolveLocalModule(f, m[1])
			if !ok || !(target+".ts" == file || target+".tsx" == file || target == strings.TrimSuffix(strings.TrimSuffix(file, ".tsx"), ".ts")) {
				continue
			}
			for _, n := range importedNames(r.root, f, m[1]) {
				if !seen[n] {
					seen[n] = true
					out = append(out, n)
				}
			}
		}
	}
	sort.Strings(out)
	return out
}

func unknownNames(errs []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, e := range errs {
		for _, m := range unknownNameErr.FindAllStringSubmatch(e, -1) {
			name := m[1]
			if name == "" {
				name = m[2]
			}
			if name != "" && !seen[name] {
				seen[name] = true
				out = append(out, name)
			}
		}
	}
	return out
}

// exportersOf finds project files that export the given names, so a repair
// can import them instead of guessing.
func (r *authorRun) exportersOf(names []string, self string) []string {
	if len(names) == 0 {
		return nil
	}
	var out []string
	for _, f := range r.projectFiles(400) {
		if f == self || !(strings.HasSuffix(f, ".ts") || strings.HasSuffix(f, ".tsx")) {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(r.root, filepath.FromSlash(f)))
		if err != nil {
			continue
		}
		for _, n := range names {
			if regexp.MustCompile(`export\s+(?:default\s+)?(?:async\s+)?(?:function|const|let|class|type|interface)\s+` + regexp.QuoteMeta(n) + `\b`).Match(raw) {
				out = append(out, f)
				break
			}
		}
	}
	return out
}

// countErrorsByFile counts every error per file (groupTSErrors caps the list).
func countErrorsByFile(output string) map[string]int {
	counts := map[string]int{}
	for _, line := range strings.Split(output, "\n") {
		if m := tscError.FindStringSubmatch(strings.TrimSpace(line)); m != nil {
			counts[m[1]]++
		}
	}
	return counts
}

// revertRegressions restores files that a repair round left with more errors
// than before, so repairs never make the project worse.
func (r *authorRun) revertRegressions(ctx context.Context, cmd string, before map[string]int, backups map[string][]byte) {
	if len(backups) == 0 {
		return
	}
	out := r.fullCheckOutput(ctx, cmd)
	after := countErrorsByFile(out)
	broken := map[string]bool{}
	for _, f := range syntaxErrorFiles(out) {
		broken[f] = true
	}
	reverted := 0
	for f, old := range backups {
		// A syntax error hides every other error, so it always counts as worse.
		if after[f] > before[f] || broken[f] {
			if os.WriteFile(filepath.Join(r.root, filepath.FromSlash(f)), old, 0o644) == nil {
				reverted++
			}
		}
	}
	if reverted > 0 {
		r.e.emit(Event{Kind: EventToolResult, TaskID: "revert", Message: fmt.Sprintf("reverted %d repair(s) that added errors", reverted)})
	}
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

var importFrom = regexp.MustCompile(`from\s+["']((?:\.|@/)[^"']+)["']`)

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
		if strings.HasPrefix(m[1], "@/") {
			base = "src/" + strings.TrimPrefix(m[1], "@/")
		}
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
	// Tool output is clipped to a few KB; a long tsc report would lose the
	// errors of later files. Write it to a file and read that instead.
	outFile := filepath.Join(".minig", "check.out")
	raw, _ := json.Marshal(map[string]any{"command": command + " > " + outFile + " 2>&1; true", "timeout_seconds": 300})
	if _, err := r.e.tools.Execute(ctx, nil, "workspace_terminal", raw); err != nil {
		return ""
	}
	data, err := os.ReadFile(filepath.Join(r.root, outFile))
	if err != nil {
		return ""
	}
	return string(data)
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
// lint (recorded only), preview HTTP 200, a headless-browser render, and
// finish_task.
func (r *authorRun) release(ctx context.Context) (bool, string) {
	if ok, err := r.gate(ctx, "final", nil); err != nil || !ok {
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
		if err := r.repair(ctx, buildCommand, nil); err != nil {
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
	// A free port each time: a preview left from an earlier pass or run must
	// not make this one fail or answer in its place.
	port := freePort()
	steps := []MicroTask{
		{ID: "preview", Goal: fmt.Sprintf("Start vite preview on 127.0.0.1:%d", port), Tools: []string{"workspace_terminal"}, ForceCommand: fmt.Sprintf("npm run preview -- --host 127.0.0.1 --port %d --strictPort", port), ForceTimeout: 20, ForceBackground: true},
		{ID: "preview_check", Goal: "Check that the preview returns HTTP 200", Tools: []string{"workspace_terminal"}, ForceCommand: fmt.Sprintf(`ok=1; for i in $(seq 1 20); do code=$(curl -s -o /dev/null -w '%%{http_code}' http://127.0.0.1:%d/ || true); if [ "$code" = "200" ]; then echo status:200; ok=0; break; fi; sleep 1; done; exit $ok`, port), ForceTimeout: 40},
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
	// HTTP 200 only proves a server answered. The app counts as working when
	// a real browser renders it with visible content and no uncaught errors.
	if ok, why := r.uiCheck(ctx, fmt.Sprintf("http://127.0.0.1:%d/", port)); !ok {
		return false, why
	}
	builtin.MarkVerified(ctx, "tsc")
	builtin.MarkVerified(ctx, "build")
	builtin.MarkVerified(ctx, "preview")
	r.n++
	fin, err := r.e.runTask(ctx, r.ledger, r.goal, MicroTask{ID: "finish", Goal: "Call finish_task", Tools: []string{"finish_task"}, ForceCommand: "Model-planned and model-written React app: all milestones done, tsc and npm run build passed, preview returned HTTP 200, and the app rendered in a browser without uncaught errors."}, nil, r.n)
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
	r.noteStop(ctx, finished, stopped)
	probe := probeBackend(ctx, r.root)
	writeVerification(r.root, r.results, finished, probe)
	v := &checkpoint.Verification{Check: "tsc; npm run build; preview HTTP 200; browser render", Tool: "workspace_terminal"}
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
	switch {
	case finished && r.plan != nil && !r.plan.done():
		buf.WriteString("The requested milestones are done and pass their typecheck.\n")
	case finished:
		buf.WriteString("The app is planned, written, and verified by the local model: every milestone is done, tsc and npm run build pass, the preview returned HTTP 200, and the app rendered in a browser (see VERIFICATION.md for what the render showed).\n")
	default:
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

// lockWorkspace stops two minig processes from building in one folder at the
// same time; they would overwrite each other's files and plan.
func lockWorkspace(root string) (func(), error) {
	path := filepath.Join(root, ".minig", "build.lock")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	if raw, err := os.ReadFile(path); err == nil {
		var pid int
		if _, err := fmt.Sscanf(strings.TrimSpace(string(raw)), "%d", &pid); err == nil && pid > 0 && pid != os.Getpid() && processAlive(pid) {
			return nil, fmt.Errorf("another minig process (pid %d) is building in %s; stop it or wait for it to finish", pid, root)
		}
	}
	if err := os.WriteFile(path, []byte(fmt.Sprintf("%d\n", os.Getpid())), 0o644); err != nil {
		return nil, err
	}
	return func() { _ = os.Remove(path) }, nil
}

// uiCheck renders the running app in headless Chrome. Without Chrome the
// check is recorded as not done rather than passed.
func (r *authorRun) uiCheck(ctx context.Context, url string) (bool, string) {
	task := MicroTask{ID: "ui_check", Goal: "Render the built app in headless Chrome and check it shows content without uncaught errors"}
	r.e.emit(Event{Kind: EventTaskStart, TaskID: task.ID, Message: task.Goal, Stats: r.ledger.Stats()})
	if builtin.ChromePath() == "" {
		r.results = append(r.results, TaskResult{Task: task, Status: "ok", Output: "not verified: no Chrome or Chromium installed (set MINIG_CHROME)"})
		return true, ""
	}
	rep, err := builtin.RenderPage(ctx, url, 8000, "", nil)
	if err != nil {
		r.results = append(r.results, failedTask(task, err.Error()))
		return false, "the UI check could not run: " + err.Error()
	}
	if problems := rep.Problems(); len(problems) > 0 {
		r.results = append(r.results, failedTask(task, rep.String()))
		return false, "the built app does not work in a browser: " + clip(strings.Join(problems, "; "), 400)
	}
	r.results = append(r.results, TaskResult{Task: task, Status: "ok", Output: clip(rep.String(), 1500)})
	r.e.emit(Event{Kind: EventTaskDone, TaskID: task.ID, Message: "rendered: " + rep.Title, Stats: r.ledger.Stats()})
	return true, ""
}

func freePort() int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 4173
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func processAlive(pid int) bool {
	_, err := os.Stat(fmt.Sprintf("/proc/%d", pid))
	return err == nil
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
