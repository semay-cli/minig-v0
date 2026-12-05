# minig — Local-First Micro-Task Coding Agent for 8 GB GPUs

> **minig** is an ultra-lean, local-first coding agent engine engineered specifically for quantized 7B–8B local LLMs running on consumer hardware with **8 GB VRAM** (e.g., NVIDIA RTX 3060/4060, AMD RX 7600, Apple Silicon unified memory).
>
> By breaking complex developer goals into a directed acyclic graph (DAG) of **atomic micro-tasks**, `minig` keeps each step to one tool schema. File, git, and PostgreSQL tools are built in. External MCP servers remain available for anything else.

---

## Why minig? The 8 GB Local LLM Reality

Most modern coding agents are designed for trillion-parameter cloud models with 128K+ token context windows. When forced onto quantized 7B/8B local models running on consumer 8 GB GPUs:

- **Context Degradation**: Small models rapidly hallucinate and lose instruction-following accuracy once context exceeds 4K–8K tokens.
- **Attention Overload**: Dumping 20+ tool definitions into a single prompt confuses 7B models, causing broken JSON, missing arguments, or invalid tool calls.
- **Runaway Latency**: Multi-turn conversation history balloons prompt processing time on local GPUs, slowing iteration to a crawl.
- **Error Cascades**: Small models struggle to recover from errors when buried under dozens of previous conversational turns.

### The minig Architecture:

| Problem on 8 GB GPUs | minig Solution | Impact |
|---|---|---|
| **Context Bloat** | **Micro-Decomposition**: Splits goals into a DAG of atomic tasks (e.g., *Find file* → *Inspect lines* → *Apply edit* → *Verify*). | Each task runs in a fresh, isolated ~2K–4K context window. |
| **Tool Confusion** | **One schema per step**: A step that names several tools is split into a chain. The prompt carries a one-line tool index; `get_tool_schema` loads a single parameter schema on demand. | A sub-7B model is not asked to choose among 20 JSON schemas. |
| **Silent Edits & Loops** | **Budget Ledger**: 40 steps per run, 16 tool turns per step, and a run-wide token cap (default 262,144). | Prevents infinite loops and runaway GPU memory consumption. |
| **False "done"** | **Verified steps**: every step of a change request is checked against its `done_when` with real output, and the run ends with the project's own build and tests. | A claim the tools do not back is reported as not met. |
| **Failing Edits** | **Fix, then retry**: a real error gets a fix step with the exact error, the lines it names, and the file; then the step reruns. Wrong `old_text` or a wrong command is retried with the file or the project's real commands. | The model repairs from evidence instead of guessing. |
| **Heavy Dependencies** | **Pure Go Standard Library**: No Python runtime, no Node.js orchestration frameworks, zero external dependencies. | Fast native binary (<15 MB), instant startup, zero configuration friction. |
| **Integration Needs** | **Dual Interface**: Runs as an interactive/scriptable CLI tool or an HTTP REST & SSE streaming API server. | Embeds into IDE extensions, terminals, web apps, and automated workflows. |

---

## Quick Start

### 1. Prerequisites

- **Go**: 1.22+ (tested with Go 1.24 / 1.27)
- **Local LLM Backend**: `llama.cpp` server (or Ollama / vLLM with OpenAI-compatible API)
- **Recommended 7B–8B GGUF Models**:
  - `Qwen2.5-Coder-7B-Instruct-Q4_K_M.gguf` (Outstanding tool-use and coding performance)
  - `Llama-3.1-8B-Instruct-Q4_K_M.gguf`
  - `DeepSeek-R1-Distill-Qwen-7B-Q4_K_M.gguf`

### 2. Start the Local LLM Backend (llama.cpp)

On an 8 GB GPU, launch `llama.cpp` with a 16K context allocation:

```bash
./llama-server \
  --model models/Qwen2.5-Coder-7B-Instruct-Q4_K_M.gguf \
  --ctx-size 16384 \
  --n-gpu-layers 33 \
  --host 127.0.0.1 \
  --port 8080
```

Verify connectivity:
```bash
minig --url http://127.0.0.1:8080 --health
# Output: healthy (http://127.0.0.1:8080)
```

### 3. Build & Install minig

```bash
git clone https://github.com/semay-cli/minig-v0.git
cd minig-v0
make build

# Optional: add to PATH
export PATH="$PWD/bin:$PATH"
```

### Or: use it as a Go package in your own repository

minig is also a library with no dependencies outside the Go standard library. Build the whole agent into your own binary, or mount its HTTP API in your own service:

