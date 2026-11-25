# Inside the Hood — What Happens When You Give minig a Prompt

This document traces the full journey from a user prompt to a final answer, grounded in the actual Go source. It starts with the simplest possible prompt and builds up to a complex, multi-tool run like fetching a live OpenAPI spec and generating a full frontend codebase.

---

## The Six Stages (always the same, regardless of prompt complexity)

```
Your prompt
    │
    ▼
1. BOOT         cmd/minig/main.go          Parse flags, load config, build tool registry
    │
    ▼
2. PLAN         internal/agent/planner.go  LLM splits the goal into a DAG of micro-tasks
    │
    ▼
3. EXECUTE      internal/agent/engine.go   Run each micro-task in its own isolated context
    │   (loop)       ┌─────────────────────────────────────────────────────┐
    │                │  a. Build a fresh prompt (no history carried over)   │
    │                │  b. LLM picks one tool and calls it                  │
    │                │  c. Tool runs, result becomes next observation        │
    │                │  d. Repeat until LLM emits a JSON status object       │
    │                └─────────────────────────────────────────────────────┘
    │
    ▼
4. BUDGET       internal/budget/budget.go  Hard-stop if tokens or steps are exhausted
    │
    ▼
5. SYNTHESIZE   internal/agent/engine.go   Combine all micro-task outputs into one answer
    │
    ▼
6. RENDER       internal/ui/ui.go          Stream progress to stderr, final answer to stdout
```

---

## Example 1 — Simple Read-Only Prompt

```
minig "How many Go source files are in this repo?"
```

### Stage 1 — Boot (`cmd/minig/main.go`)

`main()` calls `run()`, which calls `runIO()`. It:

1. Loads configuration from environment variables via `config.LoadFromEnv()`.
2. Parses CLI flags. `--write` is not set, so write tools are withheld.
3. Creates an `llama.cpp` HTTP client (`llamacpp.NewClientWithAuth`).
4. Calls `buildToolRegistry(cfg, false)`. Because `--write` is absent, only read-only tools are registered: `list_dir`, `read_range`, `search_text`, `file_info`, `glob_files`, `web_fetch`, `session_scratchpad`, and others.
5. Creates the `Engine` with this registry and an `Observer` (the terminal renderer).

### Stage 2 — Plan (`internal/agent/planner.go → decompose`)

`engine.Run()` calls `decompose()`. The planner sends **two messages** to the LLM:

- **System**: "Split the goal into single-action tasks. Each task uses one tool. Return JSON only. Pick tool names only from this index: `list_dir: List files…`, `search_text: Search…`, …"
- **User**: "Goal: How many Go source files are in this repo?"

The LLM returns something like:
```json
{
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

`parsePlanJSON()` validates this: checks every tool name against the registry's `Names()`, deduplicates IDs, and strips unknown tools. `splitAtomic()` enforces that no task has more than 3 tools — here there is one, so nothing changes. `orderDAG()` runs a topological sort on the dependency graph (Kahn's algorithm). With a single node, it trivially returns `[t1]`.

Token cost so far: ~400 prompt + ~50 completion.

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
2. Wraps the call in a `context.WithTimeout` (default 30s).
3. Calls `listDirTool.Execute()`, which calls `os.ReadDir`, filters `.git` and symlinks, and returns a sorted text list.
4. Truncates to `maxOutputBytes` (default 128KB).

The result (`README.md (4KB)\ncmd/\ninternal/\n...`) is emitted as `EventToolResult` and becomes `observation`.

**Step 2:**
- Same fresh prompt structure, but now `last_observation:` is filled with the directory listing.
- The LLM now has enough to count. It does not call a tool. It replies:
  ```json
  {"status": "ok", "summary": "There are 23 Go source files across cmd/ and internal/.", "artifact": ""}
  ```
- `classifyAnswer()` parses this JSON, validates it against `taskContractSchema`, and returns `status="ok"`.
- The loop exits. `TaskResult` is recorded.

Since there is only one task, `engine.Run()` skips synthesis and returns the `TaskResult.Output` directly as the final answer.

### Stage 6 — Render

The `ui.Renderer` prints:
```
[plan] decomposed into 1 micro-task(s)
[1/1 t1] List all files in the workspace root
  -> tool list_dir({"path":"."})
[1/1 t1] done (run tokens: 850, remaining: 31918)
```
Final answer to stdout:
```
There are 23 Go source files across cmd/ and internal/.
```

**Total LLM calls: 2** (1 planning + 1 worker step). **Total tokens: ~850.**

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

---

## Example 3 — The Full Complex Prompt

```
minig --write \
  "I have api docs running live at http://localhost:7500/blue_admin/docs/doc.json
   Build me a complete UI/UX for the services —
   responsive (mobile/tablet/laptop/desktop) using Tailwind, React Query, shadcn UI, Vite."
