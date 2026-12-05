# Technical documentation

This is the map of the `minig` codebase: how a run moves through the process, which package owns which decision, and how to change the code without breaking the two modes (local agent and headless service). Operator setup lives in [`agent-guide.md`](./agent-guide.md). Prompt wording and the original safety contract live in [`../AGENT.md`](../AGENT.md).

The module path is `github.com/semay-cli/minig-v0`. The Go version in `go.mod` is the language version this tree builds with. There are no third-party Go dependencies. Everything under `internal/` is unreachable from other modules.

---

## 1. How to read the code

Read in this order. Each step is one package and answers one question.

1. `cli.go` (package `minig` at the repo root; `cmd/minig/main.go` only calls `minig.Main`) — which command was typed, and which objects get built before any model call.
2. `internal/config/config.go` — which knobs exist and which values are illegal.
3. `internal/command/command.go` — slash commands: which ones Go answers and which ones go to the engine.
4. `internal/agent/types.go`, then `engine.go`, then `planner.go` — the only place a goal becomes tool calls and a final answer.
5. `internal/agent/session.go`, `evidence.go`, `stages.go`, `stepcheck.go` — the four run stages: session routing, evidence, the fixed prompt, and step verification with the fix loop (section 5.1).
6. `internal/tool/tool.go` — the `Tool` interface and the registry that times out and truncates every call.
7. `internal/tool/builtin/builtin.go` — `RegisterHeadless` and `RegisterAll`, the switch between “no project” and “this checkout”.
8. `internal/llm/llm.go` and `internal/llm/llamacpp/client.go` — the HTTP contract with `llama-server`.
9. `internal/server/server.go` — one HTTP request becomes one `Engine.RunWithConfig`.
10. `internal/acp/server.go` and `internal/mcpserver/server.go` — the two stdin/stdout protocols.
11. `internal/safety/safety.go` and `sandbox.go` — path containment and `/tmp/minig-run-<id>`.

Tests sit next to the file they lock down. When a comment and a test disagree, trust the test and the function it calls.

Dependency direction is one way:

```text
cmd/minig
  → acp, command, mcpserver, server, agent, config, llm/llamacpp, tool, tool/builtin, tool/mcp, safety, ui

server, acp
  → agent, command, config, llm, tool, tool/builtin, safety

command
  → checkpoint

agent
  → budget, checkpoint, config, jsonschema, llm, textutil, tool, tool/builtin

tool/builtin
  → safety, textutil, tool

tool, tool/mcp
  → llm, textutil

llm/llamacpp
  → llm, textutil
```

`agent` imports `tool/builtin` for context helpers (`CompressLogs`, `WithRunContextData`, the scratchpad session key, the IDE delegate key, `WebSearch` for evidence). New agent logic should stay on the `tool.Tool` interface. Do not import `server`, `acp`, or `cmd` from `internal/`.

---

## 2. Repository map

```text
minig-v0/
├── minig.go, server.go, run.go # public library API: Config, Options, NewServer, RunGoal, ServeACP/MCP (docs/library.md)
├── cli.go                    # the command line (Main, RunCLI): flags, modes; serve goes through NewServer
├── *_test.go                 # CLI, dual-mode and library tests
├── cmd/minig/                # main.go: func main() { minig.Main() }
├── internal/
│   ├── agent/                 # route → evidence → plan → isolated, verified tasks → synthesis
│   ├── budget/                # run-wide token ledger and per-task step counter
│   ├── checkpoint/            # .minig/state.json (goal hash, milestones, last verdict)
│   ├── command/               # slash commands (/help … /agentmd, /compact)
│   ├── config/                # defaults, file, environment, Validate
│   ├── jsonschema/            # subset of JSON Schema used on structured_output
│   ├── llm/                   # Provider, Message, ToolCall; mock.go for tests
│   │   └── llamacpp/          # /v1/chat/completions, /health, /props, tool-call fallback
│   ├── safety/                # Workspace path jail; Sandbox temp dirs
│   ├── server/                # HTTP routes, auth, triage, per-request LLM override
│   ├── acp/                   # Agent Client Protocol JSON-RPC on stdin/stdout
│   ├── mcpserver/             # built-in tools exposed as an MCP server
│   ├── textutil/              # truncation, token estimate, line slice, <think> strip
│   ├── tool/
│   │   ├── tool.go            # Tool interface, Registry, MCP descriptors
│   │   ├── builtin/           # in-process tools
│   │   └── mcp/               # MCP client (minig launches an external server)
│   └── ui/                    # stderr progress and stdout answer / JSON
├── docs/                      # this file, agent-guide.md, ide-setup.md, inside-the-hood.md
├── examples/python_sre_client.py
├── configs/ide/               # Zed, JetBrains, VS Code samples (full env)
├── configs/minig/config.json  # sample ~/.config/minig/config.json
├── deploy/                    # minigctl, minig-serve.sh, minig.service, minig.env.example
├── Dockerfile, compose.yaml   # minig serve in a container
├── internal/tlsconf/          # certificate verification settings per service
├── AGENT.md                   # prompt and safety design notes
├── ARCHITECTURE.md            # earlier stage write-up; this file is the current map
├── summary.md                 # one-page technical specification
└── Makefile
```

| Package | Owns | Does not own |
|---|---|---|
| `main` | flag parse, signal context, which registry to build, process lifetime | task loop, tool implementations |
| `config` | bounds and URL shape | reading files inside a workspace |
| `agent` | session routing, evidence, planning, task isolation, step checks, fix loop, completion gates, events | HTTP, stdin framing |
| `command` | slash-command names, help text, the static answers, which commands need the engine | running the model |
| `checkpoint` | the `.minig/state.json` schema and its load/save | deciding what is pending |
| `budget` | counters and the errors the loop treats as fatal | pricing or GPU memory |
| `llm` | chat request/response types | which model binary is installed |
| `llamacpp` | wire format, bearer header, textual tool-call fallback | the agent loop |
| `tool` | allowlist, timeout, output cap, MCP JSON shape | what a tool does |
| `builtin` | each tool’s arguments and side effects | when the model decides to call it |
| `safety` | canonical paths, symlink rejection, temp sandbox | git policy |
| `server` | routes, auth middleware, per-request overrides, SSE names | planning |
| `acp` | IDE session and client RPC (`fs/*`, `terminal/create`) | file parsing of Go |
| `mcpserver` | MCP `initialize`, `tools/list`, `tools/call` | namespacing remote tools |
| `tool/mcp` | spawning and calling an external MCP server | serving MCP |
| `jsonschema` | `type`, `required`, `properties`, `items`, `enum` | the full JSON Schema spec |
| `ui` | human and `--json` rendering | event production |
| `textutil` | byte-safe string cuts | log template mining (`builtin.CompressLogs`) |

---

## 3. Process entry

`main` installs a signal context (`Interrupt`, `SIGTERM`) and calls `run`. Tests call `run` or `runIO` with buffers so they never need the real stdin of the test process.

`runIO` (`cli.go`):

1. `config.LoadFromEnv()`.
2. If the first argument is `serve`, `acp`, or `mcp`, that word is the subcommand and the rest is flags. A goal that starts with those words must be quoted after a flag, or it will be taken as the subcommand.
3. Parse flags. `--help` returns nil.
4. Adjust mode:
   - `serve` with no `--workspace`, no `--workspace-mode`, and no `MINIG_WORKSPACE_MODE` forces `workspace_mode=none` and clears the workspace root.
   - `acp` and `mcp` turn writes on unless `--write` was passed or `MINIG_ALLOW_WRITE` is set.
   - A one-shot goal in `local` mode with no `--workspace` and no `MINIG_WORKSPACE` goes through `agent.ResolveWorkspace`: a directory named in the prompt wins, then the nearest folder holding `.minig/plan.json` (the current folder, a parent, or a subfolder). Otherwise it stays in the current folder.
5. `cfg.Validate()`.
6. Dispatch.

```text
argv
  ├─ mcp  → buildToolRegistry → optional external MCP clients → mcpserver.Serve
  ├─ acp  → llamacpp client → acp.Server.Serve
  ├─ --health → client.CheckHealth, print, exit
  ├─ serve or --serve → buildToolRegistry(forServe=true) → HTTP server until ctx cancel
  ├─ /command (static) → runSlash → command.Execute, no model call
  └─ goal text or /agentmd, /compact → buildToolRegistry → agent.Engine.Run → ui.Renderer
```

`command.IsSlash(text) && !command.NeedsEngine(text)` is the split. `/help`, `/tools`, `/status`, `/clear`, `/plan`, `/verify`, and `/resume` are answered in Go from the registry and `.minig/state.json`. `/agentmd` and `/compact` are marked `engine: true`, so they go to `Engine.Run` like a goal, and `engineCommand` in `session.go` picks them up there. ACP uses the same split per prompt and advertises every command through `command.Advertised()` in `availableCommands`.

`buildToolRegistry`:

- `workspace_mode=none`, or a serve process in `ephemeral` mode: `builtin.RegisterHeadless` only. No `safety.NewWorkspace`, so startup does not stat the current directory.
- `ephemeral` on a one-shot CLI run: `safety.NewSandbox`, then `RegisterAll` rooted at that directory. The cleanup func removes it when `runIO` returns.
- `local`: `safety.NewWorkspace(cfg.WorkspaceRoot)` then `RegisterAll`. Write tools and `workspace_terminal` are added only when `AllowWrite` is true.