```go
import "github.com/semay-cli/minig-v0"

func main() { minig.Main() } // minig serve / acp / mcp / "<goal>", unchanged
```

See [`docs/library.md`](./docs/library.md) for `minig.NewServer`, `minig.RunGoal`, and installing it behind a corporate proxy or with no network at all.

---

## Dual-Mode Runtime

The same binary is a local coding agent and a headless SRE service. Neither mode shells out to an external MCP server; the tools live in-process.

| Mode | Command | Workspace | Who calls it |
|---|---|---|---|
| Interactive coding | `minig "…"` or `minig acp` | `local` (project files, git, ripgrep) | Terminal, Zed, IntelliJ IDEA, VS Code |
| Headless automation | `minig serve --host 0.0.0.0 --port 8090` | `none` (no cwd, no `.git`) | Python alerting and log pipelines |

`minig acp` speaks Agent Client Protocol JSON-RPC on stdin/stdout. File reads, writes, and terminal commands are handed back to the IDE. Copy-paste configs for Zed (`~/.config/zed/settings.json`), JetBrains (`~/.jetbrains/acp.json`), and VS Code are in [`docs/ide-setup.md`](./docs/ide-setup.md) and [`configs/ide/`](./configs/ide/).

`minig serve` defaults to `workspace_mode=none`. `POST /v1/agent/run` accepts `prompt`, `context_data`, `allowed_tools`, `response_schema`, and `llm_config`. Per-request llama.cpp routing uses `X-LLM-Base-URL`, `X-LLM-API-Key`, and `X-LLM-Model` (or `llm_config` in the body), then the IDE environment (`LLAMA_CPP_URL`, `LLAMA_CPP_API_KEY`, `LLAMA_CPP_MODEL`), then `~/.config/minig/config.json`. Set `MINIG_API_KEY` to require a bearer token on the HTTP API, or set `KEYCLOAK_CERTIFICATE_URL`, `KEYCLOAK_ISSUER` and `KEYCLOAK_CLIENT_ID` to require Keycloak OAuth2 access tokens (as in db-introspect): the signature is checked against the realm's keys, then expiry, the exact issuer, the client (`aud` or `azp`) and an optional `KEYCLOAK_REQUIRED_ROLE`. `/v1/health` stays public. See the agent guide for details. Send the same `session_id` with each request to keep a conversation (plan, `yes`, `continue`) as in a Zed thread, and `workspace` to pick a project folder inside the server's workspace; `MINIG_CORS_ORIGINS` lets listed browser origins call the API directly. For a Next.js front end, see [docs/nextjs-frontend.md](docs/nextjs-frontend.md). Scratch work for `sandbox_python` goes to `/tmp/minig-run-<id>` and is removed before the response returns.

Keep llama.cpp on port 8080. Start minig's HTTP API on another port:

```bash
minig serve --host 0.0.0.0 --port 8090
python3 examples/python_sre_client.py --base-url http://127.0.0.1:8090
```

`minig mcp` serves the built-in tool registry over MCP stdio. The previous `--serve`, `--mcp`, and goal-argument CLI flags still work.

Tools that do not need a checkout: `observability_http`, `log_template_miner`, `sandbox_python`, `alert_dispatch`, `web_fetch`, `web_search`, `browser_check`, `doc_extract`, `session_scratchpad`, `think`, `plan`, `postgres`, `list_available_tools`, `get_tool_schema`. A local session also gets file, search, `git`, `git_insights`, `sql_analyze`, `log_analyze`, `sys_inspect`, and `graphql`. Writes (`create_file`, `write_file`, `edit_file`, `append_file`, `delete_file`, `mkdir`, `git add` / `commit` / `checkout`, `workspace_terminal`) are registered only with `--write`, or automatically for `minig acp` and `minig mcp`.

---

## CLI Coding Agent Usage

### Read-Only Exploration & Code Analysis
By default, `minig` runs in safe read-only mode (write tools are omitted from tool schemas):

```bash
minig "Summarize the routing and middleware architecture of this repository"
```

Live progress is streamed to `stderr`, and the final answer is rendered to `stdout`:
```
[plan] session: new task
[plan] evidence: 3 relevant file(s): internal/server/server.go, internal/server/middleware.go, cmd/minig/main.go
[plan] understood as (question): explain how routes and middleware are wired — done when each route and middleware is named with its file
[plan] decomposed into 3 micro-task(s)
[1/3 t1] List repository structure and locate router files
  -> tool list_dir({"path":"."})
[1/3 t1] done (run tokens: 1120, remaining: 31648)
[2/3 t2] Inspect routing logic in cmd/minig/main.go
  -> tool read_range({"path":"cmd/minig/main.go","start_line":1,"max_lines":80})
[2/3 t2] done (run tokens: 2450, remaining: 30318)
[3/3 t3] Verify middleware configuration
[3/3 t3] done (run tokens: 3200, remaining: 29568)
[synth] synthesizing micro-task results

The repository uses standard Go net/http routing in internal/server...
```

