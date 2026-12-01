# Inside the Hood — What Happens When You Give minig a Prompt

This document traces the full journey from a user prompt to a final answer, grounded in the actual Go source. It starts with the simplest possible prompt and builds up to a complex, multi-tool run like fetching a live OpenAPI spec and generating a full frontend codebase.

---

## The Stages (always the same, regardless of prompt complexity)

```
Your prompt
    │
    ▼
BOOT          cmd/minig/main.go             Parse flags, load config, pick the workspace, build the tool registry
    │                                       (/help, /tools, /status… are answered here with no model call)
    ▼
STAGE 0       internal/agent/session.go     /agentmd or /compact? Otherwise route the prompt:
  ROUTE                                     continue (resume the first unfinished step) | follow-up | new
    │
    ▼
STAGE 1       internal/agent/evidence.go    EVIDENCE_SUMMARY: prior context, AGENTS.md/README,
  EVIDENCE                                  matching files and tests, entry points, web search for a quoted error
    │
    ▼
STAGE 2       internal/agent/planner.go     One LLM call: restate the request ("fixed" prompt), then plan
  PLAN                                      the next ≤3 single-tool micro-tasks, each with a done_when
    │
    ▼
STAGE 3       internal/agent/engine.go      Run each micro-task in its own isolated context
  EXECUTE        (loop)  ┌──────────────────────────────────────────────────────────┐
  VERIFY                 │  a. Build a fresh prompt (no history carried over)       │
  FIX                    │  b. LLM picks one tool and calls it                      │
    │                    │  c. Tool runs, result becomes next observation           │
    │                    │  d. Repeat until LLM emits a JSON status object          │
    │                    │  e. Change requests: check done_when (stepcheck.go);     │
    │                    │     a real error → fix step, then rerun the step         │
    │                    └──────────────────────────────────────────────────────────┘
    │                    then: next slice of steps, end-to-end verify, completion check, Verifier
    ▼
BUDGET        internal/budget/budget.go     Hard-stop if tokens or steps are exhausted (stop and report)
    │
    ▼
SYNTHESIZE    internal/agent/engine.go      Combine the outputs; say what is NOT met
    │
    ▼
RENDER        internal/ui/ui.go             Stream progress to stderr, final answer to stdout
```

With writes on, every stage also updates `.minig/history.json`, so the next prompt can say `continue`.

---

## Example 1 — Simple Read-Only Prompt

```
minig "How many Go source files are in this repo?"
```

### Stage 1 — Boot (`cmd/minig/main.go`)

`main()` calls `run()`, which calls `runIO()`. It:

1. Loads configuration from environment variables via `config.LoadFromEnv()`.
2. Parses CLI flags. `--write` is not set, so write tools are withheld, and nothing under `.minig/` will be written.
3. The goal is not a slash command, and no `--workspace` was given, so `agent.ResolveWorkspace` picks the folder: a directory named in the prompt, else the nearest folder with a minig plan, else the current folder.
4. Creates an `llama.cpp` HTTP client (`llamacpp.NewClientWithAuth`).
5. Calls `buildToolRegistry(cfg, false)`. Because `--write` is absent, only read-only tools are registered: `list_dir`, `read_range`, `search_text`, `file_info`, `glob_files`, `web_fetch`, `session_scratchpad`, and others.
6. Creates the `Engine` with this registry and an `Observer` (the terminal renderer).

### Stage 0 — Route (`internal/agent/session.go`)

The goal is not `/agentmd` or `/compact`. `e.history()` returns nil because writes are off, so there is nothing to continue and nothing to relate to: the route is `new`, and no model call was needed to decide it. The terminal prints `[plan] session: new task`.

### Questions about stored data (`internal/agent/dataquery.go`)

Before evidence and planning, `answerFromDatabase` reads the live database structure and asks the model whether the answer is in it. If so, the model chooses the lookups. Go generates and runs the GraphQL requests, joins the rows, and fills the result tables. Details are in [`technical.md`](./technical.md), section 5.1.5. A login problem goes to `investigateSignIn` instead (section 5.1.6).

### Stage 1 — Evidence (`internal/agent/evidence.go`)

`gatherEvidence` reads the repo rules (`AGENTS.md`, else the head of `README.md`), takes search terms from the goal ("Go", "source", "files"), and scans the workspace for matching file names, definitions, and mentions. There is no quoted error, so there is no web search. The result is the `EVIDENCE_SUMMARY` block, and the terminal prints a line such as `[plan] evidence: rules from README.md; 2 relevant file(s): …`.

> **With writes on**, new requests first go through `deepplan.go` (analyse and research; for a change or project, also ground, draft, validate, and review). See `docs/technical.md` 5.1.4. This example is a read-only run.