`attachExternalMCP` parses each `--mcp` spec (`name=command args`), spawns `tool/mcp.Client`, and registers remote tools as `mcp_<server>_<tool>`. The returned cleanup closes those processes.

The HTTP server listens on `net.JoinHostPort(host, port)`. Shutdown on context cancel uses a 3 second `http.Server.Shutdown`.

---

## 4. Configuration logic

`config.Default` sets the numbers (16 task steps, 40 tasks, 16384 task tokens, 262144 run tokens, 8 KiB tool output, 45s model timeout, 10s tool timeout, temperature 0.1, two retries, writes off, loopback model URL only, `MaxAuthorPasses` 0 = keep going until done or cancelled).

`LoadFromEnv` overlays three layers, later winning:

1. `~/.config/minig/config.json` unmarshaled into `Config`. A missing file is ignored. Invalid JSON is ignored at this step because the error from `json.Unmarshal` is discarded. `Validate` still runs afterward and rejects an empty model or a bad URL.
2. `LLAMA_CPP_*`, then `MINIG_*` (the `MINIG_` name wins when both exist).
3. Flags in `runIO`, applied by `flag` on top of the struct.

`Validate` is the gate every engine and every server request repeats:

- Model URL must be `http` or `https`, with a host, and with no userinfo, query, or fragment. Non-loopback hosts fail until `AllowRemoteLLM` is true. Per-request overrides in the HTTP server call `llamacpp.NewClientWithAuth(..., allowRemote=true)` so a caller can name a remote llama.cpp without flipping the process flag.
- `workspace_mode` is `local`, `none`, or `ephemeral`. `none` may have an empty root. The other modes require a directory that `filepath.Abs` can resolve.
- Numeric bounds are hard: tasks 1–80, steps 1–48, task tokens at least 256, run tokens at least the task tokens, tool output 256–1 MiB, temperature 0–2, retries 0–5, optional `max_completion_tokens` 16–4096 when set.

Do not bypass `Validate` to “just try” a request. The HTTP layer turns a validation error into HTTP 400.

---

## 5. Agent loop

`agent.Engine` holds `config.Config`, an `llm.Provider`, a `tool.Registry`, and an optional `Observer`. `NewEngine` validates the config and rejects a nil provider or registry.

### 5.1 `Run`

A run has four stages. Go stores state, runs commands, and decides pass or fail; the model restates the request, plans, and writes the code.

```text
goal
  → textutil.CompactWhitespace          empty goal is an error
  → WithBoard, scratchpad session, withSession, requestKey (the raw request for later checks)
  → budget.NewLedger
  STAGE 0 — commands and routing
  → engineCommand                       /agentmd → agentMDCommand, /compact → compactCommand
  → continuation / wantsAuthorLoop      saved UI build plan → runAuthorUntilDone (author.go)
  → routeSession                        continue | related | new, recorded in .minig/history.json
  → continue:  resumeTasks              first step not done; finished steps are prior results
     replay:   milestoneReplay          "rerun the last N milestones of <file>" → locked task list
     otherwise:
       ingest / workingGoal             a request over 800 chars is read part by part
  STAGE 1 — evidence
       gatherEvidence                   COMPACT_CONTEXT, AGENTS.md or README, code search,
                                        related tests, entry points, web search for a quoted error
  STAGE 2 — plan before act (5.1.4)
       writes on:  analyse, research     requirements, scope, web pages
                   deepPlan              change or project: no approved plan → stop
                   buildFromPlan         project: build, check, return
                   planWith              change or answer: up to 3 tasks
       read-only:  planFirst             "fixed" restatement + up to 3 tasks;
                                         planned again if it asks for research
         splitAtomic, dropUnaskedWork, bindEditTools, defaultDoneWhen, orderDAG
       imperativeChange                 "fix/add/change…" wording forces type=coding
       writeActiveTask                  .minig/active_task.md
  STAGE 3 — execute, verify, fix
  → for task in order (the slice grows):
        tracker.sync                    history updated before every step
        ledger.StartTask                step limit → stop and report, not an error
        executeMicroTask                fresh state prompt, one bound schema, file view for edits
        checkStep                       done_when check (change requests only)
        fixAndRetry                     real error → fix step + rerun of the step (≤2 rounds)
        recoverFailedTask               bind the named tool, or split into ≤3 steps once
        replanRest                      re-plan the remaining steps (≤3 per run)
        followUpTasks, DocRemainder     planned commands, remaining document pages
        next slice                      planTasks when the planner said more
        verifyTask                      end-to-end check; checkCommands forced when the request implies them
        completion check                requiredEvidence, noChangeGap, noTestGap, outcomeGap
  → verifyAndPatch                      only when files changed (verify.go)
  → saveCheckpoint, tracker.finish      .minig/state.json, .minig/history.json
  → one task: its output is the answer; else synthesize (or assembleFallbackAnswer)
  → status gates                        unverified | incomplete when a check failed
```

`maxSliceTasks` is 3: the planner plans the next three actions, and the loop asks for more when the last one finishes. A run ends when the planner has nothing more, the completion check passes, or the step limit (`MaxMicroTasks`) is reached. The step limit marks the run `incomplete` with the step it stopped before.

### 5.1.1 Stage 0: sessions (`session.go`, `command.go`)

`.minig/history.json` is a `taskHistory`: the active task id, the last session `COMPACT_CONTEXT`, and up to 40 `TaskRecord`s. Each record holds the request, the fixed prompt, the brief, every step (`goal`, `done_when`, tools, `done|failed|pending`, result), files changed, decisions, open issues, the answer, and related task ids. `taskTracker.sync` rewrites it before every step, and `finish` records the status and open issues. It is written only when `checkpointEnabled()` is true: `AllowWrite`, `local` mode, and a workspace root. A read-only CLI run never creates `.minig/`.

`routeSession` decides the route without a model call where it can:

| Route | When | What happens |
|---|---|---|
| `continue` | `continuePrompt` matches (`continue`, `keep going`, `next`, `resume`…) and an unfinished task exists | The task is reactivated. `resumeTasks` returns its pending steps; finished steps become prior results marked `met (earlier run)`. With no pending steps the planner is asked to finish the task's open issues. |
| `related` | The prompt names a file an earlier task changed (`fileOverlap`), or back-referencing wording (`refersBack`), shared keywords (`wordOverlap`), or an unfinished last task, that the model confirms (`relateSystemPrompt`) | A new task record, with `COMPACT_CONTEXT` of up to three related tasks passed to evidence gathering. |
| `related` (correction) | The last unfinished task never ran a step or changed a file, and `addsTo` (`addsToSystemPrompt`, with the whole earlier request) says `adds_to_it` | `route.clarified` makes the goal the earlier request plus "Added by the user afterwards: …". A live session planned a correction alone and got a made-up "Hello, World!" goal; the general relation question called it unrelated in every replay, and this one called it a correction in every replay. |
| `new` | Anything else | A fresh task. No model call, unless the last task is unfinished. |

History is one file per project. ACP passes its session id: `continue` prefers that chat's unfinished task and falls back to the latest unfinished task among the last six, and `/compact` summarizes that chat's tasks (or the last eight when it has none). A CLI run has no session id, so it sees the whole project history.

`compactContext` renders tasks, changed files, decisions, and open issues deterministically. Over 2400 bytes, the model compresses it (`compressSystemPrompt`), and the result is rejected if it names a path the records do not. `/compact` writes it to `.minig/compact_context.md` and stores it in the history.

`/agentmd` (`agentmd.go`) collects `repoFacts`: layout, languages, `package.json` scripts, `go.mod`, other manifests, Makefile targets, compose services, Dockerfile, configs, CI `run:` lines, test layout, README/CONTRIBUTING heads, commit subjects, `.env.example` keys. The model writes `AGENTS.md` from those facts (or updates the existing one). `ungrounded` lists every backticked command whose runner is not in the facts and every path that does not exist; one repair call gets that list, and anything still ungrounded is removed by `dropUngrounded`. The file is written through the registry's `write_file`, so ACP shows it as an editor write. With writes off, the content is returned instead.

### 5.1.2 Stage 1: evidence (`evidence.go`)

`gatherEvidence` builds `EVIDENCE_SUMMARY` (at most 4200 bytes) for the planner and for `.minig/active_task.md`:

- the related `COMPACT_CONTEXT` from routing;
- repo conventions: `AGENTS.md`, else the head of the README;
- `searchTerms` from the request (identifiers weigh more than words, stop words dropped) and `searchCodebase` hits, scored +6 for a file-name match, +3 for a definition, +1 for a mention; `.git`, `node_modules`, `vendor`, build output, and non-text files are skipped;
- `relatedTests` next to the hit files, and `entryPoints`;
- `quotedError`: a program error quoted in the request (`codeError`), cut at the sentence end and looked up with `builtin.WebSearch` (`webLookup`, replaced in tests).

`ev.Files()` is also added to the working goal ("Relevant files found before planning") and passed to `replanRest`.

### 5.1.3 Stage 3: step checks and the fix loop (`stepcheck.go`)