### Automated Code Modification (`--write`)
To allow the agent to create and modify files, pass `--write`:

```bash
minig --write "Add a GET /metrics endpoint to the HTTP server returning basic uptime"
```

A change request is checked step by step and ends with the project's own build and test commands. Nothing is committed unless the request says so. Send `minig --write continue` to resume an unfinished task.

### Structured JSON Mode (`--json`)
For programmatic consumption, CI/CD pipelines, or editor integration:

```bash
minig --json "Audit internal/safety for symlink handling vulnerabilities"
```

Returns a structured JSON document containing the overall answer, individual task results, token usage breakdown, and timings.

---

## HTTP REST & SSE Streaming API Server

Run `minig` as an HTTP daemon for IDE plugins (VS Code, JetBrains), web UIs, or external services:

`--serve` keeps the local workspace. Use a port other than the model server:

```bash
minig --serve --port 8090 --workspace /path/to/my/project
```

### Endpoints

| Method | Path | Content-Type | Description |
|---|---|---|---|
| `GET` | `/v1/health` | `application/json` | Health check for minig and llama.cpp |
| `GET` | `/v1/tools` | `application/json` | Built-in tools as MCP descriptors (`inputSchema`, annotations) |
| `POST` | `/v1/agent/run` | `application/json` | One agent run. Returns `run_id`, `structured_output`, `tool_trace` |
| `POST` | `/v1/agent/stream` | `text/event-stream` | SSE events: `plan`, `tool_start`, `tool_result`, `token`, `final`, `error` |
| `POST` | `/v1/triage` | `application/json` | Log window in, incident diagnosis object out |
| `POST` | `/v1/run` | `application/json` | Alias of `/v1/agent/run` |
| `POST` | `/v1/run/stream` | `text/event-stream` | Alias of the stream endpoint with the original event names |

### 1. Synchronous API Example (`POST /v1/run`)

```bash
curl -X POST http://localhost:8080/v1/run \
  -H "Content-Type: application/json" \
  -d '{
    "goal": "Review safety checks in internal/safety/safety.go",
    "max_tasks": 5,
    "total_tokens": 25000
  }'
```

Response:
```json
{
  "answer": "internal/safety/safety.go enforces strict workspace containment...",
  "tasks": [
    {
      "task": {
        "id": "t1",
        "goal": "Read safety.go implementation",
        "depends_on": [],
        "tools": ["read_range"]
      },
      "output": "safety.go defines Workspace struct with Resolve and ResolveExisting...",
      "tokens_used": 750,
      "tool_calls": 1
    }
  ],
  "stats": {
    "prompt_tokens": 1250,
    "completion_tokens": 340,
    "total_tokens": 1590,
    "remaining_tokens": 23410,
    "tasks_started": 1,
    "tasks_completed": 1,
    "tool_calls": 1
  },
  "planned": 1
}
```

### 2. Real-Time Streaming Example (`POST /v1/run/stream`)

Using Server-Sent Events (SSE), clients receive live execution events:

```bash
curl -N -X POST http://localhost:8080/v1/run/stream \
  -H "Content-Type: application/json" \
  -d '{"goal": "Find all unit tests in internal/agent"}'
```

Stream Output:
```
event: plan_ready
data: {"message":"decomposed into 2 micro-task(s)","task_total":2}

event: task_start
data: {"task_id":"t1","message":"Search for test files in internal/agent","task_index":1,"task_total":2}

event: tool_call
data: {"task_id":"t1","message":"list_dir({\"path\":\"internal/agent\"})"}

event: task_done
data: {"task_id":"t1","message":"Found engine_test.go","task_index":1,"task_total":2}

event: synthesizing
data: {"message":"synthesizing micro-task results","task_total":2}

event: done
data: {"answer":"Found 1 test file: internal/agent/engine_test.go covering DAG ordering and isolation.","stats":{"total_tokens":1850}}
```

---

## Git, PostgreSQL, and optional MCP servers

Git and PostgreSQL are built in. Pass `--write` before a commit or a mutating query.