### Stage 2 — Plan (`internal/agent/planner.go → planFirst`)

`engine.Run()` calls `planFirst()`. The planner sends **two messages** to the LLM:

- **System**: the fixed-prompt instructions ("restate the request on its own terms…"), then "Plan only the next 3 actions. Each action is one tool call… Each task names its exact target… done_when is what that step's own output must show…", then the tool names.
- **User**: the runtime header (`[RUNTIME: tasks_remaining=40/40 | tokens_remaining=262144/262144 | write=false]`), the working directory, a project snapshot, the `EVIDENCE_SUMMARY`, and `Goal: How many Go source files are in this repo?`

The LLM returns something like:
```json
{
  "fixed": {"goal": "count the .go files in the repository", "type": "question",
            "done_when": "the number of .go files is stated", "constraints": [], "missing": []},
  "more": false,
  "tasks": [
    {
      "id": "t1",
      "goal": "List all files in the workspace root",
      "done_when": "we can count the .go files",
      "depends_on": [],
      "tools": ["list_dir"]
    }
  ]
}
```

`parseFixedPrompt()` keeps the restatement, and the terminal prints `[plan] understood as (question): count the .go files … — done when …`. `parsePlanJSON()` validates the tasks: checks every tool name against the registry's `Names()`, deduplicates IDs, and strips unknown tools. `splitAtomic()` turns a task with several tools into a chain of one-tool steps — here there is one, so nothing changes. `dropUnaskedWork`, `bindEditTools`, and `defaultDoneWhen` have nothing to correct. `orderDAG()` runs a topological sort on the dependency graph (Kahn's algorithm). With a single node, it trivially returns `[t1]`.

Because the type is `question`, this run is not step-checked and gets no end-to-end verify step: those apply to requests that change something.

Token cost so far: a few thousand tokens, most of it the project snapshot and the evidence.

### Stage 3 — Execute (`internal/agent/engine.go → executeMicroTask`)

The engine emits `EventPlanReady` (the terminal prints `[plan] decomposed into 1 micro-task(s)`), then starts task `t1`.

`ledger.StartTask("t1")` increments `tasksStarted` and returns a `TaskBudget`. The engine emits `EventTaskStart`.

Inside `executeMicroTask` the loop begins:

**Step 1:**
- `tb.NextStep()` increments the step counter (limit: 16).
- `bound = ["list_dir"]`. `e.tools.Specs(["list_dir"])` returns exactly one tool schema — just the `list_dir` JSON object. The LLM never sees the other 20+ tool schemas.
- A fresh prompt is built by `renderTaskPrompt()`:
  ```
  current_goal: How many Go source files are in this repo?
  active_task: [t1] List all files in the workspace root
  done_when: we can count the .go files
  bound_tools: list_dir
  completed_steps:
  - none
  ```
- The system prompt is the constant `workerSystemPrompt`: *"Execute only the active task. Call at most one bound tool, then stop. Finish with JSON only: `{status, summary, artifact}`"*
- LLM responds with a tool call: `list_dir({"path": ".", "limit": 200})`.

The engine emits `EventToolCall`, then calls `registry.Execute(ctx, ["list_dir"], "list_dir", args)`.

`Registry.Execute()`:
1. Checks "list_dir" is in the allowed set.
2. Wraps the call in a `context.WithTimeout` (the tool timeout, default 10s).
3. Calls `listDirTool.Execute()`, which calls `os.ReadDir`, filters `.git` and symlinks, and returns a sorted text list.
4. Truncates to `maxOutputBytes` (default 8 KiB).

The result (`README.md (4KB)\ncmd/\ninternal/\n...`) is emitted as `EventToolResult` and becomes `observation`.

**Step 2:**
- Same fresh prompt structure, but now `last_observation:` is filled with the directory listing.
- The LLM now has enough to count. It does not call a tool. It replies:
  ```json
  {"status": "ok", "summary": "There are 23 Go source files across cmd/ and internal/.", "artifact": ""}
  ```
- `classifyAnswer()` parses this JSON, validates it against `taskContractSchema`, and returns `status="ok"`.
- The loop exits. `TaskResult` is recorded.

The planner said `more: false`, so the loop reaches the completion check. `requiredEvidence` finds nothing missing, and `outcomeGap` (one short model call) confirms the result answers the request. Since there is only one task, `engine.Run()` skips synthesis and returns the `TaskResult.Output` directly as the final answer.

### Stage 6 — Render

