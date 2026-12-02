# AGENT.md — minig Agent Specification

> **minig** is an ultra-lean, local-first coding agent engine engineered specifically for quantized local LLMs running on consumer GPUs with **8 GB VRAM** (e.g., RTX 3060/4060, Apple Silicon unified memory).
>
> By breaking high-level developer goals into an acyclic directed graph (DAG) of **atomic micro-tasks**, minig keeps each step to one tool schema. File, git, and PostgreSQL tools are built in. The current loop is documented in [`docs/technical.md`](./docs/technical.md) and [`README.md`](./README.md). Where this specification disagrees with those, follow the code and `docs/technical.md`.

---

## 1. Identity & 8 GB GPU Design Philosophy

### 1.1 The Local 8 GB GPU Challenge

Running coding agents on local consumer hardware (8 GB VRAM) presents severe constraints that cloud-hosted agent architectures ignore:

1. **Context Window Degradation**: Quantized 7B/8B models (e.g., Qwen 2.5 Coder 7B, Llama 3.1 8B, DeepSeek-R1-Distill-Qwen-7B at Q4_K_M or Q5_K_M) suffer significant degradation in instruction-following and tool-calling accuracy when context windows grow beyond 4,000–8,000 tokens.
2. **Attention & Tool Confusion**: Passing 20+ tool definitions simultaneously causes 7B models to hallucinate invalid arguments, confuse tool names, or emit broken JSON.
3. **Runaway Inference & Latency**: On an 8 GB GPU generating at 25–40 tokens/second, long reasoning chains or unbounded multi-turn loops freeze the developer's machine and quickly exhaust memory.
4. **Error Cascades**: Small models struggle to recover from errors when buried under 15 turns of prior conversational history.

### 1.2 The minig Solution: Micro-Decomposition

`minig` solves these problems through **micro-decomposition**:
- **Atomic Execution Units**: A complex goal is decomposed into a series of small, single-purpose micro-tasks (e.g., "Find config definition", "Read migration schema", "Apply surgical edit", "Run verification test").
- **Context Isolation**: Each micro-task begins with a clean, minimal context window (~1.5K–3K tokens). Only the compact summaries of direct dependencies are forwarded.
- **Dynamic Tool Scoping**: Each micro-task is provisioned *only* with the specific tools required for its atomic goal. A "read schema" task only sees read tools; it is physically impossible for it to trigger a write tool.
- **Micro-Repair & Self-Correction**: When a tool returns an error, targeted diagnostic feedback is injected immediately, allowing the model to repair arguments within its compact context without conversational pollution.
- **Dual Interface**: Operates both as an interactive/scriptable CLI coding agent and as an HTTP REST/SSE API server for IDE integrations.
- **Zero External Dependencies**: Pure Go standard library. No Python runtime requirements, no Node.js dependencies, no fragile orchestration frameworks.

### 1.3 Target Hardware Profile

```
Hardware Target:   8 GB VRAM (NVIDIA RTX 3060/4060, AMD RX 7600, Apple M1/M2/M3 16GB unified)
Model Tier:        7B–8B parameter open weights (GGUF format)
Quantization:      Q4_K_M or Q5_K_M (~4.5 GB – 5.8 GB VRAM allocation)
Inference Engine:  llama.cpp server (or Ollama / vLLM / local OpenAI-compatible endpoint)
Context Allocated: 4,096 to 16,384 tokens (micro-tasks capped at 3,072–4,096)
Host Memory:       16 GB RAM recommended
Storage:           Fast NVMe SSD for fast GGUF weight paging
```

### 1.4 Architectural Principles

| Principle | Technical Implementation | Benefit for 8 GB Local LLM |
|---|---|---|
| **Micro-Decomposition** | Topological DAG generation via zero-tool planning prompt | Keeps each execution step focused on a single atomic deliverable |
| **Context Isolation** | Ephemeral context per task; only parent task artifacts passed | Eliminates history pollution; avoids model confusion and context drift |
| **Tool Scoping** | Dynamic filter on tool schemas per micro-task | Saves 500–1,500 tokens of schema overhead per step; prevents tool hallucination |
| **Budget Enforcement** | Two-tier ledger tracking tokens, steps, and task count | Prevents runaway inference loops and GPU memory bottlenecks |
| **Diagnostic Error Fixing** | Near-match line search and actionable correction hints | Turns failed tool calls into self-correction opportunities |
| **Workspace Sandboxing** | Canonical path resolution with strict symlink rejection | Prevents path traversal and unintended file modifications |
| **Pluggable MCP** | JSON-RPC 2.0 stdio subprocess communication | Unlocks advanced Git, PostgreSQL, and system tools without binary bloat |