`verifySteps` is true when the fixed prompt is actionable and `changeRequest` matches the user's own words. Questions are never step-checked. For a change request, `checkStep` runs after every step except verify and document steps, in this order:

1. A step whose goal is to reproduce a failure is met when its output shows an error.
2. A failed step that says the change is "already present" is judged against the file content, not failed outright.
3. `stepFailure`: the last tool call failed, an action step ran no tool, or a runtime claim is backed only by static build output.
4. `editGuard`: an edited `.go` file must pass `go test -run '^$'` on its package, `.json` must parse, `.py` must pass `py_compile` (90s timeout each).
5. Only build/test commands that exited 0 and a `done_when` that claims success (`passes`, `succeeds`, `green`…) → met.
6. Only exit-0 terminal output and a success claim with no content claim → met.
7. Otherwise the judge (`stepCheckSystemPrompt`) reads the tool outputs and `done_when`, and returns met or not met with a reason.

A failed step goes to `fixAndRetry` when writes are on, it is not a verify or fix step, `fixable(res)` finds a real error signal (a tool error or an error line, not only a judge verdict), and `FixRound < maxFixRounds` (2):

- **Command misuse** (missing path, script, or make target): the step is retried with `checkCommands`, the project's real build and test commands.
- **Tool misuse** (`old_text` not found and similar): the step is retried with the evidence, including the file as it is now.
- **Anything else:** a fix step whose `Context` is `failureReport` (the exact error line from `failureLine`, windows of the files the error names, the current content of the file to edit, and a web search for the error), then a rerun of the failed step with `ForceCommand` set to its last command.

After two rounds the loop falls through to `recoverFailedTask` and `replanRest`. A fix step is never itself split or re-planned, so its retry is not dropped.

The completion check refuses to call a change request done when:

- `madeChange` is false (`changedPaths` is empty and no mutating command ran): gap `noChangeGap`, and the fallback step edits the evidence files;
- the request asks for a test (`asksForTest`) and no test file changed: gap `noTestGap`, naming the related tests;
- `verifyTask` is held back until both of those are satisfied;
- the synthesized answer claims a change no step made (`unbackedClaims`) or names a path no tool output shows (`ungroundedPaths`).

A stale `noChangeGap` or `noTestGap` is cleared when a later step did that work.

`RunWithConfig` is the HTTP and schema entry. It appends `context_data` to the goal text, stores that JSON on the context with `builtin.WithRunContextData` (so `sandbox_python` can write `context.json`), and if `allowed_tools` is non-empty replaces the registry with `Registry.Subset`. After `Run`, it concatenates each task’s `ToolTrace` and, when `response_schema` is set, calls `enforceSchema`.

### 5.1.4 Stage 2: deep planning and project builds (`deepplan.go`, `blueprint.go`, `planschema.go`, `buildplan.go`)

This runs when `checkpointEnabled()` is true, for new and follow-up requests. The React UI loop, milestone replays, and `continue` branch off earlier. Planning calls (`planCall`) spend tokens but no micro-tasks.

| Step | Function | Notes |
|---|---|---|
| API spec | `liftSpec`, `pastedSpec`, `specDoc.summary` | Runs first, before routing. A Swagger 2.0 or OpenAPI 3 JSON document pasted into the request, or served at a local URL the request names, is taken out. The request keeps the user's own words and gets a note in place of the spec. Every prompt clips the request from its start, so a pasted 314 KB spec had pushed the instruction after it out of every prompt. The whole spec is saved as `.minig/api-spec.json`; prompts do not name that folder, because a model that saw it planned every file there. The planner gets a summary of at most 16 KB, built in this order: base path, security schemes, and the security most endpoints use; each schema with its fields (`*` = required), leaving out filled-in envelopes such as `common.ResponseHTTP-models_X`; then one line per endpoint, grouped by tag, as `METHOD path (?query*, body Model) -> ResponseX<Model>`. What does not fit is named. The analysis gets the endpoints, and the design, checks and file prompts get the whole summary (file prompts up to 9 KB). Specs in YAML are not read. |
| Analyse | `analyse`, `statedRequirements` | Labelled `Done When:` and `Constraints:` text replaces the model's paraphrase. The request's own words outrank a wrong scope label. An unreadable reply still leads to a plan. |
| Research | `research`, `publicQuery`, `isPublicPage` | At most 3 searches, each reading up to one page. Private names are removed from queries, and pages on private hosts are not opened. Prompts mark web text as reference, not instructions. |
| Ground | `machineFacts`, `databaseContext` | Runtimes, port state, and up to 8 live tables the model picks through `db_graphql` (structure only), plus the tables their foreign keys point to (14 in all). `namedSchema` narrows the list to a schema the request names. |
| Draft | `draftBlueprint`, `blueprintFormat` | At most 8 rounds without a valid plan; each review allows 8 more, up to 14 in all. The reply's JSON schema only allows existing requirement ids. If the same problems come back, the temperature is raised. |
| Python environment | `pythonEnv`, `checksInEnv` | Go, not the model, completes a Python project's environment in the project folder each round. When setup creates none and none is on disk, it adds `python3 -m venv .venv`. A package the user's request names ("the rich library", `requestedPackages`) is added to the dependencies when the model left it out; standard library modules, which this machine's `python3` lists, are not. Only the user's words count, so this adds no made-up name. Listed packages without a dependency file get `requirements.txt`. If no command installs that file, it adds `.venv/bin/pip install -r requirements.txt` after the venv. An install that names only planned packages (`plannedByName`) is replaced by that install, and any other package named stays a problem. `python`, `pip`, `uvicorn` and the like, called by name in setup, the run command, and command checks, become `.venv/bin/…`. Checks planned again later get the same change. Commands that `cd` are left alone. An environment named something other than `.venv` or `venv` is not changed. |
| Validate | `blueprint.findProblems` | Facts only, with design and check problems kept apart. A plan with problems is never approved on its own. |
| Confirm | `confirmable`, `askToConfirm`, `confirmedPlan` | When planning ends unapproved and no remaining problem matches `blockingIssue` (refused or unsafe command, system-wide install, install by name, npx download, `source`, credentials, a file outside the project, a non-local run URL), the plan is saved with `pending` set and the answer shows its files, setup, run command, check count and problems. The task stays open with "your confirmation of the plan". A reply made only of accepting words (`confirms`: "yes", "ok go ahead", "build it please") approves the waiting plan of the last unfinished task, and the `continue` route builds it. Any other reply is a change: the session router adds it to the request, and an API spec from the first run is read back from `.minig/api-spec.json`. Commands are still checked by `refuseCommand` before each one runs. |
| Output checks | `outputChecks` | For a program that is not a server, a command check whose target is `stdout`, `output` or the like, or only the script `run.command` starts, runs `run.command`, and its expected text is looked for in what the program prints. Qwen kept writing `stdout` as the command. |
| Order | `orderPlan`, `applyOrder` | When the files depend on each other in a circle, the model is asked only for their order, at most 3 times per round. Links that point forward are turned around. If there is no usable order, the cycle stays a validation problem. |
| Checks | `planChecks`, `checksFormat` | When only the checks are wrong, only they are planned again, at most 3 times per round. The schema requires one check per requirement id. A page URL in the requirement fixes the browser check and its URL, and a venv constraint needs a command. Identical checks are joined; command checks that expect different text stay apart, so each requirement keeps its own proof. `pageFacts` tells every design and file prompt that a page URL must serve HTML. |
| Review | `reviewBlueprint` | It can ask for changes at most twice, and not after the last round. If there is no usable verdict, the run says so and relies on validation. |

`deepPlan` returns `errPlanRejected` for a change or a project whose plan was not approved, and `Run` ends as `incomplete` with nothing written. A change's approved plan reaches every later planner call through `withPlanDigest`.