The `ui.Renderer` prints:
```
[plan] session: new task
[plan] evidence: rules from README.md; …
[plan] understood as (question): count the .go files in the repository — done when the number of .go files is stated
[plan] decomposed into 1 micro-task(s)
[1/1 t1] List all files in the workspace root
  -> tool list_dir({"path":"."})
[1/1 t1] done (run tokens: …, remaining: …)
```
Final answer to stdout:
```
There are 23 Go source files across cmd/ and internal/.
```

**Total LLM calls: about 4** (1 planning call that also restates the request, 2 worker turns, 1 completion check). A real question run on a 9B model (the shipping fee for an order of exactly $50 in a small Go project) took 3 steps and 12,007 tokens, and answered `$0.00` from the code.

---

## Example 2 — Write with Self-Correction

```
minig --write "Add a TODO comment at the top of internal/budget/budget.go"
```

### What changes from Example 1

**Boot**: `--write` sets `cfg.AllowWrite = true`. `buildToolRegistry` now also registers `write_file`, `edit_file`, `append_file`, `delete_file`, `create_file`, `workspace_terminal`.

**Plan**: The planner's tool index now includes write tools. The LLM produces:
```json
{
  "tasks": [
    {"id": "t1", "goal": "Read the top of budget.go", "tools": ["read_range"], "depends_on": []},
    {"id": "t2", "goal": "Insert TODO comment at top of budget.go", "tools": ["edit_file"], "depends_on": ["t1"]}
  ]
}
```

`splitAtomic()` sees each task already has one tool — no splitting needed. `orderDAG()` returns `[t1, t2]`.

**Execute t1 (`read_range`):**
The worker calls `read_range({"path": "internal/budget/budget.go", "start_line": 1, "max_lines": 10})`. It sees the exact lines and indentation. Output becomes the artifact passed to t2.

**Execute t2 (`edit_file`) — with self-correction:**

`dependencyArtifacts()` injects t1's output into t2's prompt under `relevant_artifacts:` so the model can see the exact whitespace.

The LLM calls:
```json
edit_file({
  "path": "internal/budget/budget.go",
  "old_text": "package budget",
  "new_text": "// TODO: add retry logic\npackage budget"
})
```

Inside `editFileTool.Execute()`:
1. `strings.Count(content, "package budget")` → finds exactly 1 match.
2. `strings.Replace()` swaps it in.
3. Returns `"edited internal/budget/budget.go (replaced 1 line(s) with 2 line(s))"`.

If the model had used wrong indentation and the match count returned 0, `findEditMismatchDiagnostic()` runs a fuzzy line scan and returns a diagnostic like:
```
DIAGNOSTIC: similar content found near line 1 (whitespace mismatch suspected). Inspect with read_range around line 1 before editing.
```
This becomes the `observation` for the next step. `formatToolErrorDiagnostic()` in `engine.go` wraps it in `RECOVERY GUIDANCE:`, the model calls `read_range`, sees the real text, and retries `edit_file` with the corrected `old_text`.

### What Stage 3 adds to this run

"Add a TODO comment" is worded as a change, so the run is step-checked (`verifySteps`):

- **The edit step sees the file.** `editTargets` puts the current content of `internal/budget/budget.go` into t2's prompt, so the model copies `old_text` from the real file instead of recalling it.
- **The edit is checked like an editor save.** After t2, `editGuard` runs `go test -run '^$'` on `./internal/budget`. If the comment broke the package (say, it landed inside a string), the step is marked `done_when not met: the edit broke the file: …` even though `edit_file` itself succeeded.
- **A real error is fixed, then the step reruns.** That compile error is a real error signal, so `fixAndRetry` inserts a fix step (the exact error line, the lines it names, the file as it is now, and a web search), then reruns t2. At most two rounds.
- **A wrong `old_text` is just retried.** If `edit_file` failed because `old_text` was not in the file, that is tool misuse: the step is retried with the file, and no fix step is planned.
- **Done means changed and checked.** The end-to-end verify step forces the build and test commands the request names or implies (`checkCommands`: `make test` when the Makefile has a test target, else `go test ./...`). Because a `.go` file changed, the Verifier then runs `go build ./... && go test ./...`. The answer may not claim a change that no step made.

---

## Example 3 — The Full Complex Prompt

```
minig --write \
  "I have api docs running live at http://localhost:7500/blue_admin/docs/doc.json
   Build me a complete UI/UX for the services —
   responsive (mobile/tablet/laptop/desktop) using Tailwind, React Query, shadcn UI, Vite."
```