---

## 2. Architecture Overview

```
                      ┌───────────────────────────────────────────┐
                      │            minig Engine / CLI / API       │
                      │  cmd/minig (CLI)  │  internal/server (API) │
                      └─────────────────────┬─────────────────────┘
                                            │
                                            ▼
                      ┌───────────────────────────────────────────┐
                      │              agent.Engine                 │
                      │  0. Slash Commands & Session Routing      │
                      │  1. Evidence Before Planning              │
                      │  2. Fixed Prompt & Micro-Task Planning    │
                      │  3. Isolated Execution, Step Checks,      │
                      │     Fix-then-Retry, Completion Gates      │
                      │  →  Verifier & Bounded Synthesis          │
                      └─────┬──────────────┬──────────────┬───────┘
                            │              │              │
           ┌────────────────┘              │              └────────────────┐
           ▼                               ▼                               ▼
┌────────────────────┐          ┌────────────────────┐          ┌────────────────────┐
│   budget.Ledger    │          │  safety.Workspace  │          │   tool.Registry    │
│  - Total Run Limit │          │  - Path Sandboxing │          │  - Tool Scoping    │
│  - Task Ctx Limit  │          │  - Symlink Defense │          │  - Timeout Wrapper │
│  - Step Clamping   │          │  - Read-Only Mode  │          │  - Output Bounding │
└────────────────────┘          └────────────────────┘          └─────────┬──────────┘
                                                                          │
                                       ┌──────────────────────────────────┴──────────────┐
                                       ▼                                                 ▼
                          ┌─────────────────────────┐                       ┌─────────────────────────┐
                          │   internal/tool/builtin │                       │    internal/tool/mcp    │
                          │   - list_dir            │                       │  JSON-RPC 2.0 stdio     │
                          │   - read_range          │                       │  ┌────────────────────┐ │
                          │   - search_text         │                       │  │ mcp-server-git     │ │
                          │   - write_file          │                       │  │ mcp-server-postgres│ │
                          │   - edit_file           │                       │  │ mcp-server-docker  │ │
                          │   - append_file         │                       │  │ mcp-server-fs      │ │
                          │   - file_info           │                       │  │ custom MCP servers │ │
                          │   - delete_file         │                       │  └────────────────────┘ │
                          └─────────────────────────┘                       └─────────────────────────┘
                                       │                                                 │
                                       └────────────────┬────────────────────────────────┘
                                                        ▼
                                       ┌──────────────────────────────────┐
                                       │        llm.Provider Client       │
                                       │  - llama.cpp /v1/chat/completions│
                                       │  - Token Counting & Clamping     │
                                       │  - Loopback Guard Protection     │
                                       └──────────────────────────────────┘
```

---

## 3. The Micro-Task Decomposition Engine

### 3.1 The Decomposition Lifecycle

When a user submits a goal (e.g., *"Refactor the auth middleware to check PostgreSQL revoked_tokens and update tests"*):

0. **Routing and Evidence** (section 3.4): the goal is matched against the session history (continue, follow-up, or new), and Go collects an `EVIDENCE_SUMMARY` before the model plans anything.
1. **Schema-less Planning Prompt**: The engine queries the local LLM with *zero* tool schemas, providing only a lightweight comma-separated list of tool names. This minimizes token consumption during planning (~150 tokens) and avoids distracting the 7B model.
2. **JSON Extraction**: The response is parsed with a robust, balanced-delimiter JSON parser (`extractJSONObject`) that automatically ignores conversational prose, markdown code blocks (````json ... ````), and thinking tags (`<think>...</think>`).
3. **Micro-Task Normalization**:
   - Every task is assigned a unique alphanumeric ID (e.g., `t1`, `t2`, `t3`).
   - Tools are validated against the active tool registry; invalid or hallucinated tools are stripped.
   - Dependencies are checked for self-cycles and non-existent IDs.
   - A task with two or three tools becomes a chain of one-tool steps.
   - Commit, push, tag, deploy, and pull-request steps are dropped unless the request asks for them. Repo rules in `AGENTS.md` describe how to work; they never add work.
   - An edit step bound to a non-editing tool is rebound to `edit_file`/`write_file`, and a vague `done_when` is replaced with what the tool's output shows.
