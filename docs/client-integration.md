# Client integration: a browser UI for minig

How to build a web page that people use to talk to minig. A working example is in [`examples/web-client/`](../examples/web-client/). It needs Node 20 or newer (tested on Node 25) and no packages.

**Contents:** [1 The short version](#1-the-short-version) · [2 Architecture](#2-architecture) · [3 Before you start](#3-before-you-start) · [4 Run the example](#4-run-the-example) · [5 The HTTP API](#5-the-http-api) · [6 The event stream](#6-the-event-stream) · [7 Build the client](#7-build-the-client) · [8 Build the backend](#8-build-the-backend) · [9 Security](#9-security) · [10 Login problems in the UI](#10-login-problems-in-the-ui) · [11 Going live](#11-going-live) · [12 Troubleshooting](#12-troubleshooting) · [13 Checklist](#13-checklist)

---

## 1. The short version

1. **The browser must not call minig directly.** Put a small backend between them. It is often called a *backend for frontend* (BFF).
2. **`minig serve` is open by default.** It listens on every network interface (`0.0.0.0`), and without `MINIG_API_KEY` anyone who can reach it can use it. Always set a key and `--host 127.0.0.1`.
3. **The browser sends only the question.** The backend chooses the tools, the mode, and the model. These fields are dangerous in a user's hands ([section 9](#9-security)).
4. **Read the stream with `fetch`, not `EventSource`.** The stream needs a `POST` request, and `EventSource` can only send `GET`.
5. **`status: "completed"` does not mean the answer is complete.** It means that the run ended. Always show the whole answer ([section 5.3](#53-the-result)).
6. **Show answers as text, or sanitise them.** They contain database values, log lines, and code that other people wrote.
7. **Plan for slow runs.** A run can take minutes, with long silent periods. A llama.cpp server started with `-np 1` handles one request at a time.

---

## 2. Architecture

```text
 Browser                  Your backend (BFF)            minig serve               Services
 ┌──────────────┐  HTTPS  ┌──────────────────────┐ HTTP ┌──────────────┐        ┌─────────────────┐
 │ question     │ ──────► │ sign-in, rate limit  │ ───► │ plans, looks │ ─────► │ llama.cpp       │
 │ progress     │ ◄────── │ fixed tools and mode │ ◄─── │ up, answers  │ ─────► │ GraphQL service │
 │ answer       │   SSE   │ holds MINIG_API_KEY  │ SSE  │              │ ─────► │ GitLab, LGTM    │
 └──────────────┘         └──────────────────────┘      └──────────────┘        └─────────────────┘
   no secrets               minig's key                   the other tokens
```

Each part has one job:

| Part | Does | Never does |
|---|---|---|
| **Browser** | Sends the question, shows progress and the answer, can stop the run | Holds a key, chooses tools, or talks to minig, the database, GitLab, or Grafana |
| **Backend** | Signs users in, checks what each may ask, limits use, adds the key and the fixed options, passes the stream on | Copies options from the browser's request to minig |
| **minig** | Does the work with the tools it was given | Knows who the user is: everyone with the key is the same to minig |

### Why the browser cannot call minig

These were checked against the real server:

| What happens | Why |
|---|---|
| A page on another origin is blocked | minig sends CORS headers only for the origins in `MINIG_CORS_ORIGINS` (empty by default). Without that, the browser's preflight `OPTIONS` request gets `401` when a key is set. |
| A key in the page is public | Anyone can read it in the developer tools. |
| Cookies do not work | minig accepts only `Authorization: Bearer <key>`. |
| `EventSource` gets `405` | It sends `GET`, and it cannot send an `Authorization` header. |
| Every caller gets every power | The key does not limit tools, modes, or models. |

Setting `MINIG_CORS_ORIGINS` removes the first problem and keeps all the others. For a Next.js app, see [nextjs-frontend.md](./nextjs-frontend.md).

---

## 3. Before you start

### What you need

- A running llama.cpp server.
- minig, installed from this version of the code: `go install ./cmd/minig`.
- At least one data source (below). **If none of the tools you allow is available, every request fails with `400`** and `allowed_tools matched no registered tools`.
- A way to sign users in, before anyone else can reach the page.

### Ports

Both `llama-server` and `minig serve` use **8080** by default, so give minig another port:

| Service | Address used here | Who may reach it |
|---|---|---|
| llama.cpp | `127.0.0.1:8080` | minig only |
| minig | `127.0.0.1:8090` | the backend only |
| Example backend | `127.0.0.1:3000` | your browser |

### Data sources

Set these variables for the `minig serve` process. Never set them in the web app. In this mode, each tool exists only when you configure it.

| Tool | Variables | Notes |
|---|---|---|
| `db_graphql` | `MINIG_DB_GRAPHQL_URL`, `MINIG_DB_GRAPHQL_AUTH` | **The URL has no default in this mode.** Set it, for example to `http://localhost:9500`. The second variable is the whole `Authorization` value; for a Keycloak-protected service, set `MINIG_DB_GRAPHQL_TOKEN_URL`, `MINIG_DB_GRAPHQL_CLIENT_ID` and `MINIG_DB_GRAPHQL_CLIENT_SECRET` instead, and minig renews its tokens itself. |
| `gitlab` | `MINIG_GITLAB_URL`, `MINIG_GITLAB_TOKEN`, `MINIG_GITLAB_PROJECTS` | Full project paths, separated by commas. |
| `lgtm` | `MINIG_GRAFANA_URL`, `MINIG_GRAFANA_TOKEN`; or a URL for each service | Logs, traces, and metrics. |

The [agent guide](./agent-guide.md#gitlab-gitlab-and-lgtm-lgtm) lists all the variables and the permissions each token needs.

---

## 4. Run the example

**1. Create a key** in a terminal, and keep that terminal open:

```bash
export MINIG_API_KEY="$(openssl rand -hex 32)"
```

**2. Start minig** in the same terminal. Add your own source settings:

```bash
export MINIG_DB_GRAPHQL_URL="http://localhost:9500"
export MINIG_LLM_TIMEOUT=5m      # for a slow local model
minig serve --host 127.0.0.1 --port 8090 &
```

**3. Check it:**

```bash
curl -s http://127.0.0.1:8090/v1/health
curl -s -H "Authorization: Bearer $MINIG_API_KEY" http://127.0.0.1:8090/v1/tools
```

Health should say `"status":"healthy"`. The tool list should include the sources you configured.

**4. Start the web app** in the same terminal, so that it has the same key:

```bash
node examples/web-client/server.mjs
```

**5. Open <http://127.0.0.1:3000>** and ask a question.

| Variable of the example | Default | Meaning |
|---|---|---|
| `MINIG_API_KEY` | none, required | The key that minig was started with |
| `MINIG_URL` | `http://127.0.0.1:8090` | Where minig listens |
| `PORT` | `3000` | The port of the web app |

Run its tests with `node --test examples/web-client/test.mjs`. They use a stand-in for minig, so they need neither a model nor a data source.

> **The example has no user login.** It listens on this computer only, and it refuses requests with any other host name or origin. [Section 11](#11-going-live) lists what to change before other people use it.

---

## 5. The HTTP API

### 5.1 Endpoints

| Endpoint | Key needed | Use |
|---|---|---|
| `GET /v1/health` | No | Checks the model server. `200` is healthy, `503` is not. |
| `GET /v1/tools` | Yes | Lists the available tools. |
| `POST /v1/agent/stream` | Yes | Runs a request and streams progress. **Use this for a UI.** |
| `POST /v1/agent/run` | Yes | Runs a request and sends one JSON reply at the end. |
| `POST /v1/triage` | Yes | Analyses logs that the request contains. It chooses its own tools and can send alerts, so do not offer it in a UI. |
| `POST /v1/run`, `POST /v1/run/stream` | Yes | Older names. The older stream uses other event names. |

"Key needed" applies only when minig was started with `MINIG_API_KEY`. **Without it, nothing needs a key.**

`/v1/health` never needs a key, and its reply contains the model server's address, the model's name, and the workspace folder. Do not pass that reply on to the browser.

### 5.2 The request

This is the whole request that the backend should send:

```http
POST /v1/agent/stream
Authorization: Bearer <MINIG_API_KEY>
Content-Type: application/json

{
  "prompt": "which users have the superadmin scope?",
  "workspace_mode": "none",
  "allowed_tools": ["db_graphql", "gitlab", "lgtm"]
}
```

| Field | Who sets it | Notes |
|---|---|---|
| `prompt` | The user | Limit its length in the backend; minig does not limit the request size. `goal` means the same. |
| `workspace_mode` | **The backend, always `"none"`** | `"ephemeral"` offers shell commands. `"local"` uses the server's own folder, where `--write` also allows changes. |
| `allowed_tools` | **The backend, always** | **Without it, the run gets every tool of the mode.** In `none` these include running Python, calling any URL, sending alerts, and connecting to PostgreSQL. Unknown names are ignored, as long as one exists. |
| `llm_config` | **Nobody** | `base_url` sends the request, and minig's own llama.cpp key, to any server. |
| `context_data` | The backend, rarely | JSON that is added to the end of the prompt. See [follow-up questions](#74-follow-up-questions). |
| `response_schema` | The backend, optional | A JSON Schema. The result is in `structured_output`, which is missing when no valid reply was produced. |
| `max_tasks`, `max_steps`, `task_context_tokens`, `total_tokens`, `temperature` | The backend, optional | Limits for the run. Keep the defaults until you need something else. |

The headers `X-LLM-Base-URL`, `X-LLM-API-Key`, and `X-LLM-Model` override `llm_config`. **Never pass the browser's headers on.**

**How the length of the prompt matters:**

| Length, with any `context_data` | What can be answered from the sources |
|---|---|
| Up to 800 bytes | Database questions and login problems |
| 801 to 4,000 bytes | Login problems only, and only when `gitlab` or `lgtm` is available |
| More than 4,000 bytes | Neither; the request goes to the general planner |

Letters outside English often take 2 to 4 bytes each. A prompt that contains a URL on another host, or that names another tool, is treated like the second row. A prompt that asks for a change, such as one that starts with `fix` or `create`, goes to the general planner.

### 5.3 The result

`/v1/agent/run` returns this object. The stream sends the same object in its `final` event, where `duration_ms` is always `0`.

```json
{
  "run_id": "run-9f2c…",
  "status": "completed",
  "output": "The answer, in Markdown",
  "answer": "The same text as output",
  "tool_trace": [
    {"task_id": "L1", "tool": "db_graphql", "args": "Read iam.users where …", "output": "1 row(s)"}
  ],
  "usage": {"prompt_tokens": 9858, "completion_tokens": 293, "total_tokens": 10151, "tool_calls": 0},
  "duration_ms": 87000
}
```

> **`status` is always `"completed"` here.** It means that the run ended without a server error. It is `"completed"` even when the agent itself marked its work as incomplete. The text says what is missing, so show all of it and never shorten it to a green tick. Look for these parts:
>
> | Text in the answer | Meaning |
> |---|---|
> | `Not found:` | The sources do not hold this |
> | `These results are partial` / `These results may be partial` | Some data was not read |
> | `Not everything was looked up` | The lookups ended early |
> | `## Not checked` | A source was missing or failed (login problems) |
> | `## Not confirmed` | Nothing proves this (login problems) |
> | `Not done yet:` | The general planner did not finish |
>
> This wording is not a fixed API. Do not make decisions in code that depend on it.

Other notes:
- `structured_output` is there only when you sent a `response_schema` and it worked.
- `usage.tool_calls` can be `0` for database answers and login problems, because those lookups are not counted there. Use the length of `tool_trace` instead.
- For database answers and login problems, `tool_trace` holds counts and descriptions, not the rows and lines. A description can contain the words that were searched for. **Other requests put real tool output in it. Keep it on the server unless the user is allowed to see it.**

### 5.4 Errors

Before a stream starts, an error is a normal HTTP response with JSON: `{"error": "…"}`.

| Status | Message | What to do |
|---|---|---|
| `400` | `goal or prompt is required` | Send a prompt. |
| `400` | `invalid request JSON: …` | Send valid JSON. |
| `400` | `allowed_tools matched no registered tools` | None of the tools is configured. Check `GET /v1/tools`. |
| `400` | `this server has no local workspace; …` | Use `"workspace_mode": "none"`. |
| `401` | `unauthorized: invalid or missing Bearer token` | Check that both processes have the same key. |
| `405` | (not JSON) | Use `POST`. |
| `500` | Varies | The run failed (`/v1/agent/run` only). Read the server's log. |
| `503` | From `/v1/health` | The model server is stopped or still loading. |

**After a stream starts, its status is already `200`.** A failure arrives as an event, so a `200` alone does not mean success. Messages can contain internal addresses: log them, and show users a simple message.

---

## 6. The event stream

### 6.1 Format

The stream uses the server-sent events (SSE) format: `event:` and `data:` lines, with an empty line after each event.

```text
event: plan
data: {"kind":"plan_ready","message":"session: new task","stats":{"PromptTokens":0,"CompletionTokens":0,"TotalTokens":0,"RemainingTokens":262144,"TasksStarted":0,"TasksCompleted":0,"ToolCalls":0}}

event: tool_start
data: {"kind":"tool_call","task_id":"L2","message":"db_graphql(rows iam.user_roles where user_id IN L1.id)","stats":{…}}

event: final
data: {"run_id":"run-…","status":"completed","output":"…","answer":"…","usage":{…},"duration_ms":0}
```

The field names inside `stats` start with capital letters.

### 6.2 Events

| Event | Data | Show it as |
|---|---|---|
| `session` | `session_id`, `run_id`, `workspace` | Nothing; keep `session_id` for follow-ups. Always first. |
| `plan` | `kind`, `message` | A progress line |
| `task_start` | also `task_id`, `task_index`, `task_total` | "Step 2 of 5: …" |
| `tool_start` | `task_id`, `message` | "Running: …" |
| `tool_result` | `task_id`, `message` | A short result |
| `task_done` | `task_id`, `message` | The end of a step |
| `synthesizing` | `message` | "Writing the answer" |
| `token` | `message` | **Nothing, or a log line** (see below) |
| `error` with **`error`** | `{"error": "…"}` | **The run failed.** The stream ends. |
| `error` with **`message`** | a normal event | Progress, such as a step that will be tried again. The stream goes on. |
| `final` | the [result](#53-the-result) | **The answer** |

Rules for the client:

1. **Exactly one end.** A run succeeds only with a `final` event. An `error` event with an `error` field is a failure. So is a stream that closes without either.
2. **`token` is not the answer arriving word by word.** It is a short piece of internal text, cut to about 240 bytes. Do not join these pieces: the answer arrives complete, in `final`. Database answers and login problems do not send any.
3. **Do not count on a fixed number or order of events.** Some requests have no `task_start`. `task_total` can grow during a run. Not every `tool_start` has exactly one `tool_result`.
4. **`task_id` can repeat** when a step calls a tool more than once, so do not use it as a unique key.
5. **Ignore events you do not know.** New ones can be added.
6. **Progress can contain private data**, such as a name that is searched for. Login problems mask what they can recognise in their own events. Treat all progress like the answer.

### 6.3 Timing

- A run can take several minutes. In tests with a local 30B-class model, most database answers took 40 to 120 seconds.
- **minig sends a `: ping` comment every 15 seconds**, between events. Older builds sent none, so a backend that must also work with them should send its own pings. A comment may only go **between** two events, or it can damage one.
- When the model server is down, minig can wait up to 4 minutes for it before it fails.
- **There is no way to continue a broken stream.** Events have no ids. Sending the request again starts a new run, so ask the user first.

### 6.4 Stopping a run

There is no cancel endpoint. **Closing the HTTP connection to minig cancels the run.** A Stop button works like this:

```text
the user presses Stop  →  the browser aborts its fetch
                       →  the backend's response closes
                       →  the backend closes its connection to minig
                       →  minig cancels the run
```

Every link in this chain must work. Otherwise the model keeps working on an answer that nobody will see. Closing the tab must do the same.

> **Do not depend on `fetch` with an `AbortSignal` for the connection from Node to minig.** In our tests on Node 25, after memory cleanup the signal no longer stopped a stream that had started. The run went on, and every later request was refused with `429`. The example uses `http.request` and `request.destroy()`, and `test.mjs` checks this with forced memory cleanup. Test any other HTTP library in the same way. This problem was seen on the server, not in browsers.

---

## 7. Build the client

The complete client is [`public/app.js`](../examples/web-client/public/app.js). The page needs four states:

| State | Show | Allow |
|---|---|---|
| Ready | The question box | Ask |
| Working | Progress, and that it can take minutes | Stop |
| Finished | The whole answer | Ask again |
| Failed or stopped | What happened, in plain words | Try again |

### 7.1 Read the stream

A network chunk is **not** an event. One chunk can hold half an event or several events, and can even end in the middle of a letter. Decode with `TextDecoderStream` and keep what is left for the next chunk. `SSEParser` does this, and its test cuts a stream at every possible size.

```js
import { runAgent } from "./app.js";

const abort = new AbortController();
stopButton.onclick = () => abort.abort();

try {
  const result = await runAgent(question, {
    signal: abort.signal,
    onEvent: (name, data) => {
      if (name === "plan" || name === "tool_start") addProgress(data.message);
    },
  });
  answer.textContent = result.output;
} catch (err) {
  status.textContent = err.name === "AbortError" ? "Stopped." : `Failed: ${err.message}`;
}
```

`app.js` starts the example page when it is loaded in a browser. In your own page, copy `SSEParser` and `runAgent` and leave out `start()`.

`runAgent` throws when the request is refused, when the run fails, and when the stream ends without `final`.

### 7.2 Show the answer

The answer is **Markdown** with headings, tables, lists, and code. Parts of it come from places that other people can write to: database rows, log lines, source code, and commit titles. **Treat it like text typed by a stranger.**

- **The simplest safe choice** is what the example does: `element.textContent = result.output`. Use `<pre>` with `white-space: pre-wrap`.
- **For formatted answers**, do all of this:
  1. Use a maintained Markdown library with raw HTML turned off.
  2. Clean its result with a maintained HTML sanitiser, in the browser, just before you show it.
  3. **Remove images and all other content that loads by itself.** An image such as `![](https://attacker.example/?d=…)` in a log line would send data out when the page shows it.
  4. Show where a link leads, allow only `https:`, and add `rel="noopener noreferrer"`. Removing links is safer still.
  5. Keep a strict Content Security Policy as a second protection. The example uses `default-src 'none'` and allows its own scripts, styles, and requests only.
- **Never** put the answer, or an event's `message`, into `innerHTML`.
- Let wide tables scroll sideways inside their own box.

### 7.3 Make it usable for everyone

- Use a real `<form>`, `<label>`, and `<button>`, so that the keyboard works.
- Give the status line `role="status"`, so that a screen reader announces changes. Do not announce every progress line.
- Say at the start that a run can take minutes, and show the time that has passed.
- Keep the question in the box after a failure.
- Do not send a request again automatically: each one starts a full run.

### 7.4 Follow-up questions

**In `none` mode, minig remembers nothing between requests.** (In `local` mode with writes on, the same `session_id` on each request links a plan, its confirmation and later `continue` messages, as in a Zed thread; see [nextjs-frontend.md §6](./nextjs-frontend.md#6-conversations).) A question such as "which of those groups…" has no earlier answer to refer to. Your options:

1. **Ask complete questions.** This is the most reliable. Tell users that each question stands alone.
2. **Let the backend write a complete question**, for example "Which of the groups of user `clerk` in `blue_admin` give the scope `reports`?". Keep it within 800 bytes.
3. **Do not send the whole chat** as `context_data`. It is added to the prompt. A request that becomes too long is no longer answered from the database ([section 5.2](#52-the-request)).

If you save conversations, store them for each user, protect them like the data they contain, and delete them after a set time.

---

## 8. Build the backend

The complete backend is [`server.mjs`](../examples/web-client/server.mjs). You can write yours in any language. For each request it must do these things, in this order:

| # | Step | Reply when it fails |
|---|---|---|
| 1 | Check that the `Host` is one you expect. This stops DNS rebinding. | `421` |
| 2 | Check that the `Origin` is exactly your site's, and that the body is JSON. This stops other sites from using a signed-in user's browser (CSRF). | `403`, `415` |
| 3 | Check that the user is signed in and may ask this. | `401`, `403` |
| 4 | Limit the size of the body and of the prompt. | `413`, `400` |
| 5 | Limit the number of runs: for each user, and in total. | `429` |
| 6 | **Build a new request** from the prompt and fixed values. | |
| 7 | Pass the stream on without buffering, with pings between events. | `502` |
| 8 | Close the connection to minig when the browser leaves or the time is up. | `504`, or an `error` event |
| 9 | Free the run's place, whatever happened. | |

**Step 6 is the most important one.** Never do this:

```js
// WRONG: the browser chooses the tools, the mode, and the model server.
body: JSON.stringify({ ...request.body, workspace_mode: "none" })
```

Do this instead:

```js
body: JSON.stringify({
  prompt,
  workspace_mode: "none",
  allowed_tools: ["db_graphql", "gitlab", "lgtm"],
})
```

**Limit the number of runs.** minig itself has no limit and no queue. Match the limit to your model server: with `-np 1`, allow one run. The example keeps its count in memory, so it works for one backend process only. With several, use a shared store such as Redis or your database.

**Keep requests and users apart.** minig sees only the key. Your backend must record who asked what, with the `run_id` from the `final` event. Record the question only if your privacy rules allow it, and never record the key.

---

## 9. Security

### 9.1 What a direct caller could do

This is why the options are fixed in the backend. A caller who can set them could:

| Option | Risk |
|---|---|
| `workspace_mode: "ephemeral"` | **Run shell commands on the server.** They start in a temporary folder, but they run with minig's own rights. It is not a sandbox. |
| `workspace_mode: "local"` | Read the files in the server's folder. With `--write`, change them and run commands. |
| No `allowed_tools`, or a longer list | Run Python (`sandbox_python`), call addresses inside your network (`web_fetch`, `observability_http`, `browser_check`), connect to PostgreSQL, or send messages (`alert_dispatch`). |
| `llm_config.base_url` or `X-LLM-Base-URL` | **Send the llama.cpp key**, the question, and the evidence to another server, and make minig call internal addresses. |
| A very large request or very high limits | Use up memory and model time. |

`allowed_tools` also limits the planner, so a request outside these three tools can only use them.

### 9.2 Access to data

**Everyone who can use the page can ask about everything that minig's tokens can read.** minig has no per-user permissions. Hiding a button changes nothing, and an instruction such as "only show this user's data" in the prompt is **not** access control.

- Limit the page to people who may see all of that data. In practice, this makes it an internal tool for administrators or support staff.
- If groups of users may see different data, run a separate minig for each group, each with its own tokens, its own database permissions, and its own port. The backend chooses one by the user's role.
- Give each token only read access, and only to what is needed.
- **Protect the sources themselves.** The GraphQL service must check its own token. If it accepts requests without one, anyone who can reach its port can avoid minig and all of its protections.

### 9.3 What minig protects, and what it does not

| Protection | Limit |
|---|---|
| **The three tools cannot write.** `gitlab` and `lgtm` send only `GET` requests. `db_graphql` refuses mutations. | Use read-only tokens as well. |
| Addresses and tokens come from the environment. The model cannot change them, and redirects are not followed. | Anyone who can set minig's environment can change them. |
| `gitlab` reads only the projects you list. | People who can use the page can read the code in those projects. |
| Files that hold secrets, such as `.env` and `*.pem`, are not read. | Files are recognised by name. |
| Passwords, tokens, cookies, and keys are masked in logs, traces, and code. | **Masking uses patterns. It can miss a secret** and can hide something harmless. Keep secrets out of logs. |
| Database answers leave out columns such as `password` and `token`, also inside JSON. | Names decide. A secret in a column named `value` is shown. **A direct `db_graphql` call, which the general planner can make, does not have this protection.** |
| Login reports mask email addresses, phone and card numbers, names in known fields, and public IP addresses. | Usernames, user ids, and private IP addresses stay visible. **Database answers show personal data**, because that is what was asked for. |
| A login report prints each cited line from the stored result. | The model writes the summaries and chooses which lines to cite. It can misread them, and text in a log line can try to mislead it. Check the cited lines. |

### 9.4 Your web app

- **HTTPS** for everything outside your own computer.
- **Session cookies** with `Secure`, `HttpOnly`, and `SameSite=Lax` or `Strict`. Never keep tokens in `localStorage`.
- **The `Origin` check stays** when you add cookies.
- **Compare keys in constant time** when your own code checks one. Change them regularly, and at once after a leak.
- **Do not log** request bodies, answers, `Authorization` headers, or cookies by default.
- **Set an end date** for stored questions and answers.
- In `none` mode, minig does not write `.minig/history.json`. In `local` mode with `--write`, it saves each question and the first 800 characters of its answer there.

---

## 10. Login problems in the UI

When someone reports that they cannot log in, minig follows a fixed order: **identify → account (GraphQL) → logs and traces (LGTM) → code and recent changes (GitLab) → findings**. Nothing special is needed in the API. Send the report as the prompt, and include `gitlab` and `lgtm` in `allowed_tools`.

A short form gives better reports than an empty box. Put only what the user filled in into one prompt:

| Field | Example | Why |
|---|---|---|
| Username, email, or user id | `clerk` | Finds the account and its log lines |
| When it happened, **with the time zone** | `2026-01-31 11:05 +03:00` | minig searches 15 minutes before and after it. For "since" a time, it searches until now. Without a time, or with a vague one such as "this morning", it searches the last 24 hours. |
| The exact error or status | `401 invalid issuer` | Is searched for in the logs and the code |
| Request id or trace id | `4bf92f35…` | The fastest way to the failure |
| App or device | `Android app 3.2` | Helps to choose the service |

```js
const report = [
  `${account || "A user"} cannot log in. Find out why.`,
  when && `It happened at ${when}.`, // such as 2026-01-31T11:05:00+03:00
  error && `They see: ${error}`,
  traceId && `Trace or request id: ${traceId}`,
  platform && `They use: ${platform}`,
].filter(Boolean).join("\n");
```

Use ISO 8601 times with a time zone. An `<input type="datetime-local">` has **no** time zone, so convert its value in the browser first: `new Date(input.value).toISOString()`.

Keep the report within 800 bytes. A longer one, up to 4,000 bytes, still works when `gitlab` or `lgtm` is configured. **Tell users not to paste passwords, tokens, or cookies.**

The answer has these sections; some appear only when they are needed:

| Section | How to read it |
|---|---|
| **What is happening** | The model's summary. Compare it with the evidence. |
| **Evidence** | Each finding, with the stored lines it rests on, such as `E2.1` |
| **Most likely causes** | **confirmed** needs at least one cited log, trace, or metric line, and when an account is named, a line known to be about that account. **likely** and **possible** are not proved. minig checks that such a line is cited. It cannot check that the line really proves the cause. |
| **Not confirmed** | What the evidence does not prove |
| **Next checks** | What a person should read next |
| **Not checked** | **Important:** sources that were missing or failed |
| **What was checked** | Every lookup, and the time window |

The stream reports each step with `plan`, `tool_start`, and `tool_result`. A run makes many model calls, so allow at least 20 minutes on a slow local model. Nothing is changed: a suggestion to write to one of these sources is removed when minig recognises it. A person must decide on every fix.

---

## 11. Going live

The example is a starting point for one person on one computer. Before others use it:

1. **Add sign-in.** Replace `currentUser()` with a check of your own session, and return `null` for everyone else. Protect the page itself too. Use your identity provider instead of writing your own password system.
2. **Add authorisation.** Decide who may use the page ([section 9.2](#92-access-to-data)).
3. **Change the host and origin checks** to your real address, such as `https://agent.example.com`, from a fixed setting. Behind a proxy, do not trust `X-Forwarded-Host` from outside. The example accepts only `127.0.0.1`, `localhost`, and `http`, so **it refuses other names until you change this**.
4. **Use a shared run limit** if there is more than one backend process, and add a limit for each user.
5. **Put HTTPS in front**, and keep minig, the model server, and the data sources on private addresses that only the next part in line can reach. A firewall should enforce this.
6. **Keep secrets** in your platform's secret store, not in the code, the image, or the page.
7. **Run each service as its own user** without administrator rights, with limits on memory and processor time. Restart it when it fails.
8. **Monitor** failures, run times, `429` replies, and `/v1/health` from the backend.

### nginx

For a backend on the same computer. These lines stop buffering and allow for long runs:

```nginx
location /api/agent/stream {
    proxy_pass http://127.0.0.1:3000;
    proxy_http_version 1.1;
    proxy_set_header Connection "";
    proxy_set_header Host $host;
    proxy_buffering off;
    proxy_cache off;
    gzip off;
    proxy_read_timeout 1500s;   # longer than the backend's limit for a run
    client_max_body_size 16k;
}
```

`Host $host` sends your public name, so first change the host check (step 3). Set the same time limits on every load balancer and CDN on the way, and check that none of them buffers the stream.

### systemd

Put the settings in a file that only root can read, such as `/etc/minig/minig.env` (mode `0600`), without `export`:

```ini
MINIG_API_KEY=replace-with-a-long-random-value
MINIG_LLM_TIMEOUT=5m
MINIG_DB_GRAPHQL_URL=http://localhost:9500
```

```ini
[Unit]
Description=minig API for the web client
After=network-online.target

[Service]
User=minig
EnvironmentFile=/etc/minig/minig.env
ExecStart=/usr/local/bin/minig serve --host 127.0.0.1 --port 8090
Restart=on-failure
NoNewPrivileges=yes
ProtectSystem=strict
ProtectHome=yes
PrivateTmp=yes

[Install]
WantedBy=multi-user.target
```

This is a starting point that has not been tested on your system. Create the `minig` user, copy the binary to that path, and adapt the limits.

---

## 12. Troubleshooting

| What you see | Likely cause | What to do |
|---|---|---|
| A CORS error in the browser | The page calls minig directly | Call your backend, on the page's own origin. |
| `401` from minig | The key is missing or different | Start both processes with the same `MINIG_API_KEY`. |
| `400 allowed_tools matched no registered tools` | No source is configured in minig's environment | Set at least one, and restart minig. In `serve`, `MINIG_DB_GRAPHQL_URL` has no default. |
| `403 wrong origin` or `421 unknown host` from the example | Another host name or port, or a request without `Origin` | Open the exact address it prints. For a live site, see [section 11](#11-going-live). With `curl`, add `-H 'Origin: http://127.0.0.1:3000'`. |
| `address already in use` | minig and llama.cpp both use 8080 | Start minig with `--port 8090`. |
| Everything arrives at once, at the end | A proxy buffers the stream | Turn buffering and compression off. |
| The stream ends after about 60 seconds | A proxy closes silent connections | Send pings, and raise the proxy's time limit. |
| Nothing for a long time | The model is working, loading, or busy with another request | Check `/v1/health` and the model server's log. |
| `the model server is restarting or loading` | llama.cpp is down | Start it. minig can wait up to 4 minutes. |
| `429` although nothing seems to run | Another tab has a run, or a stopped run was never released | Close other tabs. In your own backend, check [section 6.4](#64-stopping-a-run) and that the place is always freed. |
| Stop works in the page, but the model keeps working | The backend did not close its connection to minig | See [section 6.4](#64-stopping-a-run). A model server can take a moment to notice. |
| `completed`, but something is missing | `status` only means that the run ended | Read the whole answer ([section 5.3](#53-the-result)). |
| "Which of those…" does not work | Requests do not share a memory | Send a complete question ([section 7.4](#74-follow-up-questions)). |
| A database question is not answered from the database | It is longer than 800 bytes, names another tool or URL, asks for a change, or the model chose differently | Shorten it, and name the schema and what you want to know. |
| A login problem is not investigated | The model chose differently, or the request asks for a change (`fix …`) | Write "Find out why `<user>` cannot log in". |
| `## Not checked` names a source | It is not configured, or it failed | Follow the message. The [agent guide](./agent-guide.md#gitlab-gitlab-and-lgtm-lgtm) lists the permissions. |

To see the raw stream without your backend:

```bash
curl -N http://127.0.0.1:8090/v1/agent/stream \
  -H "Authorization: Bearer $MINIG_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{"prompt":"which tables are in blue_admin?","workspace_mode":"none","allowed_tools":["db_graphql"]}'
```

---

## 13. Checklist

**minig**
- [ ] Starts with `--host 127.0.0.1` and a long, random `MINIG_API_KEY`
- [ ] Runs in `none` mode, as its own user
- [ ] `GET /v1/tools` lists the sources you expect
- [ ] Every token is read-only and limited to what is needed
- [ ] The GraphQL service refuses requests without a valid token

**Backend**
- [ ] Checks sign-in and permission on every request
- [ ] Checks `Host`, `Origin`, and the content type
- [ ] Builds a new request: the prompt, `none`, and a fixed tool list
- [ ] Passes on none of the browser's other fields or headers
- [ ] Limits size, rate, the number of runs, and time
- [ ] Sends pings only between events, without buffering
- [ ] Closing a tab stops the run and frees its place, **also after memory cleanup**
- [ ] Logs no keys, cookies, questions, or answers by default

**Browser**
- [ ] Contains no key or internal address
- [ ] Handles events that are cut at any point
- [ ] Counts only `final` as success
- [ ] Treats `error` with `message` as progress, and a stream without an end as a failure
- [ ] Shows the answer as text, or as Markdown that was cleaned and has no images
- [ ] Shows the whole answer, including what was not checked
- [ ] Works with a keyboard and a screen reader

**Try these before others use it**
- [ ] Press Stop during a run, then ask again at once
- [ ] Close the tab during a run
- [ ] Stop the model server during a run
- [ ] Add `"workspace_mode":"ephemeral"` to the browser's request: it must have no effect
- [ ] Send a request from another origin: it must be refused
- [ ] In a test database, store `<img src=x onerror=alert(1)>` and show it: nothing may run
- [ ] Ask two questions at the same time

---

## Related pages

- [Agent guide](./agent-guide.md): every mode, setting, and tool
- [Technical reference](./technical.md): how it works inside
- [IDE setup](./ide-setup.md): minig in an editor
- [Example web client](../examples/web-client/)