> **Current routing.** A write-enabled request that asks to build a UI and names an OpenAPI URL now goes to the UI build loop (`wantsAuthorLoop` → `runAuthorUntilDone`, `internal/agent/author.go`), not to the generic micro-task loop. That loop:
>
> 1. downloads the spec to `spec/doc.json` with `curl`;
> 2. analyzes it and asks the model for a milestone plan, saved in `.minig/plan.json`;
> 3. for each milestone, has the model expand it into steps, write each file whole (with the API contracts and the exports of its dependencies), and run commands;
> 4. gates each milestone with a TypeScript check, and has the model repair the files with errors;
> 5. runs the release checks at the end.
>
> Each pass gets a fresh budget. Passes repeat until the plan is finished or you cancel (`session/cancel` in the IDE, Ctrl-C in the terminal); `MINIG_MAX_AUTHOR_PASSES` caps them. The prompts and replies are kept in `.minig/log/`.
>
> The walkthrough below shows how the generic loop handles a large request. The same mechanisms (one tool per step, scratchpad pages, artifacts between steps) apply to any multi-file task that is not a UI build from a spec.

Here is every stage in detail.

### Stage 1 — Boot

Same as before, except:
- `cfg.AllowWrite = true`
- All tools registered including `write_file`, `edit_file`, `append_file`, `workspace_terminal`, and `web_fetch`.
- `maxMicroTasks = 40` (default), `totalRunTokens = 262144`.

### Stage 2 — Plan

The planner sends the goal (now a ~100-token paragraph) plus the full tool index to the LLM. The LLM returns something like:

```json
{
  "tasks": [
    {
      "id": "t1",
      "goal": "Fetch the OpenAPI spec from http://localhost:7500/blue_admin/docs/doc.json",
      "done_when": "all API routes and models are known",
      "depends_on": [],
      "tools": ["web_fetch"]
    },
    {
      "id": "t2",
      "goal": "Scaffold a Vite + React + Tailwind + shadcn project structure",
      "done_when": "package.json and vite.config.ts exist",
      "depends_on": ["t1"],
      "tools": ["write_file"]
    },
    {
      "id": "t3",
      "goal": "Write React Query client and API hooks for each service group",
      "done_when": "src/api/ directory contains typed hooks",
      "depends_on": ["t1"],
      "tools": ["write_file"]
    },
    {
      "id": "t4",
      "goal": "Build shadcn UI page components for each service",
      "done_when": "src/pages/ has one component per API tag",
      "depends_on": ["t2", "t3"],
      "tools": ["write_file"]
    },
    {
      "id": "t5",
      "goal": "Write responsive layout: sidebar, header, mobile drawer",
      "done_when": "src/components/Layout.tsx exists",
      "depends_on": ["t2"],
      "tools": ["write_file"]
    },
    {
      "id": "t6",
      "goal": "Wire routes in App.tsx and add Tailwind config",
      "done_when": "App.tsx imports all pages and routes are set",
      "depends_on": ["t4", "t5"],
      "tools": ["edit_file"]
    }
  ]
}
```

`splitAtomic()` sees all tasks already have exactly one tool. `orderDAG()` builds a dependency graph and runs Kahn's topological sort:

```
t1 ──► t2 ──► t4 ──► t6
  └──► t3 ──► t4
            t5 ──► t6
```

Execution order: `t1 → t2 → t3 → t5 → t4 → t6` (any valid topological order is accepted).

### Stage 3 — Execute t1 (`web_fetch`)

`web_fetch` is called with `{"url": "http://localhost:7500/blue_admin/docs/doc.json"}`.

Inside `webFetchTool.Execute()`:
1. `http.Get` fetches the JSON (up to 2MB, `specReadLimit`).
2. `summarizeAPISpec()` detects the OpenAPI keys `"openapi"` or `"swagger"` in the JSON.
3. It iterates over all `paths`, extracts method, path, tag, summary, and required query/path params.
4. Builds a compact text index sorted by tag, then path:
   ```
   API index: 47 operations, 12 models.
   Auth: POST /auth/login Login user; POST /auth/logout; GET /auth/me
   Products: GET /products List products [page,limit]; POST /products Create; GET /products/{id}; ...
   Orders: GET /orders [status*,user_id]; POST /orders; ...
   models: Category, Order, OrderItem, Product, User, ...
   ```
5. `RememberScratch(ctx, "api_index", index)` stores the full index in `session_scratchpad` so later tasks can retrieve individual sections without token cost.
6. Returns the first 6000 characters as the observation, with a note that the full index is in scratchpad key `"api_index"`.

The LLM for t1 receives this as its `last_observation` and responds:
```json
{"status": "ok", "summary": "Fetched API with 47 endpoints across Auth, Products, Orders, Users, Reports tags. Full index saved to scratchpad.", "artifact": "API has 5 service groups: Auth, Products, Orders, Users, Reports"}
```

The artifact (`"API has 5 service groups..."`) is now available to every downstream task via `dependencyArtifacts()`.

### Stage 3 — Execute t2 (`write_file` — scaffold)