```

This is where minig's architecture really earns its keep. Here is every stage in detail.

### Stage 1 — Boot

Same as before, except:
- `cfg.AllowWrite = true`
- All tools registered including `write_file`, `edit_file`, `append_file`, `workspace_terminal`, and `web_fetch`.
- `maxMicroTasks = 24` (default), `totalRunTokens = 32768`.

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

After every LLM call, `ledger.RecordTokens()` accumulates usage. The `TaskBudget.NextStep()` check at the top of each loop iteration will return `ErrMaxTaskStepsExceeded` if any single task exceeds 16 steps. `ledger.CheckPrompt()` returns `ErrRunTokenBudgetExceeded` if the entire run exceeds 32,768 tokens.

For a 47-endpoint API, 6 tasks each consuming 2–5 LLM calls, total usage is roughly:
- Planning: ~600 tokens
- t1 fetch+summarize: ~800 tokens
- t2–t6 file writes: ~1,000–2,000 tokens per task

Comfortably under 32K. For very large APIs with 150+ endpoints, the scratchpad mechanism keeps token cost flat because later tasks retrieve specific sections from `session_scratchpad` rather than re-reading the full spec.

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

## The Key Mechanisms — Where to Find Them in the Code

| Mechanism | File | What it does |
|---|---|---|
| Config and flag parsing | `cmd/minig/main.go` | Maps env vars and CLI flags onto `config.Config`. `buildToolRegistry` gates write tools behind `AllowWrite`. |
| Budget ledger | `internal/budget/budget.go` | `Ledger` tracks run-wide tokens. `TaskBudget` tracks per-task steps. Both use mutexes so a future concurrent executor would be safe. |
| Planning | `internal/agent/planner.go → decompose` | Sends a minimal prompt (no tool schemas, just a one-line index). Parses JSON with `extractJSONObject` (handles markdown fences). `splitAtomic` enforces the ≤3-tools-per-task rule. `orderDAG` topological sort. |
| Task prompt construction | `internal/agent/state.go → renderTaskPrompt` | Builds a fresh prompt every step from scratch. No chat history is carried. Only the `last_observation` from the previous tool call is included. `dependencyArtifacts` injects the artifact of each declared dependency. |
| Micro-task execution loop | `internal/agent/engine.go → executeMicroTask` | The inner `for` loop. Each iteration: build prompt → LLM call → parse tool call → execute tool → store result as observation. Breaks when LLM returns no tool call. |
| Tool scoping | `internal/tool/tool.go → Registry.Specs` | Called with the task's specific tool list. Returns only those schemas. The LLM never sees unrelated tools. |
| Tool execution | `internal/tool/tool.go → Registry.Execute` | Enforces allowlist, timeout (`context.WithTimeout`), and byte cap (`textutil.TruncateBytes`). |
| OpenAPI parsing | `internal/tool/builtin/webfetch.go → summarizeAPISpec` | Detects `"openapi"` or `"swagger"` keys. Builds a compact sorted index. Stores full index in scratchpad. Returns a 6KB preview. |
| File editing | `internal/tool/builtin/builtin.go → editFileTool` | `strings.Count` for exact-match validation. `findEditMismatchDiagnostic` for fuzzy near-line detection when match count is 0. |
| Error self-correction | `internal/agent/engine.go → formatToolErrorDiagnostic` | Classifies error type (edit mismatch, file not found, SQL error) and returns a targeted recovery hint. This becomes the `observation` on the next step. |
| Task failure recovery | `internal/agent/engine.go → recoverFailedTask` | If a task fails and its artifact is a tool name, inserts a new micro-task bound to that tool. If not, calls `decomposeStep` to split the failed task into ≤3 smaller ones. |
| Synthesis | `internal/agent/engine.go → synthesize` | Falls back to `assembleFallbackAnswer` if the token budget is too tight for another LLM call. |
| Scratchpad | `internal/tool/builtin/scratchpad.go` | In-memory key/value store per run. Used by `web_fetch` to stash large API indexes. Cleaned up at the end of `engine.Run`. |
| Safety / path containment | `internal/safety/safety.go` | `ws.Resolve` and `ws.ResolveExisting` reject any path that escapes the workspace root via `..` traversal or symlinks. |

---

## Token Cost at Each Complexity Level

| Prompt type | Planning calls | Worker LLM calls | Approx total tokens |
|---|---|---|---|
| Single read question | 1 | 1–2 | 500–1,200 |
| Single file edit | 1 | 2–4 (read + edit) | 1,500–3,000 |
| Multi-file refactor (5 tasks) | 1 | 10–20 | 8,000–15,000 |
| Full UI from OpenAPI (6 tasks) | 1 | 15–35 | 12,000–28,000 |

Each worker LLM call sees a context of only ~1,500–3,500 tokens (the task prompt + one tool schema + last observation). A 7B model at 4K context is never saturated.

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