`buildFromPlan` follows `units()`: a setup command runs as soon as the files it needs exist, and files follow their dependencies. `writeFile` asks for one whole file (up to 4096 tokens, up to 5 tries). `contentProblems` reports everything wrong with a file at once, before it is stored, and each retry also sees the earlier problems (`withEarlierProblems`). Python files are told which packages are installed (`importable`). A `requirements*.txt` reply may come without a code block if it holds only package names (`plainRequirements`). It rejects cut-off replies, files that do not parse, and credentials embedded in URLs, and it stores files through `write_file`. A setup command that times out is tried once more before any repair. `runChecks` starts the program (`.minig/server.log`) and runs every check: A file that still fails after its tries does not stop the build: the other files are written first, then it gets 2 more tries with everything it uses in place; if it still fails it is marked `skipped` with its last problem, and the build goes on to the checks. A setup command that is refused, or still fails after its repairs, is skipped the same way (`setAside`); a refused command is not repaired. The run's step and token budget is raised to what the plan can take (`buildSteps`, `Ledger.AtLeast`), so an approved plan is built to the end in one run. The answer lists what was skipped. On resume, `resumeFailed` tries failed and skipped steps again after "continue", and leaves them out after "move on", "skip it" or "the next step" (`moveOnPrompt`); a short message with those words or "continue" anywhere in it resumes an unfinished approved plan instead of starting a new task. When a module only fails to import because a setting it reads from the environment is unset (`os.environ["X"]` raising `KeyError`, or required fields of a pydantic `Settings` class), `importModule` imports it again with a stand-in value in the check's own environment (`checkValue`, which connects nowhere). The file passes, nothing is written into it, and the setting is kept in `blueprint.settings` and named in the answer, since its value is the person's to give.
- Exit codes, HTTP status, and page errors decide first. The model may then judge whether the output shows the requirement.
- Chrome logs every console message as `INFO`, so `builtin.ConsoleErrors` reads their real level over the DevTools pipe. They fail the check when the request is about console errors.
- `pycheck.go` checks Python facts. At plan time, programs run from the venv must come from a planned dependency (`missingPrograms`). Each written file may only import modules the venv or the plan has (`unresolvedImports`). Before the program starts, every planned module is imported on its own (`loadModules`), which runs its top-level code. When the plan uses live tables, a model may only map those tables, and no file may create or drop tables (`tableProblem`). Column names are not checked.
- When a request works with data and names a live schema, at least one of that schema's tables must be picked. Only existing tables can be picked (`tablesFormat`).
- A browser check first requires `text/html`, because a browser shows raw JSON as text without an error. One check may prove at most 3 requirements, and a venv constraint needs a command check.
- `cleanRepair` holds repair commands to the plan's rules, and a repair cannot change a check or repeat an earlier repair. When a Python traceback names project files (`projectFrames`), the repair must change a file or the start command. A failed setup command can only be replaced by one that still runs one of the same programs (`samePurpose`).
- Package names are a supply-chain risk, because models make them up. `plancommands.go` limits what a project build may run:
  - A repair may only create the venv, create folders, or install from the dependency file (`onlyKnownSteps`, matched as a whole). An install cannot be combined with anything else. This replaced a list of forbidden forms after a live run appended a package to `requirements.txt` with `echo` and then installed from that file.
  - Planned commands may not write, copy, or download files, contain credentials, or start programs indirectly (`commandProblem`).
  - Commands that run a database client (psql, mysql, sqlite3, …), a migration (alembic upgrade, manage.py migrate) or SQL that creates, alters or grants anything are refused (`changesDatabase`): the build uses the database as it is. `refuseCommand` applies these rules again right before each command runs, including for resumed plans. Before an install it also compares `requirements*.txt` and `package.json` on disk with the approved plan (`unplannedOnDisk`), and refuses nested requirement files, other indexes, direct downloads, and npm install scripts.
  - When a repair changes a dependency file, the setup commands that install from it run again (`reinstalls`), so a package added to the file is installed. Packages still have to be in the approved plan's dependencies.
  - `pip install .` and other installers, such as poetry and uv, are refused.
  - Limits: this is not a sandbox. Planned code and checks run with the user's rights. `commandProblem` is a pattern list and can be evaded. Nothing checks that an approved package, what it depends on, or a lock file is trustworthy. These rules cover project builds, not the step loop of a change.
- A port that is already in use blocks the run; only processes this run started are stopped.

`patientProvider` (`patience.go`) wraps every model call of the engine. When the model server is restarting or loading (503, refused, reset), the call waits up to 4 minutes for it to be healthy and is then repeated, at most 3 times. A timeout is not repeated. The model may differ after a restart; minig does not check.

A malformed tool call (`llm.ErrMalformedToolCall`) fails its step, not the run. Steps that can edit files get 4096 output tokens instead of 768.

In tests, `MockProvider.Answer` replies to planning calls without using the response queue.

### 5.1.5 Questions about stored data (`dataquery.go`, `datarelate.go`, `datapresent.go`, `builtin/dbcatalog.go`)

`Run` calls `answerFromDatabase` for new and follow-up requests of up to 800 characters, before evidence, research, and planning. It returns `handled=false`, and the run goes on as usual, when there is no `db_graphql`, the service cannot be read, the request asks for a change or names another tool or URL, or the model says the answer is elsewhere.

| Step | Function | Notes |
|---|---|---|
| Structure | `Catalog` | Every table's columns and foreign keys, 25 tables per request (at most 600 tables). The single-table query is generated from the introspected schema and then given aliases. Repeated foreign keys are removed: the live service lists some several times, and the copies once used up the route limit and hid inherited scopes. |
| Route | `route`, `nameMatches` | `records`, `overview`, `structure`, or `other`, plus up to 8 tables that exist. Shared words between the request and real names are a hint, never a condition. |
| Describe | `describe` | The picked tables, the link tables between them, and what their foreign keys point to, 16 at first. `next=tables` and a match elsewhere can only add tables while there is room. |
| Look | `look`, `run` | At most 20 model turns and 24 lookups. Table names come from the reply's schema; Go checks columns, types, and references. An error names what is wrong. A repeated lookup ends the loop once no chosen table is unread. |
| Find | `find`, `search` | `ILIKE` on each text column of the described tables, then of the others when there is no match. Found rows are not treated as related to anything. |
| Relate | `related`, `routes`, `linkMeaning` | Direct relations and pairs of link tables; other two-step routes only when there is nothing closer. No route goes up to a shared parent and down again. `owner` reads a link table's direction from its name. The local model called both directions "belongs", so it is not asked. |
| Count | `summarise`, `measureRows` | The service has no aggregates. Go reads the rows and adds them up exactly (`big.Rat`). An order that does not exist is ignored together with its limit. |
| Present | `present`, `tables`, `title` | The model returns a summary and column references such as `L1.name`. Go adds headings, joins, and "None." for empty relations. Lookups that are not connected are never put side by side. |

- **Secrets.** `secretColumn` and `secretTable` apply to structure text, reads, filters, sorting, totals, and searches. `page` is the only place rows are read, and it passes each value through `withoutSecrets`, which hides secret fields inside JSON. JSON columns cannot be used in filters.
- **Key order.** llama.cpp writes keys in schema order, and Go sorts map keys. With sorted keys a lookup had to begin with `columns`, so a reply that began with `next` could never be a lookup. `orderedObject` keeps the order. The planning schemas still use `schemaObject`.
- **`IN` filters.** The service takes one comma-separated string, so a value that contains a comma is refused.
- **TLS.** `internal/tlsconf` builds the TLS settings for every outbound connection by prefix (`tlsconf.Prefixes`: `KEYCLOAK`, `MINIG_DB_GRAPHQL`, `MINIG_GITLAB`, `MINIG_LGTM`, `LLAMA_CPP`, `MINIG_WEB`, `MINIG_HTTP`, `MINIG_GRAPHQL`, `MINIG_ALERT`, `MINIG_LOCAL`, `MINIG_BROWSER`): `<PREFIX>_TLS_INSECURE_SKIP_VERIFY` and `<PREFIX>_TLS_CA_FILE`, falling back to `MINIG_TLS_*`. A CA file is added to the system pool; transports are shared per prefix and settings; skip-verify warns once per prefix on stderr. Chrome gets `--ignore-certificate-errors` only from the skip switch. Every HTTP client minig builds goes through it, and `http.DefaultClient` is not used; `internal/auth` takes its client from the caller (`cmd/minig` and `db_graphql` pass a `tlsconf` client).
- **Credentials.** `db_graphql` sends `MINIG_DB_GRAPHQL_AUTH`, or, when `MINIG_DB_GRAPHQL_TOKEN_URL`, `_CLIENT_ID` and `_CLIENT_SECRET` are set, a bearer token from `auth.ClientCredentials` (client credentials grant, `client_secret_post`, no redirects, HTTPS unless loopback or opted in). One token source per client lives for the whole process, because tools are rebuilt for each prompt; a token is reused until 30 s before `expires_in`. A `401` drops it and retries once with a new one; `403` is not retried. A partial setting makes every call fail with what is missing. Tokens and the secret are redacted.
- **Tests.** `TestMain` sets `MINIG_DB_GRAPHQL_URL=off` in `agent`, `server`, and `cmd/minig`, so their tests do not use the default database. Two checks of a real service are off by default: `MINIG_LIVE_DB=1 go test ./internal/tool/builtin -run TestLiveCatalog -v` reads primary keys without printing them, and `MINIG_TEST_LIVE_DB=1 MINIG_LIVE_ROUTES="schema.a schema.b" go test ./internal/agent -run TestLiveRoutes -v` reads only structure.

### 5.1.6 Login problems (`investigate.go`, `findings.go`, `builtin/gitlab.go`, `builtin/lgtm.go`, `builtin/source.go`, `builtin/mask.go`)

`answerFromDatabase` is called before a long request is split. It sends login problems to `investigateSignIn`. Normally the database route decides (`signin`). `reportsSignInProblem` makes a separate model call when there is no database, the request is longer than 800 bytes (up to 4,000), or it names another source. It is used only when `gitlab` or `lgtm` is registered. Requests for a change are left out.