The worker's prompt includes `relevant_artifacts:` with t1's artifact listing the service groups.

The LLM calls `write_file` with `{"path": "package.json", "content": "..."}`. Then in the next step calls `write_file` again for `vite.config.ts`, `tailwind.config.ts`, `tsconfig.json`, `index.html`. Each is a separate step inside t2's loop (up to `maxStepsPerTask = 16`).

Each call goes through `writeFileTool.Execute()`:
1. `ws.Resolve(path)` checks the path stays inside the workspace (via `internal/safety/safety.go`).
2. `os.MkdirAll(filepath.Dir(resolved), 0o755)` creates parent directories.
3. `os.WriteFile(resolved, content, 0o644)` writes the file.
4. Returns `"wrote N bytes to path"` as the observation.

When done, the LLM emits the status JSON: `{"status": "ok", "summary": "Scaffolded Vite project with package.json, vite.config.ts, tailwind.config.ts, tsconfig.json."}`.

### Stage 3 — Execute t3 (`write_file` — API hooks)

The prompt carries t1's artifact (the service group list). The LLM writes files like:

- `src/api/client.ts` — Axios base client, reads `VITE_API_BASE_URL`
- `src/api/auth.ts` — `useLogin`, `useLogout`, `useCurrentUser` hooks using `useQuery` / `useMutation`
- `src/api/products.ts` — `useProducts`, `useProduct`, `useCreateProduct` hooks
- `src/api/orders.ts` — etc.

If the LLM writes a file with incorrect path (e.g. `api/auth.ts` without the `src/` prefix), `ws.Resolve()` still accepts it since it is within the workspace. The file simply lands at the wrong path. In the next task, if `edit_file` tries to find `src/api/auth.ts` and fails, the diagnostic fires: `"File or path was not found. Use glob_files, list_dir, or search_text to locate the correct path before retrying."` The model then calls `list_dir`, sees the actual path, and corrects itself.

### Stage 3 — Execute t4 and t5 (`write_file` — pages and layout)

Same pattern. t4 produces one shadcn-based page component per API tag (e.g. `src/pages/Products.tsx`, `src/pages/Orders.tsx`). t5 produces `src/components/Layout.tsx` with:
- A sidebar with navigation links for each service group
- A mobile drawer (`<Sheet>` from shadcn) toggled by a hamburger button
- A header bar
- Tailwind responsive classes (`hidden md:block`, `md:flex`, etc.)

Each component is written via `write_file` in one step.

### Stage 3 — Execute t6 (`edit_file` — wire routes)

By now, `App.tsx` exists (written in t2 as an empty scaffold). t6 must add imports and `<Route>` entries.

The LLM calls:
```json
edit_file({
  "path": "src/App.tsx",
  "old_text": "// routes placeholder",
  "new_text": "import Products from './pages/Products';\nimport Orders from './pages/Orders';\n// ... etc\n<Route path='/products' element={<Products />} />\n<Route path='/orders' element={<Orders />} />"
})
```

`editFileTool.Execute()` finds `"// routes placeholder"` exactly once in `App.tsx` and replaces it.

### Stage 4 — Budget

After every LLM call, `ledger.RecordTokens()` accumulates usage. The `TaskBudget.NextStep()` check at the top of each loop iteration will return `ErrMaxTaskStepsExceeded` if any single task exceeds 16 steps. `ledger.RecordTokens()` returns `ErrRunTokenBudgetExceeded` if the entire run exceeds 262,144 tokens. Running out of micro-tasks (40) is not an error: the run stops, is marked `incomplete`, and names the step it stopped before.

For a 47-endpoint API, 6 tasks each consuming 2–5 LLM calls, total usage is roughly:
- Planning: ~600 tokens
- t1 fetch+summarize: ~800 tokens
- t2–t6 file writes: ~1,000–2,000 tokens per task

Well under the 262,144-token run budget. For very large APIs with 150+ endpoints, the scratchpad mechanism keeps token cost flat because later tasks retrieve specific sections from `session_scratchpad` rather than re-reading the full spec.

### Stage 5 — Synthesize (`engine.go → synthesize`)

With 6 results, minig calls `synthesize()`. It builds a summary of all task outputs:

```
User Goal: Build complete UI/UX...
Completed Micro-Task Results:
- [t1] Fetch OpenAPI spec => Fetched API with 47 endpoints...
- [t2] Scaffold Vite project => Scaffolded package.json, vite.config.ts...
- [t3] Write API hooks => Created src/api/client.ts, auth.ts, products.ts, orders.ts, users.ts, reports.ts
- [t4] Build page components => Created 5 pages in src/pages/
- [t5] Write responsive layout => Created src/components/Layout.tsx with sidebar and mobile drawer
- [t6] Wire routes => Updated App.tsx with all routes and imports
```

