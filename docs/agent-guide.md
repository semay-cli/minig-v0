# Using minig as an agent

`minig` is one local binary. It plans a goal into small tasks, calls tools, and answers from a `llama.cpp` server (OpenAI-compatible `/v1/chat/completions`). You do not start a separate MCP process for the built-in tools. They run inside `minig`.

Pick the interface that matches who is asking:

| You want to… | Run | Workspace |
|---|---|---|
| Ask a question in the terminal about this repo | `minig "…"` | `local`, read-only |
| Let it edit files in this repo | `minig --write "…"` | `local`, writes on |
| Use it inside Zed, IntelliJ IDEA, or VS Code | `minig acp` | `local`, writes on |
| Let a Python service send logs and get JSON back | `minig serve` | `none` (no project directory) |
| Expose the same tools to another MCP client | `minig mcp` | `local`, writes on |
| Keep a project-aware HTTP API for scripts | `minig --serve --workspace …` | `local` |

`llama-server` and `minig serve` both default to port `8080`. Run the model on `8080` and the minig HTTP API on another port, such as `8090`.

---

## 1. Install

Requirements:

- Go 1.22 or newer to build
- A running `llama.cpp` server (`llama-server`), or any OpenAI-compatible `/v1/chat/completions` endpoint
- `python3` only if the agent will use `sandbox_python`
- `git` and `rg` (ripgrep) are optional. `workspace_code` uses them when they are on `PATH` and falls back when they are not

```bash
git clone https://github.com/semay-cli/minig-v0.git
cd minig-v0
make build
export PATH="$PWD/bin:$PATH"
minig --version
```

Start the model. On an 8 GB GPU a 7B–8B Q4 model with a 16K context is the intended size:

```bash
./llama-server \
  --model models/Qwen2.5-Coder-7B-Instruct-Q4_K_M.gguf \
  --ctx-size 16384 \
  --n-gpu-layers 33 \
  --host 127.0.0.1 \
  --port 8080
```

Check that minig can see it:

```bash
minig --url http://127.0.0.1:8080 --health
# healthy (http://127.0.0.1:8080)
```

If the model is not on localhost, add `--allow-remote` or set `MINIG_ALLOW_REMOTE_LLM=true`. A per-request URL on `POST /v1/agent/run` is allowed even when the server itself was started against localhost.

---

## 2. Where settings come from

Highest priority wins.

1. **This HTTP call** (serve mode only): headers `X-LLM-Base-URL`, `X-LLM-API-Key`, `X-LLM-Model`, or the JSON field `llm_config`.
2. **Process environment**, including the `env` block in an IDE config: `LLAMA_CPP_URL`, `LLAMA_CPP_API_KEY`, `LLAMA_CPP_MODEL`. The `MINIG_*` variables below override those when both are set.
3. **Config file** `~/.config/minig/config.json`.
4. **Built-in defaults**: model URL `http://127.0.0.1:8080`, model name `local`, workspace `.`, mode `local`, writes off.

Example config file:

```json
{
  "llama_url": "http://127.0.0.1:8080",
  "llama_api_key": "",
  "model": "local",
  "workspace_mode": "local",
  "allow_write": false,
  "allow_remote_llm": false,
  "server_host": "127.0.0.1",
  "server_port": 8090,
  "api_key": "",
  "max_micro_tasks": 40,
  "max_steps_per_task": 16,
  "task_context_tokens": 16384,
  "total_run_tokens": 262144,
  "temperature": 0.1,
  "max_retries": 2,
  "max_author_passes": 0
}
```

Leave `llama_api_key` empty for a local `llama-server` with no token. minig then omits the `Authorization` header. When the key is set, every model request sends `Authorization: Bearer <token>`.