| Step | Function | Notes |
|---|---|---|
| Identify | `identify`, `window` | Values that are not in the report or the earlier task are dropped. Times need a zone. A start without an end ("since") runs until now. The window gets 15 minutes on each side. Without a usable time, it is the last 24 hours, and the answer says so. |
| Account | `account`, `keepLookups` | Uses `dataSession` (5.1.5) with a question about the account's state. Identifiers from the main table go to `people`. Text matches outside the main table are left out: in a live run, a group that only mentioned the account's name made the model say the account had no groups. Headings say "the account: …", "the account's groups (… through …): N row(s)", or "…: none". |
| Logs | `readLogs`, `logStep` | `Available` says which services can be read. Real labels and values limit the choices. At least one log lookup is asked for, and a second one when the first finds nothing. |
| Code | `readCode`, `codeStep` | Needs a search, and commits or merge requests. `impersonal` refuses a search with a known identifier (3 characters or more) or recognised personal data. |
| Findings | `report`, `findings`, `valid` | Ids that do not exist are removed. A finding without evidence moves to "Not confirmed". `confirmed` without a runtime result line becomes `likely`. When the report names an account, request, or trace, it also needs a line from a proof with `mine` set, which `aboutReport` decides from the request (the results are masked). `writeAdvice` removes recognised suggestions to write. |

- **Whose lines.** `aboutReport` sets `proof.mine` from the request, because results are masked: a log lookup whose `contains` (all required) holds one of `people` or the reported request or trace id, or a trace whose id was reported or appears on such a line. The model sees which lookups can hold other people's lines. When the report names something and no `mine` line was found, a gap says so. Added after a live run in which another user's failure was called the confirmed cause.
- **Repeats.** `sameText` and `similar` compare the words of four letters or more. A finding, unconfirmed point, or next check that mostly repeats an earlier one or a gap is left out.
- **`phase`** runs the log and code steps: at most 10 model calls each, and 3 failures in a row end a step. What is missing is asked for once and then named in `gaps`. A gap makes the run `incomplete`. A repeated lookup counts as done.
- **Evidence.** The first line of a tool's output is the heading, and each line after it is one record (`E2.1`). Go prints the cited lines from this store. `appears` requires ids and paths from earlier results. Only headings and line counts go into the steps.
- **`source`** is shared by both tools: `GET` only, no redirects, at most 4 MB, and no address or token from the model. Errors leave out the URL, because it can contain what was searched for.
- **`logQL`** quotes every value and escapes every text. `traces` and `metrics` take a query written by the model, and those APIs only read.
- **Masking.** `MaskSecrets` is for logs and settings files. `MaskCodeSecrets` hides only literals, so that code which handles tokens stays readable. Secrets are masked before text is cut, because half a token no longer looks like one. `MaskPII` also finds an email address whose dots LogQL has escaped. File reads keep their line numbers.
- **Tests.** They use local test servers and in-memory sources. They include refused projects, paths, and redirects, invented ids, personal data in searches, planted secrets, and claims without evidence. A real GitLab, Grafana, Loki, Tempo, or Mimir has not been tested.
- **Live checks.** With Qwen3.8-9B (Q4_K_M) on llama.cpp, the workflow ran against local test servers with a made-up failure, and with the real GraphQL service for the account step, in 24 to 47 seconds a run. These runs led to the "since" window, a trace named in the report being read first, examples without placeholder words (the model searched for "word" and "other"), the repeat check, the account labels, and `aboutReport`. Afterwards, the planted cause was confirmed only for the account whose lines showed it, no planted secret appeared, and no account identifier was sent to GitLab. Still seen: a summary sentence that contradicted its cited result, and a planted log claim repeated under "Not confirmed".

### 5.2 Planning (`planner.go`)

Every planner call goes through `planWith`. It sends tool names and a one-line description, not JSON schemas, plus the live budget header (`[RUNTIME: tasks_remaining=X/40 | tokens_remaining=…]`) and the working directory. The opening call of a run is `planFirst`: the same call also returns the fixed prompt (`stage1`), gets a project snapshot, and gets `EVIDENCE_SUMMARY`. The model must return one tool per task:

```json
{"fixed":{"goal":"…","type":"coding","done_when":"…","success_criteria":[],"constraints":[],"missing":[]},
 "more":true,
 "tasks":[{"id":"t1","goal":"Read main.go","done_when":"the lines around handleRun are shown","depends_on":[],"tools":["read_range"]}]}
```

`FixedPrompt` (`stages.go`) is that restatement: goal, type, `done_when`, success criteria, constraints, and missing information with the assumption made. `Brief` turns it into the working goal for every later prompt, and `Summary` is the `understood as …` line the user sees. `Actionable()` is false for a question or research type, which switches off step checks and the end-to-end verify step.

The system prompt also says: repo rules (AGENTS.md, README) say how to work but never add work; no commit, push, tag, or pull request unless asked; each task names its exact target and an observable `done_when`; prefer files from `EVIDENCE_SUMMARY`.

The request sets `response_format` to `{"type":"json_object"}`. If llama.cpp returns HTTP 400, `llamacpp.Client.Chat` retries that call once with the field removed.

`parsePlanJSON` uses `extractJSONObject`, a brace scanner that skips strings, so a `<think>` block or a markdown fence around the object still yields the object. Hallucinated tool names are dropped. Duplicate ids are rewritten. Self-dependencies are dropped. Unknown dependency ids fail in `orderDAG`. `done_when` is kept and clipped.

`splitAtomic` runs before `orderDAG`. A task with two or three tools becomes that many steps, each with one tool. Later siblings depend on the previous sibling. A task that depended on the original id is pointed at the last sibling. More than three tools on one planned task are truncated to three before the split.

Then Go corrects the plan without another model call:

- `dropUnaskedWork` removes steps whose action is to commit, push, tag, publish, deploy, or open a pull request (`publishStep`, anchored at the start of the step or a literal `git commit|push|tag`) unless the raw request (`requestKey`) mentions one of those (`publishAsked`). If that empties the plan, the fallback slice is used.
- `bindEditTools` rebinds a step whose goal edits a named file but whose tools cannot edit to `edit_file` and `write_file` (`write_file` first when the goal starts with create or write).
- `defaultDoneWhen` replaces an empty or vague `done_when` ("done", "complete") with what the bound tool's output shows, such as `the command exits 0 and its output shows the expected result` for `workspace_terminal`.
- `freshTasks` drops planned steps that repeat a finished one, including a reread (`rereads`) of a file whose content is already in hand and has not changed.

`orderDAG` is Kahn’s algorithm: in-degree from `depends_on`, queue of zeros, emit, decrement. If the emitted count is not the task count, the error is `micro-task plan contains a dependency cycle`.

If parsing fails, the fallback is a single task `t1` with an empty tool list. No schemas are loaded. The model can answer in prose, or return `status=failed` with `artifact` set to a tool name so `recoverFailedTask` binds that tool on the next step.

### 5.3 One micro-task (`executeMicroTask`)