4. **DAG Topological Sort (Kahn's Algorithm)**:
   - Evaluates in-degree counters for all micro-tasks.
   - Verifies the dependency graph is acyclic.
   - Computes the optimal linear execution order.
5. **Fallback Plan**: If a tiny model outputs invalid JSON or unstructured text, the engine automatically falls back to a single atomic micro-task `t1` containing the entire goal and all available tools.

### 3.2 MicroTask Schema Definition

```json
{
  "tasks": [
    {
      "id": "t1",
      "goal": "Read auth/middleware.go to locate token validation logic",
      "done_when": "the lines that validate the token are shown",
      "depends_on": [],
      "tools": ["read_range", "search_text"]
    },
    {
      "id": "t2",
      "goal": "Inspect PostgreSQL schema for revoked_tokens table definition",
      "depends_on": ["t1"],
      "tools": ["mcp__postgres__describe_table", "mcp__postgres__query"]
    },
    {
      "id": "t3",
      "goal": "Edit auth/middleware.go to add revoked token check against DB",
      "depends_on": ["t1", "t2"],
      "tools": ["read_range", "edit_file"]
    },
    {
      "id": "t4",
      "goal": "Verify git diff to ensure changes are accurate and clean",
      "depends_on": ["t3"],
      "tools": ["mcp__git__diff", "mcp__git__status"]
    }
  ]
}
```

### 3.3 Context Sandboxing & Artifact Forwarding

When micro-task `t3` executes:
- It **does not** receive the raw conversation history or multi-turn tool dumps from `t1` or `t2`.
- It receives a clean prompt containing:
  1. The overall goal (truncated to 512 bytes).
  2. Prerequisite findings: compact, truncated summary artifacts from its direct dependencies (`t1` and `t2`).
  3. The current micro-task goal.
  4. Only the JSON schemas for `read_range` and `edit_file`.
- Total starting prompt size: **< 800 tokens**, leaving over **2,500 tokens** of clean space for tool calls and reasoning.
- An edit step (`t3` here) also gets the current content of the file it edits, so it copies `old_text` from the file instead of inventing it.

### 3.4 Sessions, Evidence, and the Fixed Prompt

Small models plan badly from a bare sentence. Before the first planning call, Go gathers what a human would look at:

1. **Session routing (Stage 0).** Every task is recorded in `.minig/history.json` (written only with writes on). `continue` / `keep going` / `next` resumes the unfinished task at its first step that has not run. A prompt that names a file an earlier task changed, or that the model confirms builds on earlier work, starts from that work's `COMPACT_CONTEXT` (tasks, changed files, decisions, open issues). Anything else starts fresh with no extra model call.
2. **Slash commands.** `/agentmd` writes or updates `AGENTS.md` from collected repository facts, and removes any command or path the repository does not have. `/compact` saves the session's `COMPACT_CONTEXT`. The other commands (`/help`, `/tools`, `/status`, `/plan`, `/verify`, `/resume`, `/clear`) are answered in Go.
   **Questions about stored data** are answered here, before any planning or web search. Go reads the live database structure and the model decides whether the answer is there. The model chooses lookups (`find`, `related`, filters, counts). Go generates the GraphQL requests, joins the rows, and writes the headings and tables. Secret-named columns, tables, and JSON fields never reach the model.
   **Login problems** are investigated in a fixed order: account (GraphQL), logs, traces, and metrics (LGTM), code and changes (GitLab), then findings. Every source is only read. A finding must cite stored result lines, and a cause needs a log, trace, or metric line to be marked confirmed. When the report names an account, request, or trace, that line must be known to be about it: it came from a log search that required one of its identifiers, or it is that trace. Recognised secrets and personal data are masked. Anything that could not be read is named.
3. **Evidence (Stage 1).** The planner receives an `EVIDENCE_SUMMARY`: the related prior context, `AGENTS.md` (or the README), the files and symbols the request names ranked by relevance, their tests, the entry points, and a web search for any error message quoted in the request.
4. **Plan before act (Stage 2, writes on).** Every new request is analysed into numbered requirements and researched. A change or a project also needs an approved plan (`.minig/PLAN.md`) before anything is written: the model drafts it, Go validates it, and a review can ask for corrections. Without an approved plan, nothing is written. A project is then built one file at a time and is complete only when every planned check passes. The React UI loop and milestone replays use their own plans. Live tables come from `db_graphql`, which only reads. See `docs/technical.md` 5.1.4.
5. **Fixed prompt (Stage 2, read-only).** The opening planner call first restates the request as JSON: `goal`, `type` (question, coding, troubleshooting, build…), `done_when`, `success_criteria`, `constraints`, and `missing` (each ambiguity with the assumption made). Every later prompt plans from that restatement, not the raw wording. A request worded as a change (`fix`, `add`, `update`…) is always treated as one, even if the model labels it a question.

---

## 4. Advanced Error Recovery & Diagnostic Loops

Quantized 7B models frequently make subtle errors: minor indentation mismatches in file editing, invalid SQL table names, or missing file paths. `minig` provides multi-tiered error recovery tailored to local models.

### 4.1 Layer 1: In-Task Diagnostic Error Feedback

Rather than halting on a failed tool execution, the error message is fed directly into the tool response message with actionable guidance:

```
Tool Output on Failure:
"TOOL EXECUTION FAILED: old_text not found in 'pkg/auth/token.go'
DIAGNOSTIC HINT: The exact text snippet did not match. Similar content was found near lines 42-50.
RECOVERY ACTION: Call read_range(path='pkg/auth/token.go', start_line=35, max_lines=25) to verify exact whitespace and indentation, then re-call edit_file."
```

Because the context window is small, the local LLM immediately reads the diagnostic hint and executes `read_range`, followed by a corrected `edit_file`.

### 4.2 Layer 2: Surgical Fuzzy & Near-Match Diagnostics in `edit_file`

The built-in `edit_file` tool does not simply fail with `strings.Index`. It performs intelligent diagnostics:
1. **Uniqueness Verification**: Checks how many times `old_text` appears. If `matches > 1`, it reports the count and advises providing more surrounding context lines.
2. **Fuzzy Line Search**: If `matches == 0`, it normalizes trailing whitespace and scans for line subsets. If lines match with different indentation, it explicitly informs the LLM:
   ```
   "old_text not found in auth.go. Notice: Found similar text with different indentation on line 84. Inspect with read_range before editing."
   ```
3. **Safety Protection**: Prevents binary file edits and enforces a maximum file size limit (512 KB) to prevent context buffer overflow.

### 4.3 Layer 3: Micro-Repair Tasks & Verification Phases

When the agent performs modifications, the planner is instructed to generate distinct verification micro-tasks:
1. **Exploration Task**: Find relevant files and lines.
2. **Modification Task**: Apply surgical changes using `edit_file` or `write_file`.
3. **Verification/Error-Fixing Task**: Inspect `git_diff`, run compilation/lint, or check database constraints. If an error is detected during verification, the verification task performs the targeted repair or reports exact remediation steps.

### 4.4 Layer 4: Hard Budget Safety Net

If a model enters a hallucination loop:
- **MaxStepsPerTask** (default 16) caps the number of tool iterations within a single micro-task. Once reached, the task exits cleanly with its accumulated partial findings.
- **MaxMicroTasks** (default 40) caps the steps of a run, including fix, retry, and verify steps. Reaching it ends the run as `incomplete` and names the step it stopped before; it is not a crash.
- **MaxTotalTokens** (default 262,144) ensures the overall run never exceeds memory or compute thresholds.
- **Synthesis Fallback**: If the token budget is exhausted before the synthesis step, `minig` concatenates the task artifacts directly without invoking an extra LLM call, guaranteeing a deterministic result.

### 4.5 Layer 5: Step Verification Against `done_when`

For a request that changes something, every step is checked when it finishes, by Go first and by the model only as a last resort:
1. A failed tool call, an action step that ran no tool, or a runtime claim backed only by build output fails the step.
2. An edited Go file must still compile (`go test -run '^$'` on its package), JSON must parse, and Python must pass `py_compile`.
3. Build or test commands that exit 0 meet a `done_when` that claims success ("passes", "succeeds"), whatever example output the plan imagined.
4. Otherwise a short judge call reads the real tool output and the `done_when`, and answers met or not met with a reason.

### 4.6 Layer 6: Fix, Then Retry

A failed step is classified before anything is retried:
- **Real error in the project** (compiler error, failing test, stack trace): a fix step gets the exact error line, the lines of every file the error names, the current content of the file to edit, and a web search for the error. Then the failed step runs again with the same command. At most two rounds, then the step is split or the remaining steps are re-planned.
- **Wrong tool input** (`old_text` not in the file): the step is retried with the file as it is now.
- **Wrong command** (missing path, script, or make target): the step is retried with the project's real build and test commands.

A judge verdict alone never starts a code change: a fix step needs a real error signal.

### 4.7 Layer 7: Completion Gates

A change request is not reported done until:
- something actually changed (a file write or a mutating command);
- a test the request asked for exists in a test file;
- the project's own build and test commands have run: the end-to-end check forces the ones the request names or implies (`go build ./... && make test`, `npm run build`, …), and the Verifier builds the changed file types (`go build ./... && go test ./...`, `npx tsc --noEmit`, `npm run build`), not a file read;
- the Verifier confirmed the changed files;
- the answer claims no change that no step made, and names no path that no tool output shows.

When a gate fails, the answer says `Completion check: NOT met` and what is missing, and the run status is `incomplete` or `unverified`.

---

## 5. Tool Ecosystem

### 5.1 Built-in Workspace Tools

Built-in tools run in-process with zero external runtime requirements. All file operations are strictly confined to the validated workspace root.

| Tool | Mode | Parameters | Purpose |
|---|---|---|---|
| `list_dir` | Read-only | `path` (str), `limit` (int) | List directories and files with size metadata, automatically ignoring `.git`, `node_modules`, and symlinks |
| `read_range` | Read-only | `path` (str), `start_line` (int), `max_lines` (int) | Read a bounded 1-based slice of lines (default 80, max 200) from any text file |
| `search_text` | Read-only | `query` (str), `path` (str), `max_hits` (int) | Fast, recursive substring search returning `file:line: snippet` entries across the workspace |
| `file_info` | Read-only | `path` (str) | Retrieve file metadata: size, line count, permissions, modification time, and binary detection |
| `write_file` | Read-write | `path` (str), `content` (str) | Write or overwrite a file, automatically creating parent directories safely |
| `edit_file` | Read-write | `path` (str), `old_text` (str), `new_text` (str) | Surgically replace a unique, exact block of text with diagnostic error guidance on mismatch |
| `append_file` | Read-write | `path` (str), `content` (str) | Append text to the end of a file or create the file if it does not exist |
| `delete_file` | Read-write | `path` (str) | Safely remove a file inside the workspace (directories cannot be deleted via this tool) |

### 5.2 Advanced Git Capabilities via MCP

Git operations are delegated to standard MCP servers (such as `mcp-server-git`) over stdio JSON-RPC 2.0. Tools are dynamically registered under the `mcp__<server>__<tool>` namespace.

| MCP Tool | Arguments | Purpose & Best Practice |
|---|---|---|
| `mcp__git__status` | `repository` | Inspect dirty files, untracked files, and staged changes |
| `mcp__git__diff` | `repository`, `staged`, `file_path` | View line-by-line unified diffs before and after edits |
| `mcp__git__log` | `repository`, `max_count` | View recent commit messages, authors, and hashes |
| `mcp__git__add` | `repository`, `files` | Stage specific files or patterns |
| `mcp__git__commit` | `repository`, `message` | Create atomic git commits with formatted commit messages |
| `mcp__git__branch` | `repository`, `list`, `name` | List or create local feature branches |
| `mcp__git__checkout` | `repository`, `branch` | Switch branches or restore files |
| `mcp__git__reset` | `repository`, `mode`, `target` | Unstage changes or reset HEAD safely |
| `mcp__git__stash` | `repository`, `action` | Stash temporary work during complex multi-task refactorings |
| `mcp__git__show` | `repository`, `revision` | Inspect specific commits, tags, or tree objects |

### 5.3 Advanced PostgreSQL / SQL Capabilities via MCP

PostgreSQL integration is provided via `mcp-server-postgres`. Small local models excel at targeted database tasks when schemas are pre-inspected.

| MCP Tool | Arguments | Purpose & Error Recovery Pattern |
|---|---|---|
| `mcp_pg_describe_table` | `table_name`, `schema` | Inspect column types, nullability, primary keys, and foreign keys |
| `mcp_pg_list_tables` | `schema` | Discover available relations without dumping massive schemas into context |
| `mcp_pg_list_schemas` | none | Discover user and system schemas (`public`, `auth`, etc.) |
| `mcp_pg_query` | `sql` | Execute read-only SQL queries (`SELECT`) with automatic row limit clamping |
| `mcp_pg_execute` | `sql` | Execute DDL/DML statements (`INSERT`, `UPDATE`, `CREATE TABLE`, `ALTER TABLE`) |
| `mcp_pg_explain` | `sql`, `analyze` | Generate query execution plans for query optimization |

#### SQL Error Self-Correction Loop:
```
1. LLM calls mcp_pg_query("SELECT id, user_id FROM orders WHERE created_at > NOW()")
2. Database returns error: "column 'user_id' does not exist in relation 'orders'"
3. Engine feeds error back to LLM.
4. LLM calls mcp_pg_describe_table("orders")
5. Tool returns columns: id, customer_id, total_amount, created_at.
6. LLM immediately retries with corrected query: "SELECT id, customer_id FROM orders..."
```

### 5.4 Additional Advanced MCP Servers

`minig` supports any compliant MCP server configured via `--mcp` flags or environment variables:
- **`mcp-server-docker`**: Container management (`docker_ps`, `docker_logs`, `docker_build`, `docker_exec`).
- **`mcp-server-filesystem`**: Extended file operations outside workspace boundaries when explicitly permitted.
- **`mcp-server-fetch`**: Secure HTTP client for inspecting remote API endpoints, OpenAPI specs, and webhooks.
- **`mcp-server-shell`**: Bounded subprocess command execution for compiling code and running tests (`go test`, `pytest`, `npm test`).

---

## 6. HTTP API Server Specification

`minig` can run as an HTTP daemon (`minig --serve --port 8080`) to provide agentic intelligence to IDE extensions, web interfaces, and CI/CD pipelines.

### 6.1 Endpoints Overview

| Method | Path | Content-Type | Description |
|---|---|---|---|
| `GET` | `/v1/health` | `application/json` | Health check for minig and upstream llama.cpp server |
| `GET` | `/v1/tools` | `application/json` | List all available built-in and MCP tool schemas |
| `POST` | `/v1/run` | `application/json` | Execute a goal synchronously; returns complete `RunResult` |
| `POST` | `/v1/run/stream` | `text/event-stream` | Execute a goal with Server-Sent Events (SSE) streaming milestones |

### 6.2 Synchronous Run: `POST /v1/run`

#### Request Payload:
```json
{
  "goal": "Find all exported functions in pkg/auth and check if tests exist",
  "workspace": "/home/user/workspace/myapp",
  "read_only": true,
  "max_tasks": 8,
  "task_context_tokens": 4096,
  "total_tokens": 30000
}
```

#### Response Payload:
```json
{
  "answer": "pkg/auth exports 3 functions: Authenticate, ValidateToken, and HashPassword. Unit tests in pkg/auth/auth_test.go cover Authenticate and ValidateToken; HashPassword lacks coverage.",
  "tasks": [
    {
      "task": {
        "id": "t1",
        "goal": "Search exported functions in pkg/auth",
        "depends_on": [],
        "tools": ["search_text", "read_range"]
      },
      "output": "Found Authenticate (line 15), ValidateToken (line 42), HashPassword (line 88).",
      "tokens_used": 620,
      "tool_calls": 2
    },
    {
      "task": {
        "id": "t2",
        "goal": "Check test coverage in pkg/auth/auth_test.go",
        "depends_on": ["t1"],
        "tools": ["read_range"]
      },
      "output": "TestAuthenticate and TestValidateToken found. No test for HashPassword.",
      "tokens_used": 480,
      "tool_calls": 1
    }
  ],
  "stats": {
    "prompt_tokens": 1640,
    "completion_tokens": 420,
    "total_tokens": 2060,
    "remaining_tokens": 27940,
    "tasks_started": 2,
    "tasks_completed": 2,
    "tool_calls": 3
  },
  "planned": 2
}
```

### 6.3 Streaming Run: `POST /v1/run/stream` (SSE)

Clients receive real-time JSON events as the micro-task DAG progresses:

```http
POST /v1/run/stream HTTP/1.1
Host: localhost:8080
Content-Type: application/json

{"goal": "Add health check endpoint to router"}

HTTP/1.1 200 OK
Content-Type: text/event-stream
Cache-Control: no-cache
Connection: keep-alive

event: plan_ready
data: {"message":"decomposed into 3 micro-task(s)","task_total":3}

event: task_start
data: {"task_id":"t1","message":"Read router setup in cmd/api/router.go","task_index":1,"task_total":3}

event: tool_call
data: {"task_id":"t1","message":"read_range({\"path\":\"cmd/api/router.go\"})"}

event: task_done
data: {"task_id":"t1","message":"Found router configuration on line 25","task_index":1,"task_total":3}

event: task_start
data: {"task_id":"t2","message":"Edit router.go to add /healthz route","task_index":2,"task_total":3}

event: synthesizing
data: {"message":"synthesizing micro-task results","task_total":3}

event: done
data: {"answer":"Successfully added /healthz endpoint to cmd/api/router.go.","stats":{"total_tokens":3120}}
```

---

## 7. System Prompt Engineering for 8 GB Local Models

### 7.1 Rules of Prompt Compression

To conserve precious VRAM and compute tokens:
1. **No Superfluous Personas**: Skip lengthy motivational preambles. State roles and strict execution rules directly.
2. **One Tool at a Time**: Small models struggle with multi-tool calling. The prompt commands: *"Call one tool at a time. Await the output before proceeding."*
3. **No Hallucinated Knowledge**: *"ALWAYS inspect files using tools. NEVER assume or guess file contents."*
4. **Stripping Whitespace & Fences**: Prompts pass through `textutil.CompactWhitespace` to remove unnecessary carriage returns and repeated spaces.
5. **Observable `done_when`**: *"done_when is what that step's own output must show (a command's output line, the file's new content, an HTTP status), never just 'done'."* Go checks it after the step.
6. **Rules Never Add Work**: *"Repo rules (AGENTS.md, README) say how to work; they never add work the request does not ask for. Do not commit, push, tag, or open a pull request unless the request asks."*
7. **Show, Don't Ask the Model to Remember**: an edit step gets the file's current content, and a fix step gets the exact error and the lines it names as `failure_evidence`. Small models invent `old_text` and file paths when they have to recall them.

### 7.2 Micro-Task System Prompt Template

```
Execute ONLY the Current Micro-Task.
Allowed Tools: [read_range, edit_file]
Rules:
1. Call allowed tools only when necessary to inspect or modify files.
2. If a tool fails, read the error diagnostic and fix arguments immediately.
3. Once the micro-task goal is satisfied, respond with a concise, factual summary of findings or modifications.

Overall Goal: <compact goal>
Prerequisite Findings:
- [t1] (Read router): Located router definition in cmd/api/router.go at line 42.

Current Micro-Task [t2]: Add GET /healthz route handler
done_when: router.go registers /healthz and the file still compiles
```

---

## 8. Budget Ledger & Safety System

### 8.1 Resource Budget Hierarchy

```
                            Run-Level Ledger
                (MaxTotalTokens: default 262,144)
                                    │
          ┌─────────────────────────┴─────────────────────────┐
          ▼                                                   ▼
   MaxMicroTasks                                     TaskContextTokens
(default 40, max 80)                                (default 16,384, clamped)
                                                              │
                                                              ▼
                                                       MaxStepsPerTask
                                                    (default 16, max 48)
```

### 8.2 Safety & Sandboxing

1. **Path Traversal Shield**: All paths resolve via `filepath.Abs` and `filepath.Rel` against the workspace canonical path. Attempts to traverse outside (`../../etc/passwd`) immediately return `path escapes workspace root`.
2. **Symlink Defense**: Symlinks are evaluated at every path segment. If any parent directory or file is a symlink, operations are aborted to prevent symlink race escapes.
3. **Read-Only Mode**: When `AllowWrite = false`, write and edit tools (`write_file`, `edit_file`, `append_file`, `delete_file`) are completely omitted from the tool registry. The LLM is never presented with write options.
4. **Loopback LLM Guard**: By default, the LLM endpoint must resolve to `127.0.0.1` or `localhost`. External URLs require explicit opt-in via `--allow-remote` or `MINIG_ALLOW_REMOTE_LLM=true`.
5. **No Unasked Publishing**: Commit, push, tag, deploy, and pull-request steps are removed from every plan unless the user's request asks for them.
6. **No Footprint When Read-Only**: `.minig/` (history, active task, checkpoint) is written only when writes are enabled in `local` mode.

---

## 9. Extending minig

### 9.1 Adding a Custom Built-in Tool

Implement the `tool.Tool` interface in Go:

```go
type Tool interface {
    Name() string
    Description() string
    Parameters() json.RawMessage
    Execute(ctx context.Context, args json.RawMessage) (string, error)
    ReadOnly() bool
}
```

Register it in `internal/tool/builtin/builtin.go`:
```go
reg.Register(&myCustomTool{ws: ws})
```

### 9.2 Connecting a Custom MCP Server

Any subprocess that implements the Model Context Protocol over stdio JSON-RPC 2.0 can be plugged in immediately:

```bash
minig --mcp "git=mcp-server-git --repository ." \
      --mcp "postgres=mcp-server-postgres postgresql://dev:secret@localhost:5432/mydb" \
      "Check migration status and create missing index"
```

The engine automatically:
1. Spawns the subprocess on startup.
2. Sends the `initialize` handshake and `notifications/initialized`.
3. Calls `tools/list` to register tools under `mcp_<name>_<tool>`.
4. Reaps the subprocess cleanly on shutdown.

---

## 10. Configuration & CLI Reference

### 10.1 CLI Flags

| Flag | Default | Description |
|---|---|---|
| `--url` | `http://127.0.0.1:8080` | llama.cpp base URL |
| `--model` | `local` | Model identifier string |
| `--workspace` | `.` | Root directory for file operations |
| `--write` | `false` | Enable write tools (`write_file`, `edit_file`, etc.) |
| `--mcp` | none | MCP server spec as `name='command args...'` (repeatable) |
| `--serve` | `false` | Run as an HTTP REST & SSE API server |
| `--port` | `8080` | Port for the HTTP API server |
| `--max-tasks` | `40` | Maximum micro-tasks per run, including fix and verify steps (1–80) |
| `--max-steps` | `16` | Maximum tool-call reasoning steps per micro-task (1–48) |
| `--ctx-tokens` | `16384` | Max context tokens per isolated task |
| `--total-tokens` | `262144` | Total token budget across the entire run |
| `--json` | `false` | Emit structured JSON output on stdout |
| `--quiet` | `false` | Suppress stderr progress events |
| `--allow-remote` | `false` | Permit non-loopback LLM server addresses |
| `--health` | `false` | Check llama.cpp server health and exit |

### 10.2 Environment Variables

All flags can be configured via environment variables:
`MINIG_LLAMA_URL`, `MINIG_MODEL`, `MINIG_WORKSPACE`, `MINIG_WORKSPACE_MODE`, `MINIG_MCP_SERVERS`, `MINIG_ALLOW_WRITE`, `MINIG_MAX_MICRO_TASKS`, `MINIG_MAX_STEPS_PER_TASK`, `MINIG_TASK_CONTEXT_TOKENS`, `MINIG_TOTAL_RUN_TOKENS`, `MINIG_MAX_RETRIES`, `MINIG_MAX_AUTHOR_PASSES`, `MINIG_MAX_TOOL_OUTPUT_BYTES`, `MINIG_LLM_TIMEOUT`, `MINIG_TOOL_TIMEOUT`, `MINIG_ALLOW_REMOTE_LLM`.

Agent behavior and debugging: `MINIG_WEB_SEARCH=off` (no web search, including the error lookup before planning), `MINIG_SEARCH_URL` (SearXNG instead of DuckDuckGo), `MINIG_DEBUG_PLAN=1` (raw plans and step verdicts), `MINIG_DEBUG_WORKER=1` (worker replies) or `=2` (replies and prompts).

---

*minig is engineered for developers who believe that powerful, private, and deterministic coding agents should run locally on accessible hardware.*