The LLM synthesizes this into one paragraph explaining what was built. If the token budget is tight, `assembleFallbackAnswer()` joins the task outputs directly without an extra LLM call.

### Stage 6 — Render

```
[plan] decomposed into 6 micro-task(s)
[1/6 t1] Fetch the OpenAPI spec from http://localhost:7500/blue_admin/docs/doc.json
  -> tool web_fetch({"url":"http://localhost:7500/blue_admin/docs/doc.json"})
[1/6 t1] done (run tokens: 1420, remaining: 31348)
[2/6 t2] Scaffold a Vite + React + Tailwind + shadcn project structure
  -> tool write_file({"path":"package.json",...})
...
[synth] synthesizing micro-task results

Built a full Vite + React + Tailwind + shadcn UI frontend for 47 API endpoints across
5 service groups (Auth, Products, Orders, Users, Reports). Responsive layout with sidebar
navigation and mobile drawer. React Query hooks in src/api/. Page components in src/pages/.
Run `npm install && npm run dev` to start.
```

---

## Example 4 — Fix the Build, With Verified Steps (a real run)

This is a real run with a 9B model (Qwythos-9B, Q4) on a small Go project whose `internal/cart/cart.go` calls a `shippingFee` function that does not exist. The repository has an `AGENTS.md` written by `/agentmd`. The log lines are from that run. It used a build from early in this feature's development, so the notes below also say what the current build adds.

```
minig --write "fix the build: go build ./... fails with internal/cart/cart.go:16:15: undefined: shippingFee. Shipping rules are in the README; make the tests pass"
```

### Stage 0 — Route

`.minig/history.json` holds no unfinished task, the prompt does not start with `continue`, and it names no file an earlier task changed. Route: `new`.

```
[plan] session: new task
```

### Stage 1 — Evidence

- `repoConventions` reads `AGENTS.md`.
- `searchCodebase` finds the files the request is about, and `relatedTests` adds the test file next to them.
- `quotedError` sees a Go compiler error in the request (`codeError`), cuts it at the sentence end, and searches the web for it.

```
[plan] evidence: rules from AGENTS.md; 4 relevant file(s): README.md, internal/cart/cart.go, AGENTS.md, internal/cart/cart_test.go; web search for "undefined: shippingFee"
```

### Stage 2 — Fixed prompt and plan

`planFirst` returns the restatement and three tasks. "fix the build" matches `imperativeChange`, so the run is treated as a change even if the model had labelled it a question. `verifySteps` is on.

```
[plan] understood as (coding): fix the build: … — done when go build ./... succeeds and all tests pass — assuming the exact implementation …
[plan] decomposed into 3 micro-task(s)
```

### Stage 3 — Execute, check, verify

```
[1/3 t1] read internal/cart/cart.go to see the current code and confirm the missing function
  -> tool read_range({"path":"internal/cart/cart.go"})
[2/3 t2] read internal/cart/cart_test.go to understand the expected behavior of shippingFee
  -> tool read_range({"path":"internal/cart/cart_test.go"})
[3/3 t3] edit internal/cart/cart.go to define shippingFee(sum) returning 0 if sum>=50 else 4.99
  -> tool edit_file({"path":"internal/cart/cart.go","old_text":"package cart\n\n// Item is one …", …})
```

- t1 and t2 are reads, and they met their `done_when`.
- t3 is an edit, and its `old_text` matched on the first try. In the current build, an edit step also gets the file as it is now (`editTargets`), and after the edit `editGuard` compiles the package (`go test -count=1 -run '^$' ./internal/cart`).
- The planner had nothing more, and something changed. The request names `go build ./...` and asks for passing tests, so `verifyTask` forces `checkCommands`: `go build ./...` from the request, plus `make test` because the Makefile has a test target.

```
[plan] end-to-end verification of the success criteria
[4/4 verify1] End-to-end verification. … The check command `go build ./... && make test` runs first; judge its output.
  -> tool workspace_terminal({"command":"go build ./... && make test", …})
[plan] verifier: confirming changes before done
[0/0 verify] Verifier: run go build ./... && go test ./...
[synth] synthesizing micro-task results
```

A `.go` file changed and `go.mod` exists, so the Verifier runs `go build ./... && go test ./...` itself, and the judge confirms from that output. The completion check finds nothing missing: a file changed, no test was requested, the checks passed.

```
The build and tests now pass. `go build ./...` succeeds and `go test ./...` reports `ok` for the `internal/cart` package.

Assumptions made: the exact implementation of shippingFee (threshold $50, free shipping, else $4.99)

[stats] tasks=5/4 tools=5 prompt_tok=11874 completion_tok=876 total_tok=12750 remaining_tok=249394
```

