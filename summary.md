# `minig` Technical Specification (v1 Architecture)

**minig** is a zero-dependency, single-binary local coding and operations agent written in Go (`github.com/semay-cli/minig-v0`). It is built for **<9B parameter local LLMs** (for example `Qwythos-9B-v2-MTP-Q4_K_M.gguf`) running on **8 GB VRAM** through `llama.cpp`. It splits engineering tasks into single-tool micro-steps with strict token and memory budgets, closed-loop verification, MCP extensibility, and ACP IDE integration.

---

## 1. Runtime and model configuration

* **Language and dependencies:** Go 1.27, standard library only (no external modules).
* **Binary targets:** `bin/minig` and `$HOME/go/bin/minig`.
* **Inference backend:** OpenAI-compatible HTTP server (`llama-server`), default `http://127.0.0.1:8080`, model alias `local`.
* **Inference parameters:**
  * Sends `chat_template_kwargs.enable_thinking=false` so the token budget goes to tool calls and JSON contracts, not reasoning traces.
  * Temperature `0.1`, request timeout `45s`.
  * Recommended `llama-server` flags for 8 GB VRAM: `-ngl 99 -c 16384 --cache-type-k q8_0 --cache-type-v q8_0 --flash-attn on -np 1`.
* **Configuration precedence:** request headers → request body → environment (`LLAMA_CPP_*`, `MINIG_*`) → `~/.config/minig/config.json`.
* **Execution budgets (defaults):**
  * `24` micro-tasks per run, `16` steps per task, `16,384` tokens of task context, `32,768` tokens per run.
  * Tool output is clipped at `8 KB` (terminal output keeps the last `7 KB`). Large JSON, OpenAPI, and MCP payloads are stored as `6 KB` pages.
* **Safety and permissions:** read-only by default. File changes and shell execution need `--write` (on automatically in `minig acp` and `minig mcp`). Paths are confined to the workspace. Destructive shell patterns are blocked, and so are write SQL statements unless explicitly enabled.

---

## 2. Interfaces and workspace modes

| Interface | Entry | Protocol and role |
|---|---|---|
| **CLI** | `minig "<goal>" [--write] [--json]` | Runs in the workspace. Progress goes to `stderr`, the final answer to `stdout`. `--json` prints the full run record, including `verification`. |
| **ACP (IDE)** | `minig acp` | JSON-RPC 2.0 over stdio for Zed, JetBrains, and VS Code. Streams plan updates, tool progress, permission gates, and slash commands. |
| **HTTP server** | `minig serve --port 8090` | Headless API, kept off port `8080`. `POST /v1/agent/run`, `GET /v1/agent/stream` (SSE), `/v1/tools`, `/v1/health`, `/v1/triage`. |
| **MCP server/client** | `minig mcp` / `--mcp <spec>` | Serves the built-in tool registry over stdio and attaches external MCP servers. The planner never sees their schemas, and responses over 6 KB are paged. |
| **Slash commands** | `/help`, `/tools`, `/status`, `/plan`, `/verify`, `/resume`, `/clear` | Answered in Go. They read the registry and `.minig/state.json` and make no model calls. |

* **Workspace modes:** `local` (the project directory), `none` (stateless, headless API), and `ephemeral` (a temp directory deleted after the run).

### Slash commands that read `.minig/state.json`

* `/plan` shows the saved goal, the last 8 completed milestones, and every pending milestone.
* `/verify` shows the last Verifier verdict (check, evidence, time) and the check the Verifier would run next in this workspace. It does not run the check.
* `/resume` shows the next pending milestone and the exact command to continue. Sending the same goal again resumes it automatically.

---

## 3. Closed-loop agent architecture (`Plan → Execute → Confirm`)

Each run uses three stateless roles. A checkpoint file, `.minig/state.json`, carries progress between runs.

```text
[Goal + live budget telemetry + .minig/state.json]
                     │
                     ▼
         ┌───────────────────────┐
         │   1. MICRO-PLANNER    │  next 1–3 single-tool steps
         └───────────┬───────────┘
                     ▼
         ┌───────────────────────┐
         │   2. BOUND WORKER     │  1 step + 1 bound tool + 1 observation → JSON contract
         └───────────┬───────────┘
                     ▼
         ┌───────────────────────┐
         │   3. VERIFIER         │  objective check + judged verdict (only when files changed)
         └───────────┬───────────┘
          ┌──────────┴──────────┐
     [not confirmed]      [confirmed]
          │                     │
  (one patch step,      (save .minig/state.json →
   then verify again)    final answer)
```

### Execution rules