```bash
minig --write "Show git status, then commit the README change with the message 'docs: describe one-tool steps'"
```

```bash
export MINIG_PG_DSN="postgres://dev:secret@127.0.0.1:5432/myapp?sslmode=disable"
minig "List the user tables and describe public.users"
```

`postgres` actions are `tables`, `describe`, `query`, and `explain`. `query` is read-only unless the call sets `allow_mutation` and writes are enabled. `DROP`, `ALTER`, `CREATE`, and `TRUNCATE` are refused. Connection fields on the tool override `MINIG_PG_DSN`, then `PGHOST`, `PGPORT`, `PGUSER`, `PGPASSWORD`, `PGDATABASE`, and `PGSSLMODE`. `MINIG_PG_ALLOW_WRITE=1` allows mutations on a headless `minig serve` that was not started with `--write`.

`git` actions are `status`, `diff`, `log`, `show`, `blame`, and `branch`. With writes: `add`, `commit`, and `checkout`. History rewrites and force-push are not provided.

External MCP is for tools minig does not ship. Discovered tools are namespaced `mcp__<server>__<tool>`.

### Extra servers

```bash
minig --mcp "docker=mcp-server-docker" \
      --write \
      "Restart the dev container if it is stopped"
```

### Combining several MCP servers

Repeat `--mcp` to attach more than one external server. Built-in `git` and `postgres` do not need an MCP process.

```bash
minig --mcp "docker=mcp-server-docker" \
      --mcp "browser=mcp-server-browser" \
      --write \
      "Restart the api container, then commit the updated compose file"
```

---

## Robust Error Fixing & Self-Correction

Inside one step, a small model retries the bound tool with the error, then the runtime narrows the work. (The fix-then-retry loop across steps is described in the next section, under Stage 3.)

1. `edit_file` returns a mismatch diagnostic. `read_range` prints `line|text`, so the next read shows the real indentation.
2. That diagnostic becomes `last_observation`. Earlier chat turns are discarded. The model may retry the same bound tool up to `max_retries` (default 2).
3. If it answers `{"status":"failed","summary":"...","artifact":"read_range"}`, the next step is bound only to `read_range`.
4. Otherwise the failed step is split once into at most three single-tool steps.

## Sessions, Evidence, and Verified Steps

Every run goes through four stages. Go collects facts, runs commands, and enforces the checks; the model plans and writes the code.

**Stage 0: slash commands and session routing.** Each run is recorded in `.minig/history.json`, updated after every step (this needs `--write`; ACP has writes on). A new prompt is routed one of three ways:
- `continue`, `keep going`, `next`: resumes the unfinished task from its first step that has not run.
- A follow-up of earlier work starts from that work's `COMPACT_CONTEXT`: its tasks, changed files, decisions, and open issues. A follow-up is detected when the prompt names a file an earlier task changed, or when the model confirms that wording such as "now also…" builds on an earlier task.
- An unrelated prompt starts fresh, and no model call is needed to decide that.

`/help`, `/tools`, `/status`, `/clear`, `/plan`, `/verify`, and `/resume` are answered in Go with no model call. Two commands run through the engine:
- `/agentmd` inspects the repository: layout, manifests, scripts, Makefile targets, CI steps, configs, tests, and commit style. The model writes or updates `AGENTS.md` from those facts. Any command or path the repository doesn't have is sent back once for repair, then removed.
- `/compact` saves `COMPACT_CONTEXT` for this session to `.minig/compact_context.md`.

**Questions about stored data.** You do not name a tool or a table: `can you give me the superuser details, like roles, groups and scopes` is enough. Before any web search or planning, Go reads the structure of the whole live database. The model then decides whether the answer is there. If it is:
- `find` searches the text columns, and the rest of the database when the chosen tables have no match. `related` follows the real foreign keys, including through groups. Other lookups filter, sort, count, and total.
- Every GraphQL request is generated from the service's own schema, and values are sent as variables.
- Go joins the rows, writes the headings, and fills the result tables. The model writes only the short summary and chooses the columns. The answer ends with its source tables and the GraphQL requests.
- Columns, tables, and JSON fields with names such as `password`, `token`, or `salt` are never shown to the model.

**Login problems.** A report such as `clerk cannot log in since 11:00, they get a 401. Why?` is investigated in a fixed order: the account (GraphQL), then logs, traces, and metrics (LGTM), then the code and its recent changes (GitLab).
- The model chooses each lookup, and Go runs it. Ids, paths, and commits must come from the report or from earlier results. Searches for the account's known identifiers or recognised personal data are not sent to GitLab.
- Findings cite stored result lines such as `E2.1`, and Go prints those lines. A cause is marked confirmed only when a log, trace, or metric line is cited. When the report names an account, request, or trace, that line must also be known to be about it, so another person's failure that looks the same is never called the cause.
- Every source is only read. Recognised secrets and personal data are masked. Sources that are missing or fail are listed under "Not checked".