Five steps and 12,750 tokens. Earlier builds took 35k–114k tokens on the same request.

### If t3 had broken the build

`editGuard` would have marked t3 `done_when not met: the edit broke the file: cart.go:17: …`. That is a real error, so `fixAndRetry` would insert two steps. The first is a fix step whose `failure_evidence` holds the compiler line, the lines around `cart.go:17`, the file as it is now, and a web search. The second reruns t3. After two rounds without success, the step is split and the remaining steps are re-planned. The final answer would then say `Completion check: NOT met` with what is missing, never "fixed".

---

## Example 5 — Follow-Up, Continue, and the Honest Report

**Follow-up.** After Example 4, a prompt starting `now also add a test …` is matched against the history. A prompt counts as a follow-up when it names a file an earlier task changed (`fileOverlap`), or when back-referencing wording (`refersBack`) or shared keywords (`wordOverlap`) are confirmed by the model. This one was routed as a follow-up:

```
[plan] session: follow-up of task-… (fix the build: go build ./... fails with …); starting from its COMPACT_CONTEXT
[plan] evidence: prior context attached; rules from AGENTS.md; 5 relevant file(s): internal/cart/cart.go, internal/cart/cart_test.go, AGENTS.md, cmd/shop/main.go
[plan] understood as (coding): add a test for an empty cart to internal/cart/cart_test.go — done when the test file includes a new test function for an empty cart and the test suite passes
```

The planner sees the earlier task's changed files, decisions, and open issues without rereading the transcript. Because the request asks for a test (`asksForTest`), the run is not done until a `_test.go` file changes. The end-to-end verify step waits until it does.

**Continue.** If the run stops at the step limit, the record in `.minig/history.json` keeps every step with its status. Sending `continue` reactivates that task. `resumeTasks` starts at the first step that is not done, and the finished steps' results come back as evidence marked `met (earlier run)`.

**The honest report.** On a harder request (add a Discount field to the cart, plus a test), the 9B model wrote the field and the discount logic and added a test. The test's expected value forgot the shipping fee, and the model could not correct it within the 40 steps. The run ended `incomplete` with `Completion check: NOT met` and named the bad expectation, instead of claiming success. The gates cannot make a small model write a correct test. They make sure the report says when it did not.

---

## The Key Mechanisms — Where to Find Them in the Code