| Environment variable | Flag | Meaning |
|---|---|---|
| `LLAMA_CPP_URL`, `MINIG_LLAMA_URL` | `--url` | Model base URL |
| `LLAMA_CPP_API_KEY`, `MINIG_LLAMA_API_KEY` | | Bearer token for llama.cpp |
| `LLAMA_CPP_MODEL`, `MINIG_MODEL` | `--model` | Model name sent in the chat request |
| `MINIG_WORKSPACE` | `--workspace` | Project root for `local` mode |
| `MINIG_WORKSPACE_MODE` | `--workspace-mode` | `local`, `none`, or `ephemeral` |
| `MINIG_ALLOW_WRITE` | `--write` | Allow file edits and `workspace_terminal` |
| `MINIG_ALLOW_REMOTE_LLM` | `--allow-remote` | Allow a non-loopback model URL |
| `MINIG_AUTH_ENABLED` | auto | Authorization of `minig serve` as a whole. Unset: on when `MINIG_API_KEY` or Keycloak is set. `false`: off, every request is accepted even when a key or Keycloak is set. `true`: required; serve does not start without a key or Keycloak. Also `"auth_enabled"` in `config.json` |
| `MINIG_API_KEY` | | Bearer token callers must send to `minig serve` |
| `MINIG_CORS_ORIGINS` | | Comma-separated browser origins (`scheme://host[:port]`) allowed to call `minig serve` directly; empty allows none |
| `KEYCLOAK_CERTIFICATE_URL`, `KEYCLOAK_ISSUER`, `KEYCLOAK_CLIENT_ID` | | Require Keycloak OAuth2 access tokens on `minig serve` (see Keycloak / OAuth2 bearer-token protection) |
| `KEYCLOAK_ENABLED`, `KEYCLOAK_REQUIRED_ROLE`, `KEYCLOAK_JWKS_REFRESH_INTERVAL`, `KEYCLOAK_ALLOW_INSECURE_HTTP` | auto, none, `15m`, `false` | Turn protection off or on, require a role, set the key refresh interval, allow an `http://` certificate URL |
| `MINIG_SERVER_HOST` | `--host` | Bind address for the HTTP API |
| `MINIG_SERVER_PORT` | `--port` | HTTP port (default 8080) |
| `MINIG_MAX_MICRO_TASKS` | `--max-tasks` | Cap on steps per run, including fix and verify steps (1–80, default 40) |
| `MINIG_MAX_STEPS_PER_TASK` | `--max-steps` | Tool turns inside one task (1–48, default 16) |
| `MINIG_TASK_CONTEXT_TOKENS` | `--ctx-tokens` | Context budget for one task (default 16384) |
| `MINIG_TOTAL_RUN_TOKENS` | `--total-tokens` | Token budget for the whole run (default 262144) |
| `MINIG_MAX_RETRIES` | | Retries of the same tool inside one step (0–5, default 2) |
| `MINIG_MAX_AUTHOR_PASSES` | | Passes of a planned UI build before it returns (0 = until done or cancelled) |
| `MINIG_MCP_SERVERS` | `--mcp` | Extra external MCP servers, separated by `;` |
| `MINIG_DB_GRAPHQL_URL` | | Database service for `db_graphql` (default `http://localhost:9500`; `off` disables it) |
| `MINIG_DB_GRAPHQL_AUTH` | | The full `Authorization` value for that service. Until it is set, the literal `{PlaceHolder}` is sent |
| `MINIG_DB_GRAPHQL_TOKEN_URL` | | Keycloak token endpoint; with the client ID and secret, minig gets and renews its own access tokens (client credentials grant) instead of using `MINIG_DB_GRAPHQL_AUTH` |
| `MINIG_DB_GRAPHQL_CLIENT_ID` / `_CLIENT_SECRET` | | The confidential client for that grant. `MINIG_DB_GRAPHQL_CLIENT_SECRET_FILE` reads the secret from a file instead |
| `MINIG_DB_GRAPHQL_SCOPE` | | Optional scope for the token request |
| `MINIG_DB_GRAPHQL_ALLOW_INSECURE_HTTP` | | `true` allows a plain `http://` token URL on a host other than localhost |
| `MINIG_TLS_INSECURE_SKIP_VERIFY` / `MINIG_TLS_CA_FILE` | | Certificate verification off, or an extra trusted CA bundle, for every outbound connection; each kind of connection can override them with its own prefix (`KEYCLOAK_`, `MINIG_DB_GRAPHQL_`, `MINIG_GITLAB_`, `MINIG_LGTM_`, `LLAMA_CPP_`, `MINIG_WEB_`, `MINIG_HTTP_`, `MINIG_GRAPHQL_`, `MINIG_ALERT_`, `MINIG_LOCAL_`, `MINIG_BROWSER_`), see [TLS certificate verification](#tls-certificate-verification) |
| `MINIG_GITLAB_URL` / `_TOKEN` / `_PROJECTS` | | GitLab for `gitlab`. The URL defaults to `https://gitlab.com`. The projects are full paths or ids, separated by commas. Add `_2` to `_9` to each name for more servers |
| `MINIG_GRAFANA_URL` / `MINIG_GRAFANA_TOKEN` | | Grafana for `lgtm`, which reads Loki, Tempo, and Mimir through it |
| `MINIG_GRAFANA_LOKI_UID` / `_TEMPO_UID` / `_MIMIR_UID` | | Which data source to use |
| `MINIG_LOKI_URL` / `_AUTH` / `_TENANT` | | Loki without Grafana: address, full `Authorization` value, and `X-Scope-OrgID`. Tempo and Mimir have the same settings |
| `MINIG_WEB_SEARCH` | | `off` disables `web_search` and the error lookup before planning |
| `MINIG_SEARCH_URL` | | A SearXNG instance for `web_search` instead of DuckDuckGo |
| `MINIG_ACCESS_LOG` | `true` | `minig serve` writes one line per request on stderr (method, path, status, time, session, run, result); `false` turns it off |
| `MINIG_DEBUG_PLAN` | | `1` prints raw plans and step-check verdicts on stderr |
| `MINIG_DEBUG_WORKER` | | `1` prints each worker reply on stderr, `2` adds the prompt |

`--health` checks the model and exits. `--json` prints the run as JSON on stdout. `--quiet` hides the progress lines on stderr. `--version` prints `minig v0.1.0`.

---

## 3. What a run does

Every goal, whether it comes from the terminal, an IDE, or HTTP, goes through four stages. Go stores the state, runs the commands, and decides pass or fail. The model restates the request, plans the steps, and writes the code.

**Stage 0: commands and sessions.**
- `/help`, `/tools`, `/status`, `/clear`, `/plan`, `/verify`, and `/resume` are answered without a model call.
- `/agentmd` and `/compact` run through the engine (section 3.1).
- Any other prompt is routed against `.minig/history.json`:
  - `continue`, `keep going`, `next`, or `resume` picks the unfinished task up at its first step that has not run.
  - A follow-up of earlier work starts from that work's `COMPACT_CONTEXT`. A prompt counts as a follow-up when it names a file an earlier task changed, or when the model confirms that wording such as "now also…" builds on an earlier task.
  - A message after an unfinished task that never ran a step, such as a rejected plan, is checked with one direct model question: does it add to that request, or ask for a different job? A correction such as "there is no git here, start from scratch" then adds to the request, and planning starts again from the original request with the correction added. Before, it was planned alone, and the model made up a goal.
  - Anything else is a new task.
- A request over 800 characters is read part by part, so a requirement in its middle is not dropped.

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

**Stage 1: evidence.** Before planning, Go collects an `EVIDENCE_SUMMARY`:
- the related earlier work;
- the repo rules from `AGENTS.md`, or the README when there is no `AGENTS.md`;
- the files and symbols the request names, with their tests;
- the entry points;
- a web search for a program error quoted in the request.

**Deep planning (writes on).** With `--write` in `local` mode, every new request is planned before anything is written:
0. **API spec.** A Swagger or OpenAPI JSON spec pasted into the request, or at a local URL it names, is set aside and summarized: endpoints, schemas, and security. Your instruction stays the request, so put it before or after the spec. YAML specs are not read.
1. **Analyse.** The model sorts the request into `answer`, `change`, or `project`, and splits it into numbered requirements. Text labelled `Done When:` or `Constraints:` is kept word for word.
2. **Research.** The model's searches run and a relevant page is read for each when one can be. Hosts, ports, and names from your URLs are removed from each search. A project always does research.
3. **Ground.** Go adds the installed runtimes, whether the named port is free, and the columns of the live tables the model picks with `db_graphql`. It reads structure, never rows.
4. **Draft, validate, review.** The model returns the architecture, files, dependencies, setup, run command, and checks; a JSON schema fixes the shape. Go rejects plans that cannot work, such as a one-file service, a requirement without a check, a system-wide install, a circular import, or a wrong URL or port. Go fills in a Python project's environment itself: it creates `.venv` in the project folder, adds a package the request names (such as "the rich library") when the plan left it out, adds `requirements.txt` when packages are listed without one, installs that file into `.venv`, and calls `python`, `pip`, and servers from `.venv/bin`. A model review can ask for corrections. Planning allows up to 8 rounds without a valid plan, and at most 14 in all. If planning ends with only problems you may accept, such as one file over the limit or a requirement without a check, minig shows the plan with those problems and asks you. Reply "yes" to build it as it is, or say what to change and it is planned again with your change. Problems that make a plan unsafe still end the run: a refused command, a system-wide install, a package installed by name, or a file outside the project.

The plan is saved in `.minig/PLAN.md` and `.minig/blueprint.json`. **If no plan is approved, nothing is written.** The exceptions are the React UI build loop, which has its own milestone plan, and milestone replays, where the file you name is the plan.

A `change` then runs step by step with the approved plan in view. A `project` is built from the plan: one whole file per model call, each setup command as soon as its files exist, then the program is started and every check runs. A browser check reads the real console errors. Failures are repaired at their cause (at most 6 rounds) and all checks run again; a repair cannot change a check or add a package. If another program already uses the port, the run stops without touching it. `continue` resumes the saved plan. Once the plan is approved, the build runs to the end without asking again: a file or setup command that keeps failing is skipped and the rest is built, the answer lists what was skipped, "continue" tries those steps again and "move on" leaves them out. Setup never changes the database (no psql, migrations or GRANTs). Before that, a file that keeps failing is set aside until the others are written, and a module that only needs a setting from the environment (such as `DATABASE_URL`) passes its import check, with the setting named in the answer for you to set.

**Stage 2: steps.** Without writes, one model call restates the request and plans the next three actions; if it asks for research, that runs first and the actions are planned again. With writes, the analysis above is the restatement. Each task names one tool, its exact target, and a `done_when` that its own output must show. Go then corrects the plan:
- a task that names two or three tools is split into a chain;
- an edit step bound to a non-editing tool gets `edit_file`;
- an empty or vague `done_when` is replaced;
- commit, push, tag, deploy, and pull-request steps are dropped unless you asked for them (`AGENTS.md` describing a commit style is not a request);
- a reread of a file already in hand is skipped.

If the plan is not JSON, the goal becomes one answer-only step.

**Stage 3: execute, verify, fix.**
- Each step gets a fresh prompt built from run state: `current_goal`, `completed_steps`, `active_task`, `done_when`, `bound_tools`, `relevant_artifacts`, `failure_evidence`, `last_observation`, and `available_tools_summary`. Only the bound tool's schema is sent.
- An edit step also sees the current content of the file it edits.
- The raw chat is dropped after every turn.

For a request that changes something, every step is checked against its `done_when`:
- A failed tool call fails the step.
- An edited Go, JSON, or Python file must still compile or parse.
- A build or test command that exits 0 meets "passes".
- Anything else is judged from the real tool output.

A failed step is handled by what went wrong:
- **A real error in the project:** a fix step sees the exact error, the lines it points at, the file to edit, and a web search for the error. Then the failed step runs again with the same command. This happens at most twice.
- **Wrong tool input** (an `old_text` that is not in the file): the step is retried with the file as it is now.
- **Wrong command** (a missing path, script, or make target): the step is retried with the project's real commands.
- After that, the step is split into smaller steps once, and the remaining steps are planned again.

**Done.** A change request is done only when all of these hold:
- something actually changed;
- a test you asked for exists in a test file;
- the project's own build and test commands ran: the end-to-end check runs the ones the request names or implies (for example `go build ./... && make test`), and the Verifier builds the changed file types;
- the Verifier confirmed the changed files;
- the answer claims no change that no step made.

Otherwise the run ends `incomplete` or `unverified`, and the answer says what is missing (`Completion check: NOT met`). Hitting the step limit ends the run the same way, naming the step it stopped before.

The answer comes from the single step, or from a summary of all steps. If you passed `response_schema`, the answer is checked against that JSON Schema and reformatted when it does not match. Read `structured_output` for the object.

Progress on the terminal looks like this (stderr, from a real run of `minig --write "fix the build: go build ./... fails with internal/cart/cart.go:16:15: undefined: shippingFee …"` with a 9B model). The answer is the only thing on stdout, unless you passed `--json`.

```text
[plan] session: new task
[plan] evidence: rules from AGENTS.md; 4 relevant file(s): README.md, internal/cart/cart.go, AGENTS.md, internal/cart/cart_test.go; web search for "undefined: shippingFee"
[plan] understood as (coding): fix the build: … — done when go build ./... succeeds and all tests pass
[plan] decomposed into 3 micro-task(s)
[1/3 t1] read internal/cart/cart.go to see the current code and confirm the missing function
  -> tool read_range({"path":"internal/cart/cart.go"})
[2/3 t2] read internal/cart/cart_test.go to understand the expected behavior of shippingFee
  -> tool read_range({"path":"internal/cart/cart_test.go"})
[3/3 t3] edit internal/cart/cart.go to define shippingFee(sum) returning 0 if sum>=50 else 4.99
  -> tool edit_file({"path":"internal/cart/cart.go", …})
[plan] end-to-end verification of the success criteria
[4/4 verify1] End-to-end verification. … The check command `go build ./... && make test` runs first; judge its output.
  -> tool workspace_terminal({"command":"go build ./... && make test", …})
[plan] verifier: confirming changes before done
[0/0 verify] Verifier: run go build ./... && go test ./...
[synth] synthesizing micro-task results
```

### 3.1 Sessions, slash commands, and the `.minig` folder

History is one file per project. In `minig acp`, `continue` and `/compact` prefer the current chat's tasks; when the chat has none, they use the most recent tasks in the project. CLI runs share the project's history.

| Command | Model call | What it does |
|---|---|---|
| `/help` | no | Lists the commands |
| `/tools [name]` | no | Lists tools, or one tool's input schema |
| `/status` | no | Model, workspace, and tool count |
| `/clear` | no | Drops remembered session notes |
| `/plan`, `/verify`, `/resume` | no | Read `.minig/state.json`: milestones, the last Verifier verdict, and how to continue |
| `/agentmd [notes]` | yes | Inspects the repository and writes or updates `AGENTS.md`. The model writes it from collected facts (layout, manifests, scripts, Makefile targets, CI steps, configs, tests, commit style). Commands and paths the repository does not have are sent back once for repair, then removed. With writes off, the text is printed instead |
| `/compact` | only when long | Summarizes this session's tasks, changed files, decisions, and open issues into `COMPACT_CONTEXT` and saves it to `.minig/compact_context.md` |

The `.minig/` folder exists only when writes are on (`--write`, `acp`, `mcp`) in `local` mode:

| File | Written by | Holds |
|---|---|---|
| `history.json` | every run | Up to 40 tasks: request, restatement, steps with status and result, files changed, decisions, open issues, answer |
| `active_task.md` | every planned run | The current task's restatement, request, and evidence. It replaces the previous one |
| `PLAN.md`, `blueprint.json` | every change or project | The latest plan, readable and as data, with the state of each step and check |
| `server.log` | project checks | Output of the program under test |
| `compact_context.md` | `/compact` | The last session summary |
| `state.json` | every run | Goal hash, completed and pending milestones, the last Verifier verdict (read by `/plan`, `/verify`, `/resume`) |
| `plan.json`, `log/` | UI build loop | The milestone plan and the prompts and replies of each authoring call |

Add `.minig/` to `.gitignore` if you do not want it in commits.

## 4. Scenario: terminal coding agent

Use this when you are in a project checkout and you want a one-shot answer.

### Read the repo, change nothing

Writes are off unless you pass `--write`. `create_file`, `write_file`, `edit_file`, `append_file`, `delete_file`, `mkdir`, `git add` / `commit` / `checkout`, and `workspace_terminal` are not offered to the model. `git status` and `git diff` still are.

```bash
cd /path/to/your/project
minig "Summarize how HTTP routes are registered"
```

Point at another checkout or another model without editing the config file:

```bash
minig \
  --url http://127.0.0.1:8080 \
  --model qwen2.5-coder \
  --workspace /path/to/your/project \
  "Where is the workspace path check?"
```

### Edit the repo

```bash
minig --write "Add a one-line comment above NewServer explaining the HTTP API"
```

Edits stay inside `--workspace`. Paths that escape the root, and symlinks that would, are rejected. `edit_file` only replaces a snippet that occurs once. If indentation does not match, the tool names a nearby line and the model can read that range and try again.

A request worded as a change (`fix`, `add`, `update`, `refactor`…) has every step checked against its `done_when`, and the run ends with the project's own commands: the build and test commands the request names or implies (for example `go build ./... && make test`, or the `npm` scripts), then the Verifier's build for the changed files. Ask for a test and the run is not done until a test file changes. Nothing is committed unless you ask.

### Machine-readable output

```bash
minig --json --quiet "List the exported functions in internal/safety"
```

stdout is a single JSON object: `answer`, `tasks`, `stats`, `planned`. stderr stays empty because of `--quiet`.

### Throwaway directory

`ephemeral` creates `/tmp/minig-run-<id>`, uses that as the workspace, and deletes it when the process exits. Your real checkout is not modified.

```bash
minig --workspace-mode ephemeral "Draft a small Go function that formats a duration, and write it to draft.go"
```

### Investigate without a checkout

`none` does not open the current directory and does not register file or git tools. This is the same tool set as `minig serve`.

```bash
minig --workspace-mode none \
  "Compress these logs and state the most common error: ERROR disk full"$'\n'"ERROR disk full"$'\n'"WARN retry"
```

---

## 5. Scenario: IDE agent (`minig acp`)

The editor starts `minig acp` and speaks JSON-RPC 2.0 over stdin and stdout. Do not type this command in a terminal and expect a chat UI. The IDE is the UI.

Supported methods: `initialize`, `session/new`, `session/prompt`, `session/cancel`. While a prompt runs, minig sends `session/update` notifications (plan, thoughts, tool calls, text chunks).

When the editor advertises the capability, minig does not touch the file itself:

- `fs/read_text_file` for `read_range`
- `fs/write_text_file` for `write_file` and `edit_file`
- `terminal/create` for `workspace_terminal`

The diff and the permission prompt then belong to the editor. `minig acp` turns writes on so those tools exist. Set `MINIG_ALLOW_WRITE=false` in the IDE `env` block if you want a read-only session.

The project folder comes from the client. minig starts from the `cwd` the editor sends. A directory named in the prompt wins over it, and a follow-up goes to the nearest folder holding a minig plan (the folder itself, a parent, or a subfolder). When it switches, the chat shows `Working in <path>`.

The slash commands from section 3.1 appear in the editor's command menu. `continue` in the same chat resumes that chat's unfinished task. A planned UI build keeps running pass after pass until it is finished or you cancel it in the editor (`session/cancel`). Set `MINIG_MAX_AUTHOR_PASSES` to cap the passes.

After you rebuild or reinstall `minig`, restart the agent server in the editor (or the editor itself). A running `minig acp` keeps the old binary.

Each developer sets their own model in the IDE config. Restarting minig is not required when you change that file and start a new chat. The blocks below are the minimum; the full samples in [`configs/ide/`](../configs/ide/) also carry the Keycloak client for the database service, GitLab, Grafana and the write and build settings, and [ide-setup.md](./ide-setup.md#the-settings-in-these-samples) explains each one.

### Zed

Merge [`configs/ide/zed.settings.json`](../configs/ide/zed.settings.json) into `~/.config/zed/settings.json`:

```json
{
  "agent_servers": {
    "minig": {
      "type": "custom",
      "command": "minig",
      "args": ["acp"],
      "env": {
        "LLAMA_CPP_URL": "http://127.0.0.1:8080",
        "LLAMA_CPP_API_KEY": "",
        "LLAMA_CPP_MODEL": "local",
        "MINIG_DB_GRAPHQL_URL": "http://localhost:9500"
      }
    }
  }
}
```

`command` can be an absolute path if `minig` is not on the PATH Zed sees.

### IntelliJ IDEA and other JetBrains IDEs

Copy [`configs/ide/jetbrains.acp.json`](../configs/ide/jetbrains.acp.json) to `~/.jetbrains/acp.json`. `command` must be the absolute binary path:

```json
{
  "agent_servers": {
    "minig": {
      "command": "/home/you/go/bin/minig",
      "args": ["acp"],
      "env": {
        "LLAMA_CPP_URL": "http://127.0.0.1:8080",
        "LLAMA_CPP_API_KEY": "",
        "LLAMA_CPP_MODEL": "local",
        "MINIG_DB_GRAPHQL_URL": "http://localhost:9500"
      }
    }
  }
}
```

Open the project, start an ACP agent session named `minig`, and prompt as usual. The session `cwd` is the project the IDE sends in `session/new`.

### VS Code

Merge [`configs/ide/vscode.settings.json`](../configs/ide/vscode.settings.json) into your user or workspace `settings.json`. This matches an ACP client that reads `acp.agentServers`:

```json
{
  "acp.agentServers": {
    "minig": {
      "command": "minig",
      "args": ["acp"],
      "env": {
        "LLAMA_CPP_URL": "http://127.0.0.1:8080",
        "LLAMA_CPP_API_KEY": "",
        "LLAMA_CPP_MODEL": "local",
        "MINIG_DB_GRAPHQL_URL": "http://localhost:9500"
      }
    }
  }
}
```

Use the absolute path in `command` when the VS Code process does not inherit your shell PATH.

### Shared model, different tokens

Two people can point at the same `llama-server` and still use different API keys. Put the key only in that user's IDE `env`. An empty `LLAMA_CPP_API_KEY` means "do not send a bearer token".

---

## 6. Scenario: headless service for Python (`minig serve`)

Use this when another program, not a person, owns the loop: anomaly watchers, log tailers, ticket bots.

```bash
export LLAMA_CPP_URL="http://127.0.0.1:8080"
export LLAMA_CPP_MODEL="local"
export MINIG_API_KEY="change-me"     # omit to leave the API open
minig serve --host 127.0.0.1 --port 8090
```

`minig serve` sets `workspace_mode=none` unless you also pass `--workspace` or `--workspace-mode`. It does not read `.git` and it does not register `write_file` or the other project tools. `GET /v1/health` stays open even when `MINIG_API_KEY` is set. Every other route then requires `Authorization: Bearer change-me`.

### Keycloak / OAuth2 bearer-token protection

#### Switching authorization on and off

One setting controls the API key and Keycloak together, in the environment or in `~/.config/minig/config.json` (the environment wins):

| `MINIG_AUTH_ENABLED` / `"auth_enabled"` | Result |
|---|---|
| not set | On when `MINIG_API_KEY` or Keycloak is configured, open otherwise (the behaviour before this setting existed) |
| `false` | Off. No key or token is checked, even when they are set, so you can switch it off without deleting them. The startup line says `authorization is OFF`, with a warning when the host is reachable from other machines |
| `true` | Required. If neither `MINIG_API_KEY` nor Keycloak is set, `minig serve` stops at startup instead of running open |

`deploy/minig-serve.sh` (and `minigctl`) refuses `false` together with a host other than `127.0.0.1`. Run `minig serve` directly only when a gateway in front of it checks the callers. `KEYCLOAK_ENABLED=false` still turns off only Keycloak and keeps the key.

`minig serve` can require OAuth2 access tokens from a Keycloak realm, using the same variables as db-introspect, so one `.env` can serve both. Setting `KEYCLOAK_CERTIFICATE_URL` turns protection on unless `KEYCLOAK_ENABLED=false` is set:

```bash
export KEYCLOAK_CERTIFICATE_URL="https://keycloak.example.com/realms/myrealm/protocol/openid-connect/certs"
export KEYCLOAK_ISSUER="https://keycloak.example.com/realms/myrealm"
export KEYCLOAK_CLIENT_ID="my-client"
# Optional: require a realm or client role on every request.
# export KEYCLOAK_REQUIRED_ROLE="agent-user"
# Optional: how often the signing keys are fetched again (default 15m).
# export KEYCLOAK_JWKS_REFRESH_INTERVAL="15m"
minig serve --host 127.0.0.1 --port 8090
```

Every route but `GET /v1/health` then requires `Authorization: Bearer <access-token>`. minig checks the token locally and calls Keycloak only for the public keys:
- The signature must match a key from the certificate URL. RS, PS and ES algorithms at 256, 384 and 512 bits are accepted; `none` and HMAC tokens are refused, and the token's `alg` must match its key.
- `exp` must be in the future, and `nbf` and `iat` must not be in the future.
- `iss` must equal `KEYCLOAK_ISSUER` exactly. This matters when one Keycloak URL has `/auth` and another does not.
- The client must be in `aud`, or be `azp`.
- With `KEYCLOAK_REQUIRED_ROLE`, the role must be in `realm_access.roles` or `resource_access.<client>.roles`.

The keys are fetched at startup, and a URL that cannot be read stops the server. They are fetched again after the refresh interval. A token with an unknown `kid` (Keycloak rotated its keys) causes at most one extra fetch every 30 seconds. An `http://` certificate URL needs `KEYCLOAK_ALLOW_INSECURE_HTTP=true`; use HTTPS in production. For a Keycloak with a private CA, set `KEYCLOAK_TLS_CA_FILE`; `KEYCLOAK_TLS_INSECURE_SKIP_VERIFY=true` turns certificate verification off (see [TLS certificate verification](#tls-certificate-verification)). If `MINIG_API_KEY` is also set, that static key is still accepted beside tokens. A failed check answers 401 with `WWW-Authenticate: Bearer error="invalid_token"` and does not say which check failed. The same settings can go under `"keycloak"` in `~/.config/minig/config.json`, using the keys `enabled`, `certificate_url`, `issuer`, `client_id`, `required_role`, `jwks_refresh_interval` and `allow_insecure_http`.

Bind `0.0.0.0` only on a network you trust. The default host in config is `0.0.0.0`. Prefer `127.0.0.1` on a laptop.

### Confirm it is up

```bash
curl -s http://127.0.0.1:8090/v1/health
curl -s http://127.0.0.1:8090/v1/tools | head
```

`/v1/health` reports `status`, the configured model URL, and `workspace_mode`. `/v1/tools` lists each built-in tool with an MCP `inputSchema`.

### One-shot diagnosis

`prompt` and `goal` are the same field. `context_data` is any JSON object. It is appended to the prompt and, when the model runs `sandbox_python` without its own payload, written to `context.json` inside the scratch directory.

```bash
curl -s http://127.0.0.1:8090/v1/agent/run \
  -H "Authorization: Bearer change-me" \
  -H "Content-Type: application/json" \
  -H "X-LLM-Base-URL: http://127.0.0.1:8080" \
  -H "X-LLM-API-Key: llama-token" \
  -H "X-LLM-Model: qwen2.5-coder" \
  -d '{
    "prompt": "Decide if this spike should page someone.",
    "workspace_mode": "none",
    "allowed_tools": ["log_template_miner", "sandbox_python"],
    "context_data": {
      "service": "checkout",
      "logs": "ERROR pool exhausted\nERROR pool exhausted\nWARN retry"
    },
    "response_schema": {
      "type": "object",
      "required": ["severity", "root_cause", "should_alert"],
      "properties": {
        "severity": {"type": "string", "enum": ["critical", "high", "medium", "low", "info"]},
        "root_cause": {"type": "string"},
        "should_alert": {"type": "boolean"},
        "recommended_actions": {"type": "array", "items": {"type": "string"}}
      }
    },
    "llm_config": {"temperature": 0.1, "max_tokens": 800}
  }'
```

Response shape:

```json
{
  "run_id": "run-…",
  "status": "completed",
  "output": "…prose the model wrote…",
  "answer": "…same text, kept for older clients…",
  "structured_output": {
    "severity": "high",
    "root_cause": "connection pool exhausted",
    "should_alert": true
  },
  "tool_trace": [
    {"task_id": "t1", "tool": "log_template_miner", "args": "…", "output": "…", "error": ""}
  ],
  "usage": {"prompt_tokens": 0, "completion_tokens": 0, "total_tokens": 0, "tool_calls": 1},
  "duration_ms": 1200
}
```

Trust `structured_output` when you passed `response_schema`. The Python caller should branch on `should_alert` and ignore the prose.

`llm_config` fields are `base_url`, `api_key`, `model`, `temperature`, `max_tokens`. Headers override the body. The body overrides the process environment.

`allowed_tools` is optional. When it is set, tools outside the list are not registered for that call. Unknown names are ignored. An empty match is a 400.

`workspace_mode` on the request:

| Value | What that call can touch |
|---|---|
| `none` | HTTP, logs, Python sandbox, web, alerts, scratchpad. No project files. |
| `ephemeral` | Same tools plus file tools inside a new `/tmp/minig-run-<id>` that is deleted when the response finishes. |
| `local` | The workspace the server was started with. A `minig serve` that has no workspace rejects this. |

`POST /v1/run` is the same handler as `/v1/agent/run`.

### Stream the steps

`POST /v1/agent/stream` is `text/event-stream`. Events: `plan`, `tool_start`, `tool_result`, `token`, `final`, `error`. `final` is the same object as `/v1/agent/run`.

```bash
curl -N http://127.0.0.1:8090/v1/agent/stream \
  -H "Authorization: Bearer change-me" \
  -H "Content-Type: application/json" \
  -d '{"prompt":"Summarize the log line: ERROR disk full","workspace_mode":"none"}'
```

`POST /v1/run/stream` is the older stream. Its event names stay `plan_ready`, `task_start`, `tool_call`, `task_done`, and `done`.

### Incident shortcut

`POST /v1/triage` builds the prompt for you and always runs with `workspace_mode=none`. If you omit `response_schema`, minig asks for `severity`, `root_cause`, `recommended_actions`, `affected_components`, `should_alert`, and `alert_summary`.

```bash
curl -s http://127.0.0.1:8090/v1/triage \
  -H "Authorization: Bearer change-me" \
  -H "Content-Type: application/json" \
  -d '{
    "service_name": "checkout",
    "anomaly_window": "5m",
    "logs": "ERROR pool exhausted",
    "metrics": {"error_ratio": 0.18, "p99_ms": 2400},
    "alert_webhook_url": "https://hooks.example/alerts"
  }'
```

The model may call `alert_dispatch` when `alert_webhook_url` is set and it judges the severity high or critical. Your service can also ignore that and page from `structured_output` itself. Doing it in the caller is the more predictable option.

### Python client

[`examples/python_sre_client.py`](../examples/python_sre_client.py) calls both `/v1/agent/run` and `/v1/triage`.

```bash
export MINIG_URL="http://127.0.0.1:8090"
export MINIG_API_KEY="change-me"
export LLAMA_CPP_URL="http://127.0.0.1:8080"
export LLAMA_CPP_API_KEY=""          # omit or leave empty if llama-server has no token
export LLAMA_CPP_MODEL="local"
python3 examples/python_sre_client.py --service checkout
```

The script prints `should_alert`, `severity`, and `root_cause`. A watcher would open a ticket when `should_alert` is true.

### Project-aware HTTP API

`--serve` (the flag, not the `serve` subcommand) keeps `workspace_mode=local` and the `--workspace` you pass. Use this when a script should ask questions about a real checkout. Add `--write` if that script may edit files.

```bash
minig --serve --host 127.0.0.1 --port 8090 \
  --workspace /path/to/your/project \
  --write \
  --url http://127.0.0.1:8080
```

```bash
curl -s http://127.0.0.1:8090/v1/agent/run \
  -H "Content-Type: application/json" \
  -d '{"goal":"What does safety.NewWorkspace reject?","max_tasks":4}'
```

`minig serve --workspace /path/to/your/project` also keeps that directory, because passing `--workspace` cancels the headless default.

---

## 7. Scenario: built-in tools over MCP (`minig mcp`)

`minig mcp` is an MCP server on stdin/stdout (`initialize`, `notifications/initialized`, `tools/list`, `tools/call`). Another agent, or `minig --mcp`, can list and call the same tools. Writes are on unless `MINIG_ALLOW_WRITE=false`.

```bash
minig mcp --workspace /path/to/your/project
```

A client session looks like this (one JSON object per line):

```json
{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{}}}
```

```json
{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}
```

```json
{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"log_template_miner","arguments":{"logs":"ERROR a\nERROR a\nWARN b"}}}
```

Git status and PostgreSQL queries use the built-in `git` and `postgres` tools. Attach an external MCP server only for something minig does not ship. minig is the client:

```bash
minig --mcp "docker=mcp-server-docker" \
      --write \
      "Restart the api container if it is stopped"
```

Those remote tools are registered as `mcp_<server>_<tool>`. Repeat `--mcp` for more servers. `MINIG_MCP_SERVERS` is the same list, separated by `;`.

---

## 8. Tools

Headless tools are always available in `none` and `ephemeral` mode, and also in a local session.

| Tool | Use it for |
|---|---|
| `list_available_tools` | Names and one-line descriptions. Optional `category`: `files`, `git`, `data`, `agent`, `compute`, `ops`. |
| `get_tool_schema` | Parameter schema and one example for `tool_name`. |
| `think` | A private note before a risky step. It does not change files. |
| `plan` | `set`, `update`, or `list` the session task list. At most one item is `in_progress`. |
| `postgres` | `tables`, `describe`, `query`, `explain`. Reads are the default. Set `allow_mutation` only when writes are on. `DROP` / `ALTER` / `CREATE` / `TRUNCATE` are refused. Connect with `MINIG_PG_DSN` or `PGHOST`, `PGPORT`, `PGUSER`, `PGPASSWORD`, `PGDATABASE`, `PGSSLMODE`. |
| `observability_http` | `GET`/`POST`/`PUT` with headers, bearer or basic auth, query params, a `loki` or `prometheus` path helper, JSONPath, or a regex extract. HTTP 4xx/5xx is fed back so the model can fix the query. |
| `log_template_miner` | Turn raw logs into `<UUID>`, `<IP>`, `<NUM>`, `<TIMESTAMP>` templates with counts and a few stack traces. |
| `sandbox_python` | Run a Python script in `/tmp/minig-run-<id>`. `context_data` is `context.json`. The directory is removed when the script finishes. |
| `alert_dispatch` | POST a Slack, PagerDuty, Opsgenie, or custom webhook. Requires `webhook_url` and `summary`. |
| `web_fetch` | Download a URL and strip HTML to text. |
| `doc_extract` | Same idea for a runbook or OpenAPI doc, or for HTML you already have in `content`. |
| `session_scratchpad` | `set` / `get` / `list` / `delete` keys for this run only. Dropped when the HTTP request or process ends. |
| `web_search` | Search the web for an error message or an API (DuckDuckGo, or SearXNG with `MINIG_SEARCH_URL`). Paths, user names, and e-mail addresses are removed from the query. `MINIG_WEB_SEARCH=off` disables it. |
| `browser_check` | Render a URL in headless Chrome (`MINIG_CHROME` names the binary). The first line is `RESULT: PASS` or `RESULT: FAIL` with a blank page, uncaught exceptions, failed resources, or missing `expect_text`. |
| `json_doc` | Read a large JSON or OpenAPI document page by page, or by tag, schema, or operation. |
| `finish_task` | Ends a run only after the Verifier, or the UI build checks, have passed. |

Local tools, only when `workspace_mode` is `local` or `ephemeral`:

| Tool | When it is registered | Use it for |
|---|---|---|
| `list_dir` | always | List a directory inside the workspace |
| `read_range` | always | Numbered lines (default 120, max 400). Read this before `edit_file` |
| `search_text` | always | Case-insensitive substring search |
| `glob_files` | always | Glob such as `*.go` or `**/*.sql` |
| `file_info` | always | Size, line count, mode, mtime |
| `workspace_code` | always | `search` (ripgrep or a walker), `symbols`, `git_diff`, `git_log`, `read`. `patch` only if writes are on |
| `git` | always | `status`, `diff`, `log`, `show`, `blame`, `branch`. `add`, `commit`, and `checkout` only if writes are on |
| `git_insights` | always | `overview`, `hotspots`, `churn`, `history`, `coupling`, `largest`, `languages`, `compare`, `pickaxe` |
| `sql_analyze` | always | Schema from migrations, `.sql`, and `schema.prisma`; SQL in code; string-built SQL, `UPDATE`/`DELETE` without `WHERE`, missing keys and indexes |
| `log_analyze` | always | Workspace logs, `/var/log`, `MINIG_LOG_DIRS`, `docker:<container>`, `journal:<unit>`: levels, top errors, stack traces, HTTP status classes; `mode=filter` |
| `sys_inspect` | always | `ports`, `port`, `processes`, `resources`, `docker`, `versions` |
| `db_graphql` | always, except headless without a URL | Read the live database through its GraphQL service. Actions: `schemas`, `describe`, `rows` (at most 50), `introspect`, `call` (a query generated from the live schema), `query`. Never writes. Configured with `MINIG_DB_GRAPHQL_URL` (default `http://localhost:9500`; `/graphql` is tried when the root is not GraphQL; `off` disables it) and `MINIG_DB_GRAPHQL_AUTH` (the full `Authorization` value; the literal `{PlaceHolder}` is sent until it is set). The model cannot change either, and the value is redacted from output. `--serve` without a workspace has it only when the URL is set |
| `graphql` | always | `introspect` (queries, mutations, types that map to tables) or `query`. Mutations need `allow_mutation` and writes |
| `gitlab` | when configured | Read the listed GitLab projects. Actions: `search`, `file`, `tree`, `commits`, `commit`, `merge_requests`, `merge_request`. It sends only `GET` requests. [Setup](#gitlab-gitlab-and-lgtm-lgtm) |
| `lgtm` | when configured | Read logs, traces, and metrics. Actions: `labels`, `values`, `logs`, `traces`, `trace`, `metrics`. It sends only `GET` requests. [Setup](#gitlab-gitlab-and-lgtm-lgtm) |
| `create_file`, `mkdir` | `--write`, or `acp` / `mcp` | Create a file that must not already exist, or create a directory |
| `write_file`, `edit_file`, `append_file`, `delete_file` | `--write`, or `acp` / `mcp` | Overwrite, patch, append, or remove a file inside the workspace |
| `workspace_terminal` | same as writes | Run a shell command with the workspace as cwd. Commands such as `rm -rf /` are refused |
| `generate_ui` | same as writes | Scaffold a frontend from an OpenAPI document, only when the request asks to build a UI |

`acp` routes the file and terminal tools through the IDE when the IDE says it can handle them.

---

### TLS certificate verification

Every HTTPS connection minig makes verifies the server's certificate by default, and every one of them can be configured. For a private CA, give minig the CA file and keep verification on. To turn verification off, for example for a test Keycloak with a self-signed certificate, set the switch for that kind of connection, or the global switch for all of them.

| Connection | Prefix | Covers |
|---|---|---|
| Keycloak (protecting `minig serve`) | `KEYCLOAK` | The realm's certificate URL (`KEYCLOAK_CERTIFICATE_URL`) |
| Database service | `MINIG_DB_GRAPHQL` | The GraphQL service and its token endpoint (`MINIG_DB_GRAPHQL_TOKEN_URL`) |
| GitLab | `MINIG_GITLAB` | Every configured GitLab server |
| Observability | `MINIG_LGTM` | Grafana, Loki, Tempo and Mimir |
| Model server | `LLAMA_CPP` | An `https://` llama.cpp server, including `X-LLM-Base-URL` overrides |
| Web | `MINIG_WEB` | `web_fetch`, `doc_extract`, `web_search` (DuckDuckGo or `MINIG_SEARCH_URL`) |
| HTTP tool | `MINIG_HTTP` | `observability_http` |
| GraphQL tool | `MINIG_GRAPHQL` | The generic `graphql` tool |
| Alerts | `MINIG_ALERT` | `alert_dispatch` webhooks |
| Local checks | `MINIG_LOCAL` | The agent's checks of services it runs (build probes, API spec pages, `system_inspect` ports) |
| Browser | `MINIG_BROWSER` | Headless Chrome in `browser_check` and console checks. Only the skip switch applies; Chrome keeps its own certificate store |
| Everything above | `MINIG` | Used by every connection that has no setting of its own |

Each prefix takes two settings:

- `<PREFIX>_TLS_INSECURE_SKIP_VERIFY=true` turns verification off. `false` turns it on, even when the global `MINIG_TLS_INSECURE_SKIP_VERIFY=true` is set; empty follows the global setting. Any other value stops minig, or the tool, with an error that names the setting.
- `<PREFIX>_TLS_CA_FILE=/path/ca.pem` adds the PEM certificates in that file to the system's trusted CAs. A file without certificates is an error.

```bash
# A Keycloak with a private CA: verification stays on.
export KEYCLOAK_TLS_CA_FILE=/etc/ssl/private-ca.pem
# A company proxy that re-signs all HTTPS traffic: trust its CA everywhere.
export MINIG_TLS_CA_FILE=/etc/ssl/company-proxy-ca.pem
# A test GraphQL service and its Keycloak with self-signed certificates.
export MINIG_DB_GRAPHQL_TLS_INSECURE_SKIP_VERIFY=true
# Everything off except the model server (test machine only).
export MINIG_TLS_INSECURE_SKIP_VERIFY=true
export LLAMA_CPP_TLS_INSECURE_SKIP_VERIFY=false
```

With verification off, anyone on the network path can read and change that traffic, including client secrets, tokens and the pages the agent reads. minig prints a warning on stderr the first time each kind of connection is made without verification; editors show it in the agent's log. Prefer a CA file over turning verification off, and prefer one prefix over the global switch. These settings are read from the environment only, not from `config.json`.

These settings are about certificates. A plain `http://` URL for Keycloak or a token endpoint has its own opt-in: `KEYCLOAK_ALLOW_INSECURE_HTTP` and `MINIG_DB_GRAPHQL_ALLOW_INSECURE_HTTP`.

### Database service (`db_graphql`)

The service's schema can be browsed at `http://localhost:9500/graphiql`; requests go to `http://localhost:9500/graphql`. `db_graphql` introspects that schema and generates its queries from it. The same data is available through a built-in action or through `action=query`:

| Need | Built-in arguments | GraphQL for `action=query` |
|---|---|---|
| Schemas and tables (add `"refresh":true` after a migration) | `{"action":"schemas"}` | `query { schemas { name tables { name kind } } }` |
| Table details | `{"action":"describe","schema":"public","table":"users"}` | `query { table(schema: "public", name: "users") { columns { name dataType nullable primaryKey } } }` |
| Records | `{"action":"rows","schema":"public","table":"users","columns":["id"],"limit":20,"offset":0}` | `query { rows(schema: "public", table: "users", limit: 20, offset: 0) { columns { name dataType } rows { fields { name value isNull } } } }` |

The service has these three operations:

```graphql
schemas(refresh: Boolean)
table(schema: String!, name: String!)
rows(schema: String!, table: String!, columns: [String!], filters: [FilterInput!], orderBy: [OrderByInput!], limit: Int, offset: Int)
```

A filter is `{"column":"id","operator":"GTE","value":1}` and an order is `{"column":"id","direction":"DESC"}`. Operators: `EQ`, `NE`, `LT`, `LTE`, `GT`, `GTE`, `LIKE`, `ILIKE`, `IN`, `IS_NULL`, `IS_NOT_NULL`. In the built-in `rows` action the order argument is `order_by`; in GraphQL it is `orderBy`.

Prefer the built-in actions: their output is shorter, and `describe` includes foreign keys. Planning reads table structure only. Row values go to the model and into the step records under `.minig/`, so name the `columns` you need on tables that hold personal data or secrets.

#### Logging in with client credentials

When the service is protected by Keycloak (db-introspect with `KEYCLOAK_*` set), a fixed token in `MINIG_DB_GRAPHQL_AUTH` stops working when it expires, usually after 5 minutes. Give minig a client instead, and it gets its own tokens with the OAuth2 client credentials grant:

```bash
export MINIG_DB_GRAPHQL_TOKEN_URL="https://keycloak.example.com/realms/<realm>/protocol/openid-connect/token"
export MINIG_DB_GRAPHQL_CLIENT_ID="minig-svc"
export MINIG_DB_GRAPHQL_CLIENT_SECRET="<client secret>"      # or MINIG_DB_GRAPHQL_CLIENT_SECRET_FILE=/path/to/secret
# export MINIG_DB_GRAPHQL_SCOPE="openid"                    # optional
```

How it behaves:

- The token is fetched on the first database call and kept until 30 seconds before it expires (`expires_in`), then fetched again. A new prompt does not fetch a new token while the old one is valid.
- When the service answers `401`, the token is dropped and a new one is fetched once (Keycloak revoked it, or rotated its keys). A `403` is not retried: the token is valid but lacks permission.
- The client ID and secret go in the form body (`client_secret_post`), which Keycloak's default client authenticator accepts. Redirects are not followed, so the secret only goes to the configured URL.
- The token URL must be HTTPS, except on `localhost`. For a trusted internal `http://` Keycloak, set `MINIG_DB_GRAPHQL_ALLOW_INSECURE_HTTP=true`.
- These settings take precedence over `MINIG_DB_GRAPHQL_AUTH`. If only some of them are set, every database call fails with a message that names what is missing.
- The token and the secret are redacted from tool output, and the model never sees them.

**In Keycloak:** create a confidential client (Client authentication on) with **Service accounts roles** enabled; the standard flow can stay off. Give its service account the roles db-introspect requires (`KEYCLOAK_REQUIRED_ROLE` there). db-introspect accepts a token whose `azp` or `aud` is its own `KEYCLOAK_CLIENT_ID`: either use that same client for minig, or add an audience mapper to minig's client that puts db-introspect's client ID into `aud`.

**In Zed:**

```json
"env": {
  "LLAMA_CPP_URL": "http://127.0.0.1:8080",
  "MINIG_DB_GRAPHQL_URL": "http://localhost:9500",
  "MINIG_DB_GRAPHQL_TOKEN_URL": "https://keycloak.example.com/realms/<realm>/protocol/openid-connect/token",
  "MINIG_DB_GRAPHQL_CLIENT_ID": "minig-svc",
  "MINIG_DB_GRAPHQL_CLIENT_SECRET": "<client secret>"
}
```

Remove `MINIG_DB_GRAPHQL_AUTH` from that block; it is not used when a client is set.

#### Questions in plain words

A question of up to 800 characters about stored data is answered from the database without naming `db_graphql`:

| You ask | What happens |
|---|---|
| `can you give me the superuser details, like roles, groups and scopes` | `find`, then `related` for each kind of detail |
| `which users have the superadmin scope?` | the same relations, read the other way |
| `how many users are there in blue_admin, per provider?` | every matching row is read, and Go counts them |
| `which tables are in shipping_portal?` | the list of tables |
| `what columns does the bookings table have?` | columns, types, keys, and references |

- **Choosing the schema.** When several schemas have the same tables, the model picks one. The answer names the tables it used and the other schemas that have them. Name a schema to choose it. A follow-up is given the earlier task, so it can keep the same schema; this needs `--write` or an editor.
- **Relations** come from foreign keys. A link through two link tables counts as belonging only when their names point the same way: `user_groups` then `group_scopes` gives a user the scopes of their groups. When the names point in opposite directions (a user and a group that hold the same scope), the route is not followed, and the answer says so. When the names settle nothing, the heading says "connected to". This relies on link tables being named owner first. It shows what the data says, not what your application enforces, such as `active` or `disabled`.
- **Limits.** 24 lookups, 500 rows for one lookup, 10,000 rows for a count or total, 200 rows shown per table, and 500 column searches in one `find`. `find` does not search numbers, dates, or JSON. Results known to be cut short are marked as partial, and the run is `incomplete`.
- **Secrets.** Protection goes by name. It covers columns, tables, and fields inside JSON; a JSON value that cannot be read is hidden. It does not recognise a secret under an ordinary name, such as a settings row whose `value` column holds a password. Restrict those tables in the database service. Direct calls to the `db_graphql` tool do not have this protection.
- **What is stored.** Rows go to the model. They stay out of the step records, but the first 800 characters of the answer and the search words are saved in `.minig/history.json` when writes are on. The GraphQL requests in the answer contain the values used in filters, such as ids.
- **Other sources.** The database step is skipped when the request names another tool (such as `read_range`) or a URL on another host or port, or asks for a change. To turn it off, set `MINIG_DB_GRAPHQL_URL=off`. When the service cannot be reached, the request continues without it.

### GitLab (`gitlab`) and LGTM (`lgtm`)

Each tool appears only when one of its settings is present. Put the settings where minig starts: the `env` block of your editor, your shell, or the service's environment. Restart minig after a change.

**GitLab**

```bash
export MINIG_GITLAB_URL="https://gitlab.example.com"
export MINIG_GITLAB_TOKEN="<token>"
export MINIG_GITLAB_PROJECTS="platform/auth-service,platform/gateway"

# A second server:
export MINIG_GITLAB_URL_2="https://gitlab.other.example"
export MINIG_GITLAB_TOKEN_2="<token>"
export MINIG_GITLAB_PROJECTS_2="team/portal"
```

- **Token:** use one with only the `read_api` scope, from a user or project whose role can read the code. `read_repository` alone does not cover code search and merge requests. Give it an end date.
- **Projects:** use the full path (`group/project`) or the numeric id, not only the project's name. Nothing else is read, even when the token could read more. A name may appear only once across all servers.
- Code search uses the default branch unless `ref` is given. What it finds depends on your GitLab version, plan, and search settings.

**LGTM through Grafana** (the simplest way)

```bash
export MINIG_GRAFANA_URL="https://grafana.example.com"
export MINIG_GRAFANA_TOKEN="<service account token>"
```

- **Token:** the service account needs `datasources:query` for the Loki, Tempo, and Mimir data sources. It also needs `datasources:read` to find them, unless you set their uids. Give it nothing else. Which roles include these permissions depends on your Grafana edition.
- When there are several data sources of one type, the one marked as default is used. Otherwise, set `MINIG_GRAFANA_LOKI_UID`, `MINIG_GRAFANA_TEMPO_UID`, or `MINIG_GRAFANA_MIMIR_UID`. The error message lists the choices. Mimir is a data source of the type Prometheus in Grafana.
- The proxy works with data sources that Grafana's server reaches. Recent Grafana documentation marks its older HTTP APIs as deprecated, so check the proxy again after a Grafana upgrade, or connect directly.

**LGTM without Grafana**

```bash
export MINIG_LOKI_URL="http://loki.internal:3100"
export MINIG_LOKI_AUTH="Bearer <token>"      # the full header value, if it needs one
export MINIG_LOKI_TENANT="team-a"            # only with several tenants
export MINIG_TEMPO_URL="http://tempo.internal:3200"
export MINIG_MIMIR_URL="http://mimir.internal:8080/prometheus"   # with its prefix
```

A direct address is used instead of Grafana for that service. A token is sent only to the address it was set for.

**Protection.** Both tools send only `GET` requests, do not follow redirects, and remove their own tokens from results. Recognised secrets are masked. `lgtm` also masks recognised personal data, and `gitlab` masks email addresses. Files that hold secrets, such as `.env` and `*.pem`, are not read. Masking uses patterns and names, so it can miss a secret. Use `https://` for every server that is not on a trusted network, because `http://` sends the token unprotected.

**Limits**

| What | Limit |
|---|---|
| Time window | One hour by default, seven days at most |
| Log lines | The newest 60 by default, at most 200 |
| Traces and spans | 20 traces in a search; 60 spans of one trace, failed ones first |
| Metrics | 20 series, each as first, lowest, highest, and last value |
| GitLab lists | The first page: 20 search results, commits, or merge requests |
| File and changes | 120 lines of a file; 160 changed lines in up to 50 files |

A result that is cut says so.

#### Why can someone not log in?

```text
clerk cannot log in since 2026-01-31 11:05 +03:00. They see "401 invalid issuer". Find out why.
```

minig works with the sources it has. The database alone is enough to start, and the answer names everything that was not checked. A report that is longer than 800 characters (up to 4,000) or that contains a URL needs `gitlab` or `lgtm`.

1. **Identify.** The account, time, error, and ids are taken from the report. A value that the report does not contain is dropped. minig searches 15 minutes before and after the stated time. For "since" a time, it searches from 15 minutes before that time until now. Without a usable time, it searches the last 24 hours. A vague time such as "this morning" may not be understood, so give the hour.
2. **Account (GraphQL).** Whether the account exists, its state, and its roles, groups, and scopes, each labelled as the account's own, such as "the account's groups (… through user_groups): 5 row(s)" or "roles: none". Records elsewhere that only contain the same word, such as a group description, are left out. If several accounts match, the answer says so.
3. **Logs, traces, and metrics (LGTM).** The model chooses from the real log labels and values. A trace named in the report is read first, and other traces only when their id is in an earlier result. If the first log search finds nothing, the model is told to try another one. Lines from a search that did not require the account's identifier are marked to the model as possibly other people's.
4. **Code and changes (GitLab).** Code search, files, and the commits and merge requests of the 14 days before the failure. Files, commits, and merge requests are opened only after a result shows them. Searches for the account's known identifiers or recognised personal data are refused. Commits after the searched window are left out. A merge request can be newer, so compare its merge time with the failure.
5. **Findings.** What is happening, the evidence, the most likely causes, what is not confirmed, and what to check next. A point is written once, also when the model repeats it in other words or it is already under "Not checked".

The model chooses the lookups and writes the conclusions, so **read the cited lines before you act**. A cited log line shows that something happened, but minig cannot check that it proves the cause. When the report names an account, a request, or a trace, a cause is confirmed only with a line that is known to be about it: a line from a log search that required one of its identifiers, or that trace. A failure of someone else that looks the same is marked as likely, and the answer says when no line for the account was found. The model's own sentences can still be wrong: in one test it wrote that an account had roles while the cited result said "roles: none", and it repeated a claim that came only from a log line written to mislead it, under "Not confirmed". A value such as `disabled` is stored state, and only the code decides whether it blocks a login. A change just before a failure can be a coincidence. If a step could not be completed, the run is `incomplete`.

Progress, findings, and saved steps are masked. With writes on, `.minig/history.json` also keeps **your own report, as you wrote it**.

## 9. Limits and safety

Defaults are aimed at a 7B model on a 16K context:

- 40 steps per run (fix, retry, and verify steps count), 16 tool turns per step
- 16,384 tokens of context per step, 262,144 tokens for the whole run
- Tool output capped (default 8 KiB) and then truncated again to fit the task window
- Model HTTP timeout 45s, tool timeout 10s
- Temperature 0.1

Lower `--ctx-tokens` if the model was started with a smaller `--ctx-size`. A prompt that does not fit fails that task instead of overflowing the GPU context.

File tools resolve every path under the workspace root and reject symlink escapes. `none` never opens that root. Python and ephemeral work use a private directory under the system temp dir and delete it afterward.

`MINIG_API_KEY` protects minig's own HTTP API. `LLAMA_CPP_API_KEY` protects the model server. They are different secrets.

---

## 10. When something fails

| What you see | What to change |
|---|---|
| `llama URL must use localhost` | The URL is not loopback. Pass `--allow-remote`, or use `127.0.0.1`. |
| `address already in use` on serve | `llama-server` is already on that port. Start minig with `--port 8090`. |
| HTTP 401 from minig | Send `Authorization: Bearer` with the same value as `MINIG_API_KEY`, or a Keycloak access token for the configured issuer and client when Keycloak protection is on. `/v1/health` does not need it. |
| `goal or prompt is required` | The JSON body needs `prompt` or `goal`. |
| `this server has no local workspace` | The request asked for `workspace_mode=local` but the process was started with `minig serve` and no `--workspace`. |
| `allowed_tools matched no registered tools` | The names are not in this mode. `write_file` does not exist in `none`. |
| `structured_output` missing | The model never produced JSON that matched `response_schema`. Read `output` and the `error` field, then tighten the prompt or schema. |
| Tool trace `error` on `sandbox_python` | `python3` is missing, or the script exited non-zero. The stderr is in the error string. |
| IDE session never answers | `LLAMA_CPP_URL` in the IDE `env` is wrong, or `minig` is not on the PATH the editor uses. Run `minig --url … --health` with the same URL. |
| Edits do not appear in `minig acp` | The IDE client did not advertise `fs.writeTextFile`, or it denied the write. Check the editor permission prompt. |
| `Completion check: NOT met` in the answer | A check failed: nothing changed, a requested test is missing, a step's `done_when` was not met, or the answer claimed a change no step made. The line says which. Send `continue` to resume from the first unfinished step. |
| `Stopped at the step limit (40)` | The run used every step. Send `continue`, or raise `--max-tasks` / `MINIG_MAX_MICRO_TASKS` (up to 80). |
| `Nothing was written, because no plan was approved` | The last plan and its problems are in the answer and `.minig/PLAN.md`. If the first line says `planning stopped in round …`, the model server failed or restarted, or the token budget ran out. Run it again, or say more in the request, for example with `Done When:` and `Constraints:`. |
| `port … is already used by another program` | Free the port or name another one, then say `continue`. minig never stops a program it did not start. |
| `refused the Authorization header` | Set `MINIG_DB_GRAPHQL_AUTH` to the full header value, or set a client for the client credentials grant, then restart minig. |
| `refused the access token from MINIG_DB_GRAPHQL_TOKEN_URL` | Keycloak issued a token, but the service did not accept it. Give the client's service account the required role, and make db-introspect's client ID appear in `aud` or `azp`. |
| `x509: certificate signed by unknown authority` | The service uses a private CA: set `<PREFIX>_TLS_CA_FILE` to it, or, for a test setup only, `<PREFIX>_TLS_INSECURE_SKIP_VERIFY=true`. See [TLS certificate verification](#tls-certificate-verification). |
| `database service login: the token endpoint refused the client` | Wrong client ID or secret, Client authentication off, or Service accounts roles not enabled on the client. |
| `continue` starts a new task instead of resuming | No unfinished task is recorded. History is written only with writes on in `local` mode; a CLI run needs `--write`. |
| The agent made a commit you did not ask for | Rebuild: commit, push, tag, deploy, and pull-request steps are now dropped unless the request asks for them. |
| Old behavior in the IDE after an update | The editor still runs the old `minig acp` process. Restart the agent server. |
| You need to see what the model replied | `MINIG_DEBUG_WORKER=1` (replies) or `=2` (replies and prompts); `MINIG_DEBUG_PLAN=1` for plans and step verdicts. |

---

## Related pages

- [`technical.md`](./technical.md) — package map, run loop, and how to change the code
- [`inside-the-hood.md`](./inside-the-hood.md) — one prompt traced through the code, stage by stage
- [`../summary.md`](../summary.md) — the one-page specification
- [`client-integration.md`](./client-integration.md) — build a browser UI for minig
- [`ide-setup.md`](./ide-setup.md) — the IDE and `curl` snippets alone
- [`../examples/python_sre_client.py`](../examples/python_sre_client.py) — a runnable Python caller
- [`../README.md`](../README.md) — build, flags, and the HTTP examples
- [`../AGENT.md`](../AGENT.md) — prompt and safety design
- [`../ARCHITECTURE.md`](../ARCHITECTURE.md) — how to add a tool or a model backend