`renderTaskPrompt` rebuilds the user message every turn from `state.go`. It contains `current_goal`, `active_task`, `done_when`, `bound_tools`, one-line `completed_steps`, `relevant_artifacts` for direct dependencies, `failure_evidence` (the task's `Context`, set on fix steps and retries), `last_observation`, and `available_tools_summary` (name plus 80 characters of description). It does not replay prior assistant or tool messages.

A step bound to an edit tool also gets `editTargets`: the current content of up to two files named in its goal, wrapped in `<<<` `>>>`, or a window around the relevant lines when a file is over 6000 bytes. The model copies `old_text` from that view instead of inventing it. `read_range` and `edit_file` accept a path that is missing leading directories when exactly one file in the workspace ends with it (`uniqueSuffixFile`).

`MINIG_DEBUG_WORKER=1` prints each worker reply to stderr, and `=2` also prints the prompt. `MINIG_DEBUG_PLAN=1` prints raw plans and judge verdicts.

`boundToolNames` caps the task at three tools. `Registry.Specs` is called with that slice. An empty slice sends no schemas. `nil` still means “all tools” inside `Specs`, so the engine never passes `nil`.

Each loop iteration:

1. `TaskBudget.NextStep`. Past `MaxStepsPerTask` the task returns `ErrMaxTaskStepsExceeded`.
2. `Provider.CountTokens`. `TaskBudget.CheckPrompt` rejects a prompt over the task window.
3. `clampCompletionTokens` leaves room inside `TaskContextTokens` and, when set, `MaxCompletionTokens`.
4. `Provider.Chat`. When tools are present the llama.cpp client sets `tool_choice` to `auto`. A JSON-repair turn sends `response_format` and no tools.
5. Non-empty assistant text emits `EventToken`. Inline reasoning is stored with `RememberThought` and emitted as a short `thinking:` token event.
6. Zero tool calls: `classifyAnswer`. A leading `{` must match the task contract (`status` `ok` or `failed`, plus `summary`, optional `artifact`). Other prose is accepted. Invalid JSON sets `constrainNext` and retries up to three times (`MaxRetries`, capped at 3) with only the bad snippet in `last_observation`. A prose reply that says it will call a tool, before any tool call, gets one nudge: `Call the bound tool now.`
7. One tool call: `Registry.Execute` for the first call only. Extra calls are ignored and the observation says so. The raw transcript is discarded. The next turn sees `last_observation`.

`recoverFailedTask` runs after a step whose `Status` is `failed` and whose `Depth` is 0. If `artifact` or the output is exactly a registered tool name, it inserts one step bound to that tool. Otherwise `decomposeStep` asks for at most three single-tool steps. Children get `Depth` 1 and are not split again. Insertion is skipped when it would pass `MaxMicroTasks`.

Failure handling inside the task, before the text is shown to the model:

- If the tool returned success but the body starts with `HTTP 4xx/5xx` (`observability_http` and the other HTTP-shaped tools), the loop treats it as an error so the model must correct the call.
- `formatToolErrorDiagnostic` adds a short recovery line for edit mismatches, missing files, and SQL-ish errors.
- The same tool name may fail `MaxRetries` times (default 2). The next failure is prefixed `TOOL RETRIES EXHAUSTED` and tells the model to stop calling it the same way.
- Successful output that looks like a long log (`observability_http`, or many lines containing `ERROR` / `Exception`, over 1500 bytes) is replaced by `builtin.CompressLogs` under the heading `COMPRESSED LOG SUMMARY`.
- The result is compacted and cut to the per-tool byte cap (the smaller of `MaxToolOutputBytes` and twice the task token budget).

`EventToolCall` fires before the tool. `EventToolResult` fires after truncation. The `ui.Renderer` prints plan, task, and tool-call lines and ignores token and tool-result events, so the terminal stays short.

### 5.4 Synthesis and schema

`synthesize` sends the goal plus each task’s short output with its status and check (`[t3] (failed; done_when not met: …)`). When the completion check found a gap, the goal carries `Completion check: NOT met. Missing: …`, and the prompt tells the model that a step marked not met did not achieve its goal. If token counting fails, the remaining budget cannot hold the prompt, or the completion would be under 64 tokens, `assembleFallbackAnswer` joins the task outputs with no model call. A single-task run never synthesizes. `withStages` appends the fixed prompt and any open gap to the answer, so a run that did not finish says what is missing.

`RunResult.Status` is `completed`, `incomplete` (the last step failed, a gap is open, more work was planned, the answer defers work, or it names an ungrounded path or an unbacked claim), `unverified` (the Verifier did not confirm a change), or `failed` (a milestone replay whose file has no milestones).

`enforceSchema` (`jsonschema.Validate`):

- Accept the first balanced JSON object in the answer when it satisfies the schema.
- Otherwise ask the model, at temperature 0, up to `max_retries` times, including the previous validation error in the user message.
- On success the bytes are `RunResult.StructuredOutput`. On failure the prose answer is kept and `StructuredOutput` stays empty. Callers that need a hard failure should check that field; the HTTP handler still returns 200 with `status=completed` when the agent run itself succeeded.

`jsonschema` implements object/array/string/boolean/number/integer/null, `required`, `properties`, `items`, and `enum`. Unknown schema types fail validation. Extra properties are allowed.

### 5.5 Events

`agent.EventKind` values are the in-process names. HTTP SSE renames some of them.

| Kind | SSE on `/v1/agent/stream` | SSE on `/v1/run/stream` | Terminal |
|---|---|---|---|
| `plan_ready` | `plan` | `plan_ready` | `[plan]` |
| `task_start` | `task_start` | `task_start` | `[i/n id]` |
| `tool_call` | `tool_start` | `tool_call` | `-> tool` |
| `tool_result` | `tool_result` | `tool_result` | (not printed) |
| `token` | `token` | `token` | (not printed) |
| `task_done` | `task_done` | `task_done` | `done (tokens)` |
| `synthesizing` | `synthesizing` | `synthesizing` | `[synth]` |

`/v1/agent/stream` ends with `final`. `/v1/run/stream` ends with `done`. Failures after the headers are `error`. ACP maps the same events onto `session/update` (`plan`, `agent_thought_chunk`, `tool_call`, `tool_call_update`, `agent_message_chunk`).

---

## 6. Budget

`budget.Ledger` is mutex-guarded and shared by planning, every task, and synthesis. `StartTask` increments the task count and returns a `TaskBudget` whose step counter is independent. `RecordTokens` adds prompt and completion tokens to the run total. Exceeding `MaxTotalTokens` returns `ErrRunTokenBudgetExceeded`.

`TaskBudget.CheckPrompt` compares the counted prompt to `MaxTaskContextTokens`, not to the remaining run budget. A task can be refused for its own window while the run still has tokens left. `NextStep` is the loop ceiling (`ErrMaxTaskStepsExceeded`).

Token counts prefer llama.cpp `POST /v1/chat/completions/input_tokens`. A 404 or 405 falls back to `estimatePromptTokens` (a character heuristic in the llama.cpp client, and `textutil.EstimateTokens` in the mock). Tests that use `llm.MockProvider` never open a socket. `MockProvider.Responses` is a queue: the next `Chat` pops one scripted response.

---

## 7. Model client

`llm.Provider`:

```go
CheckHealth(ctx) error
CountTokens(ctx, model, messages, tools) (int, error)
Chat(ctx, ChatRequest) (ChatResponse, error)
```

`llamacpp.Client` is built with `NewClient` or `NewClientWithAuth`. Empty API key means the `Authorization` header is not set. A non-empty key sends `Bearer`.

`CheckHealth` tries `GET /health`, then `GET /props` when `/health` is 404.

`Chat` posts `/v1/chat/completions` with `stream: false`. A non-empty `ChatRequest.BaseURL` or `APIKey` overrides the client defaults for that call. Native `tool_calls` are decoded first. If the choice has tools but no native calls, `parseFallbackToolCalls` looks for `<tool_call>{json}</tool_call>` and for fenced JSON of the form `{"name","arguments"}`. `textutil.StripThink` removes `<think>` blocks from the assistant text before that fallback runs.

The HTTP transport disables compression, refuses redirects, and caps response bodies (`MaxResponseBytes`). Timeouts come from `Config.LLMTimeout`.

Adding a backend means a new type that implements `Provider`, constructed in `runIO` (and in `server.prepareExecution` if requests may target it). Keep `agent.Engine` unaware of URLs.

---

## 8. Tools

### 8.1 Interface and registry

```go
type Tool interface {
    Name() string
    Description() string
    Parameters() json.RawMessage // JSON Schema object
    ReadOnly() bool
    Execute(ctx context.Context, rawArgs json.RawMessage) (string, error)
}
```

`Registry.Register` rejects an empty name, a duplicate, and an invalid parameter schema. `Execute`:

- If `allowed` is non-nil, the name must be in it (`nil` allows every registered tool).
- Arguments must be valid JSON. Empty arguments become `{}`.
- The call runs under `context.WithTimeout(ctx, registry.timeout)`.
- A non-nil error drops the tool’s string return. The error text is what the agent sees. Put any stderr you need into the error (see `sandbox_python`).
- Success output is truncated to `maxOutputBytes`.

`MCPDescriptors` is the shape `GET /v1/tools` and `minig mcp` return: `name`, `description`, `inputSchema`, `parameters` (same bytes), and `annotations.readOnlyHint` / `destructiveHint` from `ReadOnly()`.

`Subset` copies pointers to the named tools into a new registry. It is how `allowed_tools` and `RunWithConfig` narrow a call. The tool implementations are shared and must be safe for concurrent runs. Per-run state goes in `context.Context` (`session_scratchpad` session id, `context_data`, IDE delegate), not in package globals except the scratchpad map, which is keyed by that session id and deleted in `CleanupScratchpad`.

### 8.2 Registration

`registerShared` (`builtin.go`): `observability_http`, `log_template_miner`, `sandbox_python`, `alert_dispatch`, `web_fetch`, `doc_extract`, `session_scratchpad`, `think`, `plan`, `list_available_tools`, `get_tool_schema`.

`RegisterHeadless` calls `registerShared`, then `postgres` with writes enabled only when `MINIG_PG_ALLOW_WRITE` is `1`, `true`, `yes`, or `on`.

`RegisterAll` calls `registerShared`, then `postgres` with writes when `allowWrite` or that env var is set, then `workspace_code`, `list_dir`, `read_range`, `search_text`, `file_info`, `glob_files`, and `git`. With `allowWrite`: `write_file`, `edit_file`, `append_file`, `delete_file`, `create_file`, `mkdir`, `workspace_terminal`.

`list_available_tools` and `get_tool_schema` hold the registry pointer and call `Specs` at execution time, after registration has finished. `Registry.Execute` releases its lock before `Tool.Execute`, so that lookup does not deadlock.

`git` shells out to `git` with an argument vector, never a shell. Revisions that contain `-`, `..`, or shell metacharacters are rejected. `postgres` speaks the frontend/backend protocol in `pgclient.go` (cleartext, MD5, and SCRAM-SHA-256). SQL is limited to one statement. Read-only verbs are `SELECT`, `WITH`, `SHOW`, `TABLE`, `VALUES`, and `EXPLAIN` without a mutating keyword. `prepareUserSQL` rejects DDL even when `allow_mutation` is set.

`workspace_code` actions are `search`, `symbols`, `git_diff`, `git_log`, `read`, and `patch`. `patch` returns an error when `allowWrite` is false even though the tool is registered. Search prefers `rg` and otherwise walks files, skipping `.git`, `node_modules`, and `vendor`. `read_range` prefixes each line with its number (`     12|code`). Default `max_lines` is 120 and the cap is 400.

### 8.3 How to add a built-in tool

1. Add `internal/tool/builtin/<name>.go` with a struct and the five methods. Keep argument structs local to `Execute`. Return `fmt.Errorf("…: %w", err)` for wrapped I/O errors.
2. Register it in `RegisterHeadless` if it must work with no project directory. Register it in `RegisterAll` if it needs `*safety.Workspace`. Gate mutations on `allowWrite`.
3. Bound every output. Reuse `textutil.TruncateBytes`. Do not return unbounded command output.
4. If the tool can be asked to touch the filesystem, resolve paths with `Workspace.Resolve` or `ResolveExisting`. Do not use `filepath.Join` on user input alone.
5. Add a test in `builtin_test.go` or `new_tools_test.go` that runs `Execute` without a model.
6. If `workspace_mode=none` must not see the tool, do not add it to `RegisterHeadless`. The headless test in `dualmode_test.go` fails if `write_file` appears on `GET /v1/tools` for `minig serve`.

File tools consult `EditorDelegateFrom(ctx)` first. When an ACP session advertised `fs.readTextFile`, `fs.writeTextFile`, or `terminal`, the matching tool calls the IDE and does not read or write the disk itself. `editViaEditor` in `delegate.go` reads the whole file, applies one exact replacement, and writes it back. CLI runs have no delegate, so the same tools use `safety.Workspace`.

### 8.4 External MCP client

`internal/tool/mcp` is the opposite direction of `internal/mcpserver`. `ParseServerSpec` splits `name=command arg…`. `Client` speaks newline JSON-RPC, performs `initialize` and `tools/list`, and `RegisterTools` wraps each remote tool in a `bridgedTool` named `mcp_<server>_<tool>`. `Execute` calls `tools/call` and joins text content blocks. A non-zero `isError` becomes a Go error.

`internal/mcpserver.Serve` is the server side for `minig mcp`. It answers `initialize` (`protocolVersion` `2024-11-05`), `tools/list` from `MCPDescriptors`, `tools/call` via `Registry.Execute`, and `ping`. Notifications (no `id`) are ignored.

---

## 9. Safety and scratch space

`safety.Workspace` stores one canonical root. `NewWorkspace` runs `Abs`, `EvalSymlinks`, and `Stat`, and requires a directory. `Resolve` joins a relative path, rejects `..` that escapes the root, and `Lstat`s each existing segment so a symlink cannot point outside. A missing leaf is allowed so `write_file` can create it. `ResolveExisting` is the read path and fails when the leaf is absent.

`safety.Sandbox` creates `<os.TempDir()>/minig-run-<32 hex chars>` mode `0700`. `WriteFile` rejects absolute names and `..`. `Cleanup` is `RemoveAll` and is safe to call twice. `sandbox_python` creates one sandbox per execution and defers `Cleanup`. The HTTP `ephemeral` workspace mode creates another sandbox for the whole request and registers file tools against it. Both must be gone when the response returns. `TestHeadlessServeStructuredRun` snapshots `minig-run-*` before and after to lock that.

`NewNullWorkspace` exists for callers that need a `Workspace` value without a project. The serve path does not use it. Headless startup simply never calls `NewWorkspace`.

---

## 10. HTTP server

`server.Server` holds the process config, the process-level provider, the process-level registry, and a `ServeMux`. `Handler` wraps the mux with `authMiddleware`. When `Config.APIKey` is empty there is no check. When it is set, every route except `GET /v1/health` requires `Authorization: Bearer <key>` compared as a full string.

Routes:

| Route | Handler |
|---|---|
| `GET /v1/health` | `handleHealth` — provider `CheckHealth` with a 5s timeout |
| `GET /v1/tools` | `handleTools` — `MCPDescriptors` of the process registry |
| `POST /v1/agent/run`, `POST /v1/run` | `handleRun` |
| `POST /v1/agent/stream`, `POST /v1/run/stream` | `handleRunStream` |
| `POST /v1/triage` | `handleTriage` |

`prepareExecution` is the per-request isolate:

1. Require `goal` or `prompt`.
2. Copy `s.cfg`. Apply `workspace_mode`, task limits, `temperature`.
3. `extractLLMConfig`: body `llm_config`, then headers `X-LLM-Base-URL`, `X-LLM-API-Key`, `X-LLM-Model`.
4. Build a registry:
   - `none`: new registry, `RegisterHeadless`.
   - `ephemeral`: `NewSandbox`, `RegisterAll` with writes inside that directory only, cleanup removes it.
   - anything else: the process registry. If the process was started in `none`, this returns HTTP 400 (`this server has no local workspace`).
5. `Subset` when `allowed_tools` is set.
6. `Validate`.
7. If a base URL or API key override is present, `NewClientWithAuth` replaces the provider for this call only. Cleanup closes that client.

`handleRun` puts `builtin.WithScratchpadSession(ctx, runID)` on the context and `CleanupScratchpad` in a defer. The engine observer is nil (no SSE). The JSON body is `RunResponse`: `run_id`, `status`, `output`, `answer` (same string, so older clients that decode `agent.RunResult` still see `answer`), `structured_output`, `tool_trace`, `usage`, `duration_ms`.

`handleTriage` always forces `workspace_mode=none` and a headless registry. It builds a prompt from `service_name`, `anomaly_window`, and optional `alert_webhook_url`, and it puts logs and metrics into `context_data`. A missing `response_schema` is replaced with the incident object (`severity`, `root_cause`, `recommended_actions`, `affected_components`, `should_alert`, `alert_summary`).

Streaming writes `event: <name>\ndata: <json>\n\n` and flushes. The observer and the writer share `streamMu`.

---

## 11. ACP session flow

`acp.Server.Serve` scans stdin for one JSON object per line. A line with a method and an `id` is a request and is handled on its own goroutine. That split is required: `session/prompt` blocks on the model and on `fs/read_text_file`, and the read loop must stay free to deliver the IDE’s response and to observe `session/cancel`.

```text
IDE                         minig acp                      llama.cpp
 | initialize                |                                |
 |-------------------------->| store client capabilities      |
 |<--------------------------| protocolVersion, agentInfo     |
 | session/new {cwd}         |                                |
 |-------------------------->| session map                    |
 |<--------------------------| {sessionId}                    |
 | session/prompt            |                                |
 |-------------------------->| NewWorkspace(cwd)              |
 |                           | RegisterAll(allowWrite)        |
 |                           | Engine.Run                     |
 |                           |---- chat / tools ------------->|
 |<-- session/update --------|                                |
 | fs/read_text_file (if cap)|                                |
 |<--------------------------|                                |
 |-------------------------->| tool result back to the model  |
 |<--------------------------| {stopReason: end_turn}         |
```

Capabilities are read from `clientCapabilities.fs.readTextFile`, `writeTextFile`, and `terminal` (bool or object). The `ideDelegate` implements `builtin.EditorDelegate` and sends those methods with `sessionId` on stdout, then waits on a pending map keyed by the numeric id. `session/cancel` cancels the prompt context. The prompt result uses `stopReason` `end_turn` or `cancelled`.

ACP does not run `CheckHealth` at startup. The first `Chat` fails if the model URL is wrong, and that error is a `session/update` with `sessionUpdate: error` plus a prompt result.

---

## 12. Concurrency and cancellation

- The signal context cancels the HTTP server, the ACP read loop, and the MCP read loop.
- Each HTTP request uses `r.Context()`, so a disconnect cancels the model call and the tool timeout derived from it.
- Registries and the scratchpad map use their own mutexes. Tool `Execute` methods must not assume they run one at a time across requests. A single task’s tool calls are sequential.
- ACP writes stdout under `writeMu`. Pending IDE responses use `pendMu`. Do not hold `writeMu` while waiting for a reply.
- `budget.Ledger` methods lock. Do not call back into the ledger from a hook that already holds other locks in a different order. Today the engine calls the ledger only from the task goroutine.

---

## 13. Tests and the commands that maintain them

| Command | What it guarantees |
|---|---|
| `gofmt -s -w .` | The only format. `make fmt` does this. |
| `go test ./...` | Unit and in-process HTTP tests. `make test`. |
| `go test -race -count=1 ./...` | Data races. `make race`. |
| `go vet ./...` | `make vet`. |

There is no third-party test framework. Use the standard `testing` package and `httptest`.

| Test | File | What it locks |
|---|---|---|
| CLI health, one real micro-run, `--serve` shutdown | `cli_test.go` | flag compatibility and a scripted llama.cpp |
| Headless serve, schema, API key header, no leftover sandbox | `dualmode_test.go` | `TestHeadlessServeStructuredRun` |
| ACP initialize → session/new → session/prompt and `fs/read_text_file` | `dualmode_test.go` | IDE delegation |
| `minig mcp` tools/list and tools/call | `dualmode_test.go` | MCP schemas for every built-in headless and workspace tool |
| Library: `NewServer` options, auth, mounting under a prefix, `Serve` shutdown | `library_test.go` | `example_test.go` holds compile-checked examples |
| DAG cycle, context isolation, schema enforcement | `internal/agent/engine_test.go` | planner and `RunWithConfig` |
| Fixed prompt, re-planning, verify step, ingestion | `internal/agent/stages_test.go` | stage-1 restatement and the end-to-end check |
| Continue/related/new routing, `/compact`, `/agentmd` grounding, evidence, `checkStep`, `fixAndRetry`, edit file view, misuse retries, completion gates, unasked commits dropped, `editGuard` | `internal/agent/session_test.go` | stages 0–3 with scripted model replies |
| Verifier check selection and header | `internal/agent/verify_test.go` | `verifyPlan`, `tasks_remaining=40/40` |
| Author loop, build checks, autofix, resume, replay | `internal/agent/author_test.go`, `buildloop_test.go`, `autofix_test.go`, `continue_test.go`, `replay_test.go` | the UI build path |
| Slash commands | `internal/command/command_test.go`, `state_test.go`, `command_engine_test.go` | static answers and which commands go to the engine |
| Path escape and symlink | `internal/safety/safety_test.go` | workspace jail |
| Sandbox cleanup | `internal/safety/sandbox_test.go` | temp dir removal |
| Registry allowlist and truncation | `internal/tool/tool_test.go` | `Execute` rules |
| File tools and edit diagnostics | `internal/tool/builtin/builtin_test.go` | read-only vs write registration |
| HTTP, logs, sandbox, alerts, headless names | `internal/tool/builtin/new_tools_test.go` | new tools |
| Analysis tools, paths missing leading directories | `internal/tool/builtin/analysis_tools_test.go` | `git_insights`, `sql_analyze`, `log_analyze`, `uniqueSuffixFile` |
| llama.cpp wire format and fallback parser | `internal/llm/llamacpp/client_test.go` | bearer header and `<tool_call>` |
| Config bounds and env overlay | `internal/config/config_test.go` | `none` may omit the workspace |
| REST and legacy SSE `done` | `internal/server/server_test.go` | `/v1/run` still returns `answer` |
| External MCP client against a fake stdio server | `internal/tool/mcp/mcp_test.go` | handshake and `tools/call` |

`llm.MockProvider` is the stand-in inside package tests. Its responses are consumed in order, so a test that adds a model call (a judge, a relation check, a fix step) must script that reply in the right place. `session_test.go` replaces `webLookup` with `noWeb` so no test opens a socket. The CLI tests start `httptest.Server` and speak the real llama.cpp JSON because they go through `runIO`. When you change a response field, update both the mock-based test and the scripted HTTP test if both decode it.

`make build` writes `bin/minig` and also `/home/bushu/go/bin/minig`. The second path is this checkout’s install location. Change it if you are not that machine, or build with `go build -o bin/minig ./cmd/minig` and ignore the Makefile line.

---

## 14. How to contribute

Work in a branch. Keep a change inside the package that owns the decision (section 2). A behavior change needs a test that fails before the change and passes after it.

Match the surrounding style:

- Standard library only. A new import in `go.mod` is a project decision, not a drive-by.
- Exported names are the types and functions other packages in this repo call. Tests in `package foo` can use unexported identifiers. CLI tests are `package main` and call `runIO`.
- Errors that callers branch on are `var Err…` in `budget`. Everything else is a formatted error with `%w` when wrapping.
- Context is the first argument. Honor `ctx.Err()` at the start of `Execute` and do not start work after cancellation.
- Cap bytes before they enter a prompt or an HTTP response. Use the constants already next to the tool (`maxInspectFileBytes`, `maxReadLines`, `MaxResponseBytes`).
- Do not log secrets. `LlamaAPIKey` and `APIKey` must not appear in event messages or tool traces.
- Do not add a new CLI flag that changes the default of an existing flag. `minig "goal"`, `minig --serve`, and `minig --json` are covered by `main_test.go`.

Pull request contents that reviewers expect:

- What user-visible mode changed (CLI, ACP, serve, mcp).
- Which registry the new tool is in (`RegisterHeadless`, `RegisterAll`, or both).
- `go test ./...` output, and `go test -race` if you touched a mutex, the scratchpad, or the ACP write path.

### 14.1 Change recipes

**New tool.** Section 8.3. Then run `go test ./internal/tool/builtin/`.

**New HTTP field.** Add it to `RunRequest` or `TriageRequest` in `server`. Thread it through `prepareExecution` into `config.Config` or `agent.RunConfig`. Extend `Validate` if the value has a range. Add a `server` test with `httptest.NewRecorder` and `MockProvider`. Do not parse the body again in the handler.

**New model endpoint behavior.** Change `llamacpp.Client` and `client_test.go`. Keep `Provider` stable unless every caller (`Engine`, server override, ACP) is updated in the same change.

**New SSE event.** Add the `EventKind`, emit it from the engine, map it in `streamEventName`, and ignore it in `ui.Renderer` unless the terminal should show it. Legacy `/v1/run/stream` must still emit `done` (`TestServerRunStreamSSEEndpoint`).

**Workspace rule.** If a mode must not touch the project, enforce it by which tools are registered, not by hoping the model refrains. Registration is the security boundary. `Execute` checks are the second line (path jail, dangerous shell patterns).

### 14.2 Invariants that should stay true

- `workspace_mode=none` never calls `safety.NewWorkspace` on the process current directory at startup.
- Write tools are absent from the registry when `AllowWrite` is false, except `workspace_code`, which refuses `patch` itself.
- The planning prompt carries names and one-line descriptions. Full schemas appear only on the step bound to that tool, and `splitAtomic` leaves one tool on that step.
- One micro-task does not receive another task’s raw tool transcript. The next step sees `TaskResult.Output` clipped to one line, plus `relevant_artifacts` for its direct dependencies. Within a step, only `last_observation` survives to the next turn.
- A tool error is data for the next model turn until `max_retries` is exhausted. It does not abort the HTTP request by itself.
- `structured_output` is either valid against `response_schema` or absent.
- Sandbox directories use the `minig-run-` prefix and are removed on every return path, including tool errors (`defer Cleanup`).
- ACP stdout is JSON-RPC only. Progress for humans goes to stderr, and `minig acp` does not use the terminal renderer.
- `GET /v1/health` does not require `MINIG_API_KEY` or a Keycloak token.
- CORS preflights are answered only for origins in `MINIG_CORS_ORIGINS`, before auth; other origins get no CORS headers.
- A request's `session_id` is the history session and scratchpad key; a new request in a session cancels the one still running there (waiting up to 10 s), and idle sessions are forgotten after 2 h. A request's `workspace` (local mode) must resolve, after symlinks, inside the server's workspace, and so must the folder picked from the prompt.
- The stream's first event is `session`, and `: ping` comments go out every 15 s between events.
- With Keycloak protection (`internal/auth`), every other route needs an access token whose signature matches a key from `KEYCLOAK_CERTIFICATE_URL` (RS/PS/ES 256–512 only, `alg` matching the key, no `crit` headers), with a future `exp`, `nbf` and `iat` not in the future, `iss` equal to `KEYCLOAK_ISSUER`, and the client in `aud` or `azp`; `KEYCLOAK_REQUIRED_ROLE` is looked up in `realm_access` and `resource_access.<client>`. The verified `auth.Principal` is in the request context (`auth.PrincipalFrom`). Only the standard library is used.
- `.minig/` (history, active task, state, compact context) is written only when `AllowWrite` is true in `local` mode. A read-only run leaves the project untouched.
- A plan never gains a commit, push, tag, deploy, or pull-request step the request did not ask for, whatever `AGENTS.md` says.
- A step of a change request is marked met only by a real observation (tool output, exit code, the file content), never by the model's own claim. The end-to-end check forces the build and test commands the request names or implies (`checkCommands`, grounded in the project's Makefile, scripts, and toolchains), and the Verifier builds the changed file types; neither is a file read.
- A fix step is planned only from a real error signal. A judge verdict alone does not start a code change.
- The final answer of a change request does not claim a change no step made (`unbackedClaims`).