Any other request continues as before.

**Stage 1: evidence before planning.** The planner gets an `EVIDENCE_SUMMARY`:
- the related prior context;
- the repo rules (`AGENTS.md`, else the README);
- the files and symbols the request names, ranked by file name, then definitions, then mentions, with nearby tests;
- the entry points;
- a web search for any program error quoted in the request.

**Deep planning (writes on).** With `--write` in `local` mode, every new request is planned before anything is written:
0. **API spec.** A Swagger or OpenAPI JSON spec pasted into the request, or at a local URL it names, is set aside and summarized: endpoints, schemas, and security. Your instruction stays the request, so put it before or after the spec. YAML specs are not read.
1. **Analyse.** The model sorts the request into `answer`, `change`, or `project`, and splits it into numbered requirements. Text labelled `Done When:` or `Constraints:` is kept word for word.
2. **Research.** The model's searches run and a relevant page is read for each when one can be. Hosts, ports, and names from your URLs are removed from each search. A project always does research.
3. **Ground.** Go adds the installed runtimes, whether the named port is free, and the columns of the live tables the model picks with `db_graphql`. It reads structure, never rows.
4. **Draft, validate, review.** The model returns the architecture, files, dependencies, setup, run command, and checks; a JSON schema fixes the shape. Go rejects plans that cannot work, such as a one-file service, a requirement without a check, a system-wide install, a circular import, or a wrong URL or port. Go fills in a Python project's environment itself: it creates `.venv` in the project folder, adds a package the request names (such as "the rich library") when the plan left it out, adds `requirements.txt` when packages are listed without one, installs that file into `.venv`, and calls `python`, `pip`, and servers from `.venv/bin`. A model review can ask for corrections. Planning allows up to 8 rounds without a valid plan, and at most 14 in all. If planning ends with only problems you may accept, such as one file over the limit or a requirement without a check, minig shows the plan with those problems and asks you. Reply "yes" to build it as it is, or say what to change and it is planned again with your change. Problems that make a plan unsafe still end the run: a refused command, a system-wide install, a package installed by name, or a file outside the project.

The plan is saved in `.minig/PLAN.md` and `.minig/blueprint.json`. **If no plan is approved, nothing is written.** The exceptions are the React UI build loop, which has its own milestone plan, and milestone replays, where the file you name is the plan.

A `change` then runs step by step with the approved plan in view. A `project` is built from the plan: one whole file per model call, each setup command as soon as its files exist, then the program is started and every check runs. A browser check reads the real console errors. Failures are repaired at their cause (at most 6 rounds) and all checks run again; a repair cannot change a check or add a package. If another program already uses the port, the run stops without touching it. `continue` resumes the saved plan. Once the plan is approved, the build runs to the end without asking again: a file or setup command that keeps failing is skipped and the rest is built, the answer lists what was skipped, "continue" tries those steps again and "move on" leaves them out. Setup never changes the database (no psql, migrations or GRANTs). Before that, a file that keeps failing is set aside until the others are written, and a module that only needs a setting from the environment (such as `DATABASE_URL`) passes its import check, with the setting named in the answer for you to set.

**Stage 2: micro-tasks.** For questions and changes, each task names its target and a `done_when` that its own output must show. Go makes these corrections to the plan:
- It fills in a `done_when` from the tool when the model leaves it vague.
- It rebinds an edit step that was given a non-editing tool.
- It drops commit, push, or deploy steps the request never asked for.
- It skips re-reading a file whose unchanged content is already in hand.

**Stage 3: execute, verify, fix.** For requests that change something, each step is checked against its `done_when`:
- A failed tool call fails the step.
- A runtime claim backed only by build output fails the step.
- An edited Go, JSON, or Python file must still compile or parse.
- A build or test command that exits 0 meets "passes" or "succeeds".
- Anything else goes to a short judge call that sees the tool output.

How a failure is handled depends on what went wrong:
- **Real error in the project:** gets a fix step. The fix step sees the exact error, the lines of the files the error points at, the current content of the file to edit, and a web search for the error. Then the original step runs again with the same command (two rounds), and only after that are the remaining steps planned again.
- **Wrong tool input** (`old_text` not in the file): the step is retried with the file as it is now.
- **Wrong command** (missing path, script, or make target): the step is retried with the project's real commands.