1. **Goal compression and resume.** A goal over 800 characters is sent once as a short packet: the spec URL, whether `spec/doc.json`, `package.json`, `src/App.tsx`, and `.minig/state.json` exist, and the opening and closing of the request. The model returns `{"brief","next"}`. If `.minig/state.json` holds milestones for the same goal (matched by hash), the working goal gets a resume note with the last 5 completed and the first 3 pending milestones.
2. **Budget-aware micro-planning.** Every planner call starts with a live header, `[RUNTIME: tasks_remaining=X/24 | tokens_remaining=Y/32768 | write=bool]`. It also gets tool names only, with no schemas. External `mcp__*` tools also get a description cut to 12 words. `list_available_tools`, `get_tool_schema`, `think`, `plan`, and `generate_ui` are left out.
3. **Single-tool worker isolation.** Each worker gets a fresh two-message context (system prompt plus the current step and the last observation) and is bound to **one** tool. After one tool call it returns:
   ```json
   {"status":"ok","summary":"one sentence","artifact":"fact or path needed by next step"}
   ```
4. **Anti-hallucination and recovery.**
   * A status that claims a tool ran is rejected unless the tool actually ran.
   * If the only bound tool takes no arguments and the model only describes calling it, the runtime calls it once.
   * A failed step is rebound to the tool it names, or split into at most 3 smaller steps, once.
5. **Confirmation gate.** If any successful step used `write_file`, `edit_file`, `append_file`, `create_file`, `delete_file`, or `generate_ui`, the Verifier runs before the answer:
   * **Check selection:** `go build ./... && go test ./...` when a `.go` file changed and `go.mod` exists. Otherwise `npx tsc --noEmit` when a `.ts`/`.tsx` file changed and `tsconfig.json` exists. Otherwise `npm run build` when `package.json` has a build script. Otherwise `read_range` on the last changed file. The runtime runs the check directly, not the model.
   * **Judgment:** the model sees only the goal, the check, and its output, and returns `{"confirmed":bool,"evidence":"..."}`. A verdict without evidence does not count. A failed command is never confirmed, whatever the model says. If a command exits 0 and the judge's reply cannot be read, the exit code counts as the evidence.
   * **Patch loop:** if the Verifier does not confirm, the planner gets the failure evidence and plans one patch step, and the check runs again. This happens once and only when the budget allows.
   * **Outcome:** a run whose Verifier did not confirm finishes with status `unverified`. The verdict is in `RunResult.verification`.
   * `finish_task` is refused until the Verifier has confirmed the run, or until `tsc`, `npm run build`, and the preview HTTP check have all passed (the UI build path).
6. **Checkpointing.** With `--write` in `local` mode, every run writes `.minig/state.json` with the goal hash, completed milestones (the last 40), pending milestones (failed steps, unfinished planning, a failed verification), and the last Verifier verdict. A run without write access never creates the file.

---

## 4. Tooling and MCP integration

### Built-in tool categories

* **Read and analysis (always available):** `list_dir`, `read_range`, `search_text`, `glob_files`, `file_info`, `git` (read), `web_fetch`, `doc_extract`, `json_doc` (6 KB pager by page, tag, schema, or operation), `workspace_code` (read), `postgres` (read-only unless write is enabled), `observability_http`, `log_template_miner`, `sandbox_python`, `session_scratchpad`.
* **Write-gated (`--write`):** `write_file`, `edit_file`, `append_file`, `create_file`, `delete_file`, `mkdir`, `workspace_terminal` (5 minute timeout, background processes killed at the end of the run), `generate_ui`, `git` (mutating), `alert_dispatch`.
* **Control and introspection:** `think`, `plan`, `finish_task`, `list_available_tools`, `get_tool_schema`.

### External MCP bridge (`--mcp`)

* External tools are named `mcp__<server>__<tool>` (truncated to 64 characters).
* **Planner view:** name plus a description of at most 12 words, with no schema.
* **Worker view:** the full schema, only when the worker is bound to that tool.
* **Payload protection:** a response over 6 KB goes into the session page cache. JSON is paged by record and other text on line boundaries. The model gets a manifest and reads the pages in order (or any page with `json_doc`).

---

## 5. Primary target workflows

1. **OpenAPI-driven full-stack and frontend generation:** paged reading of `doc.json` with `json_doc`, one-step scaffolding with `workspace_terminal`, per-tag implementation tracked in `.minig/state.json`, and TypeScript/build verification.
2. **Backend service implementation:** read the codebase conventions, create schemas and models, write parameterized queries and HTTP handlers, and verify with `go build` and `go test`.
3. **Log and distributed trace triage:** pattern extraction with `log_template_miner`, focused reads with `read_range`, source correlation with `workspace_code`, and a root-cause report with exact `file:line` citations.
4. **Read-only database incident debugging:** schema and index inspection, bounded `SELECT ... LIMIT 25` anomaly checks, and `EXPLAIN (ANALYZE, BUFFERS)` profiling with writes blocked.