---

## 15. Maintenance

When you upgrade Go, change the `go` line in `go.mod` only after `go test ./...` and `go vet ./...` pass with that toolchain. This tree uses `strings.SplitSeq` and `testing.T.Chdir`, which need a recent Go.

When a llama.cpp release changes `/health`, `/props`, or `input_tokens`, update `llamacpp.Client` and `client_test.go`. Keep the 404 fallback so older servers still count tokens by heuristic.

When you rename a tool, update:

- the `Name()` method and its registration
- `TestRegisterHeadless` and `TestMCPExposesBuiltinTools` (they list required names)
- `docs/agent-guide.md` tool table
- any planner examples in `planner.go` that mention the old name

Docs to touch together:

| Change | Also edit |
|---|---|
| Flag, env var, endpoint, workspace mode | `docs/agent-guide.md`, `README.md` |
| IDE config shape | `docs/ide-setup.md`, `configs/ide/` |
| Package boundaries or the run loop | this file, `docs/inside-the-hood.md`, `summary.md` |
| Slash commands or `.minig/` files | `docs/agent-guide.md`, `README.md`, `summary.md` |
| Prompt rules or safety story | `AGENT.md` |

`ARCHITECTURE.md` is the earlier stage-by-stage narrative. Where it disagrees with this file or the code, the code and this file win. Update this file in the same change as a structural move so the reading order in section 1 stays true.

Before you call a maintenance change done:

```bash
gofmt -s -w .
go test ./...
go vet ./...
```

Run `go test -race -count=1 ./...` when the diff touches `server`, `acp`, `budget`, `tool.Registry`, or `scratchpad.go`.

A local smoke check that does not need a GPU is the scripted tests themselves. A check that does need a model is:

```bash
minig --url http://127.0.0.1:8080 --health
minig --workspace . "Name the packages under internal/"
```

Do not point smoke tests at a production llama.cpp that shares a port with `minig serve`. The agent guide uses `8080` for the model and `8090` for minig.