Done means all of these hold:
- A change request has actually changed something.
- A requested test exists in a test file.
- The project's own build and test commands have run: the end-to-end check forces the ones the request names or implies, and the Verifier builds the changed file types.
- The answer claims no change that no step made.

Files: `.minig/history.json` (tasks and steps), `.minig/active_task.md` (the current task and its evidence), `.minig/PLAN.md` and `.minig/blueprint.json` (the plan), `.minig/compact_context.md` (`/compact`), and `.minig/state.json` (milestones and the last Verifier verdict). All of them are written only with writes on in `local` mode. See [`docs/agent-guide.md`](./docs/agent-guide.md#31-sessions-slash-commands-and-the-minig-folder).

Debugging: `MINIG_DEBUG_PLAN=1` prints plans and judge verdicts. `MINIG_DEBUG_WORKER=1` prints worker replies, and `MINIG_DEBUG_WORKER=2` adds their prompts.

---

## Built-in Tools Reference

| Tool | Mode | What it does |
|---|---|---|
| `list_available_tools` | Read-only | Names and one-line descriptions. Optional `category`: `files`, `git`, `data`, `agent`, `compute`, `ops` |
| `get_tool_schema` | Read-only | Parameter schema and one example for a single `tool_name` |
| `think` | Read-only | Records a short reasoning note for this run. Does not change files |
| `plan` | Read-only | Session task list: `set`, `update`, `list`. At most one item `in_progress` |
| `list_dir` | Read-only | Directory listing. Skips `.git` and symlinks |
| `read_range` | Read-only | Numbered lines. Default 120, max 400 |
| `search_text` | Read-only | Case-insensitive substring search |
| `glob_files` | Read-only | Glob such as `*.go` or `**/*.sql` |
| `file_info` | Read-only | Size, line count, permissions, mtime |
| `workspace_code` | Read-only (`patch` needs writes) | `search`, `symbols`, `git_diff`, `git_log`, `read`, `patch` |
| `git` | Read-only until `--write` | `status`, `diff`, `log`, `show`, `blame`, `branch`; then `add`, `commit`, `checkout` |
| `postgres` | Read-only until writes are enabled | `tables`, `describe`, `query`, `explain`. Mutations need `allow_mutation` |
| `create_file` | Read-write | Create a new file and parent directories. Refuses to overwrite |
| `mkdir` | Read-write | Create a directory inside the workspace |
| `write_file` | Read-write | Create or overwrite a file |
| `edit_file` | Read-write | Replace one exact snippet |
| `append_file` | Read-write | Append text, creating the file if needed |
| `delete_file` | Read-write | Remove a regular file inside the workspace |
| `workspace_terminal` | Read-write | Shell command with the workspace as cwd. Refuses `rm -rf /` and similar |
| `generate_ui` | Read-write | Scaffold a frontend from an OpenAPI document, only for an explicit UI build request |
| `json_doc` | Headless | Read a large JSON or OpenAPI document by page, tag, schema, or operation |
| `finish_task` | Headless | Ends a run only after the Verifier or the UI build checks passed |
| `observability_http`, `log_template_miner`, `sandbox_python`, `alert_dispatch`, `web_fetch`, `doc_extract`, `session_scratchpad` | Headless | Logs, HTTP, Python sandbox, alerts, and a per-run scratchpad |
| `web_search` | Headless | Search the web for an error or API (DuckDuckGo, or SearXNG via `MINIG_SEARCH_URL`). Paths, user names, and e-mails are removed from the query. `MINIG_WEB_SEARCH=off` disables it |
| `browser_check` | Headless | Render a URL in headless Chrome (`MINIG_CHROME` overrides the binary). First line `RESULT: PASS` or `RESULT: FAIL` with blank page, uncaught exceptions, failed resources, or missing `expect_text` |
| `graphql` | Read-only until writes are enabled | `introspect` summarises queries, mutations, entity types, relations, and types that map to database tables (Hasura, PostGraphile, generic); `query` runs a document. Mutations need `allow_mutation` |
| `db_graphql` | Read-only | Read the live database through its GraphQL service. Actions: `schemas`, `describe`, `rows` (at most 50), `introspect`, `call` (a query generated from the live schema), `query`. Never writes. Configured with `MINIG_DB_GRAPHQL_URL` (default `http://localhost:9500`; `/graphql` is tried when the root is not GraphQL; `off` disables it) and `MINIG_DB_GRAPHQL_AUTH` (the full `Authorization` value; the literal `{PlaceHolder}` is sent until it is set), or `MINIG_DB_GRAPHQL_TOKEN_URL`, `MINIG_DB_GRAPHQL_CLIENT_ID` and `MINIG_DB_GRAPHQL_CLIENT_SECRET` to get and renew Keycloak access tokens with the client credentials grant. The model cannot change these, and the credentials are redacted from output. `--serve` without a workspace has it only when the URL is set |
| `gitlab` | Read-only, when configured | Code, files, commits, and merge requests of the listed GitLab projects. See the [agent guide](./docs/agent-guide.md#gitlab-gitlab-and-lgtm-lgtm) |
| `lgtm` | Read-only, when configured | Logs (Loki), traces (Tempo), and metrics (Mimir), directly or through Grafana. See the [agent guide](./docs/agent-guide.md#gitlab-gitlab-and-lgtm-lgtm) |
| `log_analyze` | Read-only | Workspace logs, `/var/log`, `MINIG_LOG_DIRS`, `docker:<container>`, or `journal:<unit>`: level counts, top error patterns, stack traces, HTTP status classes, time range; `mode=filter` by level, regex, and time |
| `git_insights` | Read-only | `overview`, `hotspots`, `churn`, `history`, `coupling`, `largest`, `languages`, `compare`, `pickaxe` |
| `sql_analyze` | Read-only | Schema from migrations, `.sql`, and `schema.prisma`; SQL embedded in code; issues: string-built SQL, `UPDATE`/`DELETE` without `WHERE`, `SELECT *`, missing primary keys, unindexed foreign keys, undefined or unused tables |
| `sys_inspect` | Read-only | `ports`, `port` (owner plus HTTP probe), `processes`, `resources`, `docker`, `versions` |

---

## Configuration Reference

### CLI Flags

| Flag | Default | Description |
|---|---|---|
| `--url` | `http://127.0.0.1:8080` | llama.cpp base URL |
| `--model` | `local` | Model identifier string |
| `--workspace` | `.` | Workspace root directory |
| `--write` | `false` | Enable write tools (`write_file`, `edit_file`, etc.) |
| `--serve` | `false` | Start HTTP REST & SSE API server (keeps the local workspace) |
| `serve` | | Subcommand. Headless HTTP service, `workspace_mode=none` unless `--workspace` is set |
| `acp` | | Subcommand. Agent Client Protocol on stdin/stdout |
| `mcp` | | Subcommand. Expose built-in tools as an MCP stdio server |
| `--host` | `0.0.0.0` | Bind address for `minig serve` |
| `--port` | `8080` | HTTP API server port |
| `--workspace-mode` | `local` | `local`, `none`, or `ephemeral` |
| `--mcp` | none | Repeatable MCP spec as `name='command args...'` |
| `--max-tasks` | `40` | Maximum micro-tasks per run, including fix and verify steps (1–80) |
| `--max-steps` | `16` | Maximum tool-call reasoning steps per micro-task (1–48) |
| `--ctx-tokens` | `16384` | Max context tokens per isolated task |
| `--total-tokens` | `262144` | Total token budget across the entire run |
| `--json` | `false` | Emit structured JSON output on stdout |
| `--quiet` | `false` | Suppress stderr progress events |
| `--allow-remote` | `false` | Allow non-loopback LLM server addresses |
| `--health` | `false` | Check llama.cpp server health and exit |

### Environment Variables

All settings can be specified via environment variables:
`LLAMA_CPP_URL`, `LLAMA_CPP_API_KEY`, `LLAMA_CPP_MODEL`, `MINIG_LLAMA_URL`, `MINIG_MODEL`, `MINIG_WORKSPACE`, `MINIG_WORKSPACE_MODE`, `MINIG_API_KEY`, `MINIG_CORS_ORIGINS`, `KEYCLOAK_ENABLED`, `KEYCLOAK_CERTIFICATE_URL`, `KEYCLOAK_ISSUER`, `KEYCLOAK_CLIENT_ID`, `KEYCLOAK_REQUIRED_ROLE`, `KEYCLOAK_JWKS_REFRESH_INTERVAL`, `KEYCLOAK_ALLOW_INSECURE_HTTP`, `MINIG_MCP_SERVERS`, `MINIG_DB_GRAPHQL_URL`, `MINIG_DB_GRAPHQL_AUTH`, `MINIG_DB_GRAPHQL_TOKEN_URL`, `MINIG_DB_GRAPHQL_CLIENT_ID`, `MINIG_DB_GRAPHQL_CLIENT_SECRET`, `MINIG_DB_GRAPHQL_CLIENT_SECRET_FILE`, `MINIG_DB_GRAPHQL_SCOPE`, `MINIG_DB_GRAPHQL_ALLOW_INSECURE_HTTP`, `MINIG_TLS_INSECURE_SKIP_VERIFY`, `MINIG_TLS_CA_FILE` (and the same two with the prefixes `KEYCLOAK_`, `MINIG_DB_GRAPHQL_`, `MINIG_GITLAB_`, `MINIG_LGTM_`, `LLAMA_CPP_`, `MINIG_WEB_`, `MINIG_HTTP_`, `MINIG_GRAPHQL_`, `MINIG_ALERT_`, `MINIG_LOCAL_`, `MINIG_BROWSER_`), `MINIG_ALLOW_WRITE`, `MINIG_MAX_MICRO_TASKS`, `MINIG_MAX_STEPS_PER_TASK`, `MINIG_TASK_CONTEXT_TOKENS`, `MINIG_TOTAL_RUN_TOKENS`, `MINIG_MAX_RETRIES`, `MINIG_MAX_TOOL_OUTPUT_BYTES`, `MINIG_LLM_TIMEOUT`, `MINIG_TOOL_TIMEOUT`, `MINIG_ALLOW_REMOTE_LLM`, `MINIG_MAX_AUTHOR_PASSES`, `MINIG_WEB_SEARCH`, `MINIG_SEARCH_URL`, `MINIG_CHROME`, `MINIG_LOG_DIRS`, `MINIG_DEBUG_PLAN`, `MINIG_DEBUG_WORKER`, `MINIG_PG_DSN`, `MINIG_PG_ALLOW_WRITE`, `PGHOST`, `PGPORT`, `PGUSER`, `PGPASSWORD`, `PGDATABASE`, `PGSSLMODE`.

The settings for GitLab and LGTM are in the [agent guide](./docs/agent-guide.md#gitlab-gitlab-and-lgtm-lgtm).

---

## Hardware Benchmarks on 8 GB VRAM

Evaluated on an **NVIDIA RTX 4060 (8 GB VRAM)** with `Qwen2.5-Coder-7B-Instruct-Q4_K_M`:

| Metric | Monolithic Agent (32K Window) | minig (Micro-Decomposition) |
|---|---|---|
| **VRAM Footprint** | ~7.6 GB (near OOM) | **~5.2 GB** (stable, leaves headroom for OS) |
| **Inference Speed** | 12–18 tok/s (context drag) | **32–42 tok/s** (fast prompt processing) |
| **Tool Calling Accuracy** | ~61% (hallucinated parameters) | **~94%** (scoped tools, atomic context) |
| **Edit Success on 1st Attempt** | ~52% (indentation mistakes) | **~88%** (diagnostic recovery loop) |
| **Average Run Completion** | 2m 45s | **38s** |

---

## Documentation

- [`docs/agent-guide.md`](./docs/agent-guide.md): How to run minig as an agent — terminal, IDE, headless HTTP, triage, and MCP.
- [`docs/technical.md`](./docs/technical.md): Code structure, run loop, and how to read, change, and maintain the repository.
- [`docs/client-integration.md`](./docs/client-integration.md): Build a browser UI: architecture, API, streaming, security, and a working example.
- [`docs/ide-setup.md`](./docs/ide-setup.md): Zed, IntelliJ IDEA, VS Code, and Python service setup.
- [`docs/running-as-a-service.md`](./docs/running-as-a-service.md): `minig serve` in the background with bash, as a systemd user service, or in Docker (`Dockerfile`, `compose.yaml`).
- [`docs/nextjs-frontend.md`](./docs/nextjs-frontend.md): a Next.js front end for `minig serve`.
- [`docs/library.md`](./docs/library.md): minig as a Go package in another repository: `go get`, corporate networks, `minig.Main()`, `minig.NewServer`, `minig.RunGoal`.
- [`docs/inside-the-hood.md`](./docs/inside-the-hood.md): One prompt traced through the code, from routing to the verified answer.
- [`summary.md`](./summary.md): The one-page technical specification.
- [`AGENT.md`](./AGENT.md): Full agent specification, prompt architectures, and safety contracts.
- [`ARCHITECTURE.md`](./ARCHITECTURE.md): Deep dive into stage implementation and instructions for adding custom capabilities (agentic workflows, built-in tools, MCP servers, and LLM backends).

---

## License

MIT License. Designed with precision for the local open-weights AI developer ecosystem.