| Mechanism | File | What it does |
|---|---|---|
| Config and flag parsing | `cmd/minig/main.go` | Maps env vars and CLI flags onto `config.Config`. `buildToolRegistry` gates write tools behind `AllowWrite`. Static slash commands are answered here. |
| Slash commands | `internal/command/command.go` | Command list, help, static answers. `NeedsEngine` sends `/agentmd` and `/compact` to the engine. |
| Session history and routing | `internal/agent/session.go → routeSession` | `.minig/history.json`; continue / related / new; `COMPACT_CONTEXT`; `/compact`. |
| AGENTS.md | `internal/agent/agentmd.go → agentMDCommand` | Repo facts → model draft → ungrounded commands and paths repaired once, then dropped. |
| Evidence | `internal/agent/evidence.go → gatherEvidence` | `EVIDENCE_SUMMARY`: prior context, conventions, ranked file hits, tests, entry points, web search for a quoted error. |
| Fixed prompt | `internal/agent/stages.go → FixedPrompt` | The restatement every later prompt plans from. `imperativeChange` keeps change requests actionable. |
| Budget ledger | `internal/budget/budget.go` | `Ledger` tracks run-wide tokens. `TaskBudget` tracks per-task steps. Both use mutexes so a future concurrent executor would be safe. |
| Deep planning | `internal/agent/deepplan.go`, `blueprint.go`, `planschema.go` | Writes on: requirements, research, facts, and a plan that must pass validation before anything is written |
| Project build | `internal/agent/buildplan.go` | Writes the planned files, runs setup, starts the program, observes every check, and repairs failures |
| Planning | `internal/agent/planner.go → planFirst / planWith` | Sends a minimal prompt (no tool schemas, just a one-line index) plus the runtime header, snapshot, and evidence. Parses JSON with `extractJSONObject` (handles markdown fences). `splitAtomic` makes one-tool steps; `dropUnaskedWork`, `bindEditTools`, `defaultDoneWhen` correct the plan; `orderDAG` topological sort. |
| Task prompt construction | `internal/agent/state.go → renderTaskPrompt` | Builds a fresh prompt every step from scratch. No chat history is carried. Only the `last_observation` from the previous tool call is included. `dependencyArtifacts` injects the artifact of each declared dependency; `failure_evidence` carries a fix step's error report. |
| Edit file view | `internal/agent/stepcheck.go → editTargets` | Puts the current content (or a window) of the file an edit step changes into its prompt. |
| Micro-task execution loop | `internal/agent/engine.go → executeMicroTask` | The inner `for` loop. Each iteration: build prompt → LLM call → parse tool call → execute tool → store result as observation. Breaks when LLM returns no tool call. |
| Tool scoping | `internal/tool/tool.go → Registry.Specs` | Called with the task's specific tool list. Returns only those schemas. The LLM never sees unrelated tools. |
| Tool execution | `internal/tool/tool.go → Registry.Execute` | Enforces allowlist, timeout (`context.WithTimeout`), and byte cap (`textutil.TruncateBytes`). |
| OpenAPI parsing | `internal/tool/builtin/webfetch.go → summarizeAPISpec` | Detects `"openapi"` or `"swagger"` keys. Builds a compact sorted index. Stores full index in scratchpad. Returns a 6KB preview. |
| File editing | `internal/tool/builtin/builtin.go → editFileTool` | `strings.Count` for exact-match validation. `findEditMismatchDiagnostic` for fuzzy near-line detection when match count is 0. |
| Error self-correction | `internal/agent/engine.go → formatToolErrorDiagnostic` | Classifies error type (edit mismatch, file not found, SQL error) and returns a targeted recovery hint. This becomes the `observation` on the next step. |
| Step check | `internal/agent/stepcheck.go → checkStep` | Checks a change request's step against its `done_when`: tool errors, `editGuard` (compile/parse), exit-0 checks, then a judge call. |
| Fix, then retry | `internal/agent/stepcheck.go → fixAndRetry` | Real error → fix step with `failureReport`, then a rerun with the last command (≤2 rounds). Tool or command misuse → plain retry with the file or the project's commands. |
| Task failure recovery | `internal/agent/engine.go → recoverFailedTask` | If a task fails and its artifact is a tool name, inserts a new micro-task bound to that tool. If not, calls `decomposeStep` to split the failed task into ≤3 smaller ones. `replanRest` re-plans the remaining steps after that. |
| Completion gates | `internal/agent/engine.go → Run`, `stepcheck.go` | `madeChange`/`noChangeGap`, `asksForTest`/`noTestGap`, `verifyTask` with `checkCommands`, `unbackedClaims`, `ungroundedPaths`; the Verifier in `verify.go`. |
| Synthesis | `internal/agent/engine.go → synthesize` | Falls back to `assembleFallbackAnswer` if the token budget is too tight for another LLM call. |
| Scratchpad | `internal/tool/builtin/scratchpad.go` | In-memory key/value store per run. Used by `web_fetch` to stash large API indexes. Cleaned up at the end of `engine.Run`. |
| Safety / path containment | `internal/safety/safety.go` | `ws.Resolve` and `ws.ResolveExisting` reject any path that escapes the workspace root via `..` traversal or symlinks. |

---

## Token Cost at Each Complexity Level

Measured with a 9B model on a small Go project:

| Run | Steps | Total tokens |
|---|---|---|
| Question answered from the code (the shipping fee at exactly $50) | 3 | 12,007 |
| Fix a build error, verified with `go build ./... && make test` and the Verifier (Example 4) | 5 | 12,750 |
| The same fix request on earlier builds (model guessed `old_text`, misread the request as a question) | 10–24 | 35,017–114,193 |

The planning call is the largest single prompt (project snapshot, evidence, and tool index: roughly 2,000–3,000 tokens). Each worker call sees the task prompt, one tool schema, and the last observation. An edit step also carries the file it edits, and a fix step carries up to 4 KB of failure evidence, so those prompts are larger. Every prompt stays inside the 16K task window.

---

## The Scratchpad Flow for the OpenAPI Prompt (Detailed)

```
t1: web_fetch fetches doc.json (up to 2MB)
        │
        │  summarizeAPISpec() builds compact index string
        │
        ├─► RememberScratch(ctx, "api_index", fullIndex)  ← stored in memory
        │
        └─► returns preview (≤6KB) as observation
                │
t2: prompt includes t1 artifact ("5 service groups: Auth, Products, ...")
    worker writes scaffold files, does NOT need the full spec
                │
t3: prompt includes t1 artifact
    worker calls session_scratchpad(operation=get, key="api_index")
    to retrieve the full endpoint list when writing typed hooks
                │
t4–t6: same pattern — each task retrieves only what it needs
```

The full 2MB JSON spec is fetched once and never re-sent to the LLM. The index (a few KB) is stored in the Go process's memory. Each subsequent task requests it via a tool call that costs ~20 tokens rather than re-fetching or re-including thousands of tokens of raw JSON.
