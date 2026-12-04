# Using minig from a Next.js app

This page shows how to run the same local agent you use in Zed as an HTTP server, and how to talk to it from a Next.js front end: start the server, connect the app, keep conversations going (plan, "yes", "continue", "move on"), and stop runs.

For the general rules about browser clients (showing answers safely, rate limits, going live behind nginx), see [client-integration.md](./client-integration.md). This page is the Next.js-specific, Zed-like version.

**Contents:** [1 Zed and the server](#1-zed-and-the-server) · [2 Start the server](#2-start-the-server) · [3 How the app connects](#3-how-the-app-connects) · [4 The API you use](#4-the-api-you-use) · [5 Build the Next.js app](#5-build-the-nextjs-app) · [6 Conversations](#6-conversations) · [7 Calling minig directly from the browser](#7-calling-minig-directly-from-the-browser) · [8 Zed and the web app together](#8-zed-and-the-web-app-together) · [9 Security checklist](#9-security-checklist) · [10 Troubleshooting](#10-troubleshooting)

---

## 1. Zed and the server

Zed starts `minig acp` and talks to it over stdin/stdout. A browser cannot do that, so the web app talks to `minig serve`, which offers the same agent over HTTP with a server-sent event (SSE) stream.

| | Zed (`minig acp`) | Web app (`minig serve`) |
|---|---|---|
| How it is started | Zed runs it for each window | You run it once, as a long-running process |
| Project folder | The folder open in Zed | `--workspace` on the server; each request may pick a folder **inside** it with `workspace` |
| Writing files | On by default | Off unless `MINIG_ALLOW_WRITE=true` |
| A conversation | A Zed thread | A `session_id` you send with every message |
| Stop | Zed's stop button | Abort the request (closing the connection cancels the run) |
| Who may call it | Only Zed | Anyone who can reach the port, unless you set a key or Keycloak |

The model, the GraphQL service, the plans, the "continue till done" behaviour and the safety gates are the same: both modes run the same engine, and plans and task history live in the project's `.minig/` folder.

---

## 2. Start the server

### 2.1 Install the current build

The Zed config runs `minig` from your `PATH`, and the server should use the same build:

```bash
cd /home/bushu/Documents/Enviroment/mcp-pg/minig-v0
go install ./cmd/minig        # puts minig in $(go env GOPATH)/bin
minig --version
```

### 2.2 Settings

Your Zed config, translated for the server. Save it as `minig-serve.env` (keep it out of git):

```bash
# Same as in Zed
LLAMA_CPP_URL=http://127.0.0.1:8080
LLAMA_CPP_MODEL=local
# LLAMA_CPP_API_KEY=
MINIG_DB_GRAPHQL_URL=http://localhost:9500
# When db-introspect requires Keycloak tokens: a client, so minig gets and
# renews its own tokens (they expire after minutes). A placeholder such as
# "Bearer YOUR_TOKEN" in MINIG_DB_GRAPHQL_AUTH is sent as-is and fails.
# MINIG_DB_GRAPHQL_TOKEN_URL=https://keycloak.example.com/realms/<realm>/protocol/openid-connect/token
# MINIG_DB_GRAPHQL_CLIENT_ID=minig-svc
# MINIG_DB_GRAPHQL_CLIENT_SECRET=<client secret>

# Server only
MINIG_SERVER_HOST=127.0.0.1                 # the default is 0.0.0.0 (every interface)
MINIG_SERVER_PORT=8090                      # llama.cpp already uses 8080
MINIG_WORKSPACE=/home/bushu/Documents/Enviroment/agent-pg   # the parent of your projects
MINIG_WORKSPACE_MODE=local                  # Zed-like: read and build projects
MINIG_ALLOW_WRITE=true                      # Zed has this on; the server does not by default
MINIG_API_KEY=<output of: openssl rand -hex 32>   # the Next.js server sends this

# Only for calls straight from the browser (section 7)
# MINIG_CORS_ORIGINS=http://localhost:3000
```

With `MINIG_WORKSPACE=/home/bushu/Documents/Enviroment/agent-pg`, a request can work in `pg-v1` by sending `"workspace": "pg-v1"`. A request can never leave that folder.

### 2.3 Run it

```bash
set -a; . ./minig-serve.env; set +a
minig serve
```

It prints:

```text
minig API server listening on http://127.0.0.1:8090 (workspace_mode: local, model: local)
```

Check it:

```bash
curl -s http://127.0.0.1:8090/v1/health
# {"model":"local","status":"healthy","url":"http://127.0.0.1:8080","workspace":"…/agent-pg","workspace_mode":"local"}

curl -sN http://127.0.0.1:8090/v1/agent/stream \
  -H "Authorization: Bearer $MINIG_API_KEY" -H 'Content-Type: application/json' \
  -d '{"prompt":"What is this project about?","workspace":"pg-v1","session_id":"cli-test-1"}'
```

`"status":"unhealthy"` means llama.cpp is stopped, still loading, or busy with another request.

### 2.4 Keep it running (optional)

`~/.config/systemd/user/minig.service`:

```ini
[Unit]
Description=minig HTTP API
After=network.target

[Service]
EnvironmentFile=%h/Documents/Enviroment/mcp-pg/minig-v0/minig-serve.env
ExecStart=%h/go/bin/minig serve
Restart=on-failure

[Install]
WantedBy=default.target
```

```bash
systemctl --user daemon-reload && systemctl --user enable --now minig
journalctl --user -u minig -f
```

`EnvironmentFile` does not allow comments after a value on the same line, so put comments on their own lines in that file.

---

## 3. How the app connects

```text
 Browser                       Next.js server                     minig serve              
 ┌───────────────┐   fetch     ┌───────────────────────────┐ HTTP ┌─────────────────────┐
 │ chat page     │ ──────────► │ app/api/minig/route.ts    │ ───► │ 127.0.0.1:8090      │ ──► llama.cpp :8080
 │ (no secrets)  │ ◄────────── │ adds MINIG_API_KEY,       │ ◄─── │ plans, builds,      │ ──► db-introspect :9500
 └───────────────┘    SSE      │ fixes the options         │ SSE  │ answers             │
                               └───────────────────────────┘      └─────────────────────┘
```

**Option A, recommended: through a Next.js route handler.** The browser calls `/api/minig` on your own app. The route handler adds the key, sends only the fields you allow, and passes the stream back. You need no CORS, and the key never reaches the browser. Sections 5 and 6 build this.

**Option B: directly from the browser.** The browser calls minig with a Keycloak access token, and minig allows your app's origin with `MINIG_CORS_ORIGINS`. Everyone with a valid token can then send every request field, so only use this for a trusted, single-user setup. See [section 7](#7-calling-minig-directly-from-the-browser).

---

## 4. The API you use

### 4.1 Endpoints

| Endpoint | Auth | Use |
|---|---|---|
| `GET /v1/health` | none | Is the model server up? `200` healthy, `503` not. The reply contains local paths, so do not pass it to the browser. |
| `POST /v1/agent/stream` | key or token | Run one message and stream progress. **Use this one.** |
| `POST /v1/agent/run` | key or token | Same, with one JSON reply at the end. Builds can run for many minutes, and Node's built-in `fetch` stops waiting for response headers after 5 minutes, so prefer the stream. |
| `GET /v1/tools` | key or token | The tools the server has. |

### 4.2 The request

```http
POST /v1/agent/stream
Authorization: Bearer <MINIG_API_KEY or a Keycloak access token>
Content-Type: application/json

{
  "prompt": "build a FastAPI service for the blue_admin users table",
  "session_id": "3f0c2a8e-6c1d-4b8e-9a51-0d7c8f2e4b19",
  "workspace": "pg-v1"
}
```

| Field | Notes |
|---|---|
| `prompt` | The message, exactly as the user would type it in Zed. `goal` means the same. |
| `session_id` | The conversation. 6 to 64 letters, digits, `.`, `_` or `-`; a UUID works. Send the same value with every message in one chat. Leave it out and the server makes one; read it from the `session` event. |
| `workspace` | The project folder, relative to the server's `--workspace` or absolute inside it. Leave it out to use the server's folder. A path in the prompt, or the folder of the plan being continued, can narrow it further, as in Zed, but never outside the server's folder. |
| `workspace_mode` | Leave it out to use the server's mode. Do not let the browser choose it. |
| `allowed_tools` | Leave it out for the full Zed-like tool set. Set it to limit a run, for example `["db_graphql"]` for a questions-only page. |
| `llm_config`, `X-LLM-*` headers | **Never from the browser.** `base_url` sends the request, and minig's own llama.cpp key, to any server. |

### 4.3 The stream

Each event is an `event:` line, a `data:` line with JSON, and an empty line. Lines that start with `:` are comments: minig sends `: ping` every 15 seconds, so proxies do not close a quiet stream while the model thinks.

| Event | Data | Show it as |
|---|---|---|
| `session` | `{"session_id","run_id","workspace"}` | Always first. Save `session_id`; show the folder the run works in. |
| `plan` | `kind`, `message` | A progress line ("resuming the saved plan in …", "pass 2", …) |
| `task_start` | `task_id`, `message`, `task_index`, `task_total` | "Step 2 of 5: …" |
| `tool_start` | `task_id`, `message` | "Running: …" |
| `tool_result` | `task_id`, `message` | A short result |
| `task_done` | `task_id`, `message` | End of a step |
| `synthesizing` | `message` | "Writing the answer" |
| `token` | `message` | Nothing, or a log line. These are short internal pieces of text, **not** the answer word by word. |
| `error` with an `error` field | `{"error": "…"}` | **The run failed**; the stream ends. |
| `error` with a `message` field | a normal event | Progress, such as a step that will be retried. The stream goes on. |
| `final` | the result (below) | **The answer.** |

A run succeeds only when `final` arrives. Ignore events you do not know.

### 4.4 The result

```json
{
  "run_id": "run-9f2c…",
  "session_id": "3f0c2a8e-…",
  "workspace": "/home/bushu/Documents/Enviroment/agent-pg/pg-v1",
  "status": "completed",
  "output": "The answer, in Markdown",
  "answer": "The same text",
  "tool_trace": [ … ],
  "usage": {"prompt_tokens": 9858, "completion_tokens": 293, "total_tokens": 10151, "tool_calls": 4},
  "duration_ms": 0
}
```

`status: "completed"` only means the run ended without a server error. The text says what is unfinished, for example "Not done yet:", a plan waiting for confirmation, or "Skipped, so the rest could be built:". Always show the whole answer.

### 4.5 Errors before the stream starts

| Status | Message | Fix |
|---|---|---|
| `400` | `goal or prompt is required` | Send a prompt. |
| `400` | `session_id must be 6-64 letters, digits, '.', '_' or '-'` | Use a UUID. |
| `400` | `workspace "…" does not exist inside the server workspace` | Check the folder name. |
| `400` | `workspace "…" is outside the server workspace …` | Use a folder under `MINIG_WORKSPACE`. |
| `400` | `workspace needs workspace_mode local …` | Start the server with `MINIG_WORKSPACE_MODE=local`. |
| `401` | `unauthorized: …` | Wrong or missing key or token. |

After the stream has started, the status is already `200`, and failures arrive as `error` events.

---

## 5. Build the Next.js app

This uses the App Router with TypeScript (Next.js 14 or 15) and needs no extra packages.

```text
app/
  api/minig/route.ts         the proxy to minig (runs on the server)
  api/minig/health/route.ts  up / down for the page
  page.tsx                   the chat page
lib/
  minig-client.ts            reads the SSE stream in the browser
.env.local
```

### 5.1 `.env.local`

```bash
# Server-side only. Never prefix these with NEXT_PUBLIC_.
MINIG_URL=http://127.0.0.1:8090
MINIG_API_KEY=<the same value as in minig-serve.env>
```

### 5.2 `app/api/minig/route.ts`

The proxy builds a **new** request from the fields it allows, and closes the connection to minig when the browser stops or leaves. That close is what cancels the run in minig.

It uses `node:http` rather than `fetch`. This repo's example backend found that on Node 25, after garbage collection, `fetch` with an `AbortSignal` could stop cancelling a stream that had already started; the run then kept going with nobody listening.

```ts
// app/api/minig/route.ts
import http from "node:http";

export const runtime = "nodejs";
export const dynamic = "force-dynamic";

const MINIG = new URL(process.env.MINIG_URL ?? "http://127.0.0.1:8090");
const KEY = process.env.MINIG_API_KEY ?? "";
const MAX_PROMPT = 8000;
const SESSION = /^[A-Za-z0-9][A-Za-z0-9_.-]{5,63}$/;
const FOLDER = /^[A-Za-z0-9][A-Za-z0-9_.\/-]{0,200}$/;

export async function POST(req: Request) {
  // Only your own pages may start runs (stops other sites using a signed-in browser).
  const origin = req.headers.get("origin");
  if (origin && origin !== new URL(req.url).origin) {
    return Response.json({ error: "forbidden" }, { status: 403 });
  }
  // TODO: check that the user is signed in (next-auth, your session cookie, …).

  let input: Record<string, unknown>;
  try {
    input = await req.json();
  } catch {
    return Response.json({ error: "send JSON" }, { status: 400 });
  }
  const prompt = typeof input.prompt === "string" ? input.prompt.trim() : "";
  if (!prompt || prompt.length > MAX_PROMPT) {
    return Response.json({ error: `the message must be 1-${MAX_PROMPT} characters` }, { status: 400 });
  }

  // A new request with only the fields the browser may choose.
  const body: Record<string, string> = { prompt };
  if (typeof input.session_id === "string" && SESSION.test(input.session_id)) body.session_id = input.session_id;
  if (typeof input.workspace === "string" && FOLDER.test(input.workspace) && !input.workspace.includes("..")) {
    body.workspace = input.workspace;
  }
  const payload = JSON.stringify(body);

  let upstream: http.ClientRequest | undefined;
  const stop = () => upstream?.destroy();
  req.signal.addEventListener("abort", stop);

  let res: http.IncomingMessage;
  try {
    res = await new Promise<http.IncomingMessage>((resolve, reject) => {
      upstream = http.request(
        {
          hostname: MINIG.hostname,
          port: MINIG.port || 80,
          path: "/v1/agent/stream",
          method: "POST",
          headers: {
            "Content-Type": "application/json",
            "Content-Length": Buffer.byteLength(payload),
            Accept: "text/event-stream",
            ...(KEY ? { Authorization: `Bearer ${KEY}` } : {}),
          },
        },
        resolve,
      );
      upstream.on("error", reject);
      upstream.end(payload);
    });
  } catch {
    return Response.json({ error: "minig is not reachable" }, { status: 502 });
  }

  if (res.statusCode !== 200) {
    let text = "";
    for await (const chunk of res) text += chunk;
    let message = "minig refused the request";
    try {
      message = JSON.parse(text).error ?? message;
    } catch {}
    return Response.json({ error: message }, { status: res.statusCode === 401 ? 502 : res.statusCode ?? 502 });
  }

  let closed = false;
  const stream = new ReadableStream<Uint8Array>({
    start(controller) {
      res.on("data", (chunk: Buffer) => {
        if (!closed) controller.enqueue(new Uint8Array(chunk));
      });
      res.on("end", () => {
        if (!closed) {
          closed = true;
          controller.close();
        }
      });
      res.on("error", () => {
        if (!closed) {
          closed = true;
          controller.error(new Error("the stream from minig broke"));
        }
      });
    },
    cancel() {
      // The browser left or pressed Stop: closing the connection cancels the run in minig.
      closed = true;
      stop();
    },
  });

  return new Response(stream, {
    headers: {
      "Content-Type": "text/event-stream; charset=utf-8",
      "Cache-Control": "no-cache, no-transform",
      "X-Accel-Buffering": "no",
    },
  });
}
```

A `401` from minig is turned into `502`, because it means the app's key is wrong, not that the user is signed out.

### 5.3 `app/api/minig/health/route.ts`

```ts
// app/api/minig/health/route.ts
export const runtime = "nodejs";
export const dynamic = "force-dynamic";

export async function GET() {
  try {
    const res = await fetch(`${process.env.MINIG_URL ?? "http://127.0.0.1:8090"}/v1/health`, {
      cache: "no-store",
      signal: AbortSignal.timeout(6000),
    });
    // Pass on only up / down: the full reply holds local paths and URLs.
    return Response.json({ ok: res.ok });
  } catch {
    return Response.json({ ok: false });
  }
}
```

### 5.4 `lib/minig-client.ts`

`EventSource` cannot send a `POST`, so the stream is read with `fetch`. A network chunk is not an event: one chunk can hold half an event, or several, so the parser keeps what is left over for the next chunk.

```ts
// lib/minig-client.ts
export type MinigEvent = { kind?: string; task_id?: string; message?: string; error?: string; [k: string]: unknown };
export type MinigResult = {
  run_id: string;
  session_id?: string;
  workspace?: string;
  status: string;
  output: string;
  answer?: string;
  usage?: Record<string, number>;
};

export async function runMinig(
  input: { prompt: string; session_id?: string; workspace?: string },
  opts: { signal?: AbortSignal; onEvent?: (name: string, data: MinigEvent) => void } = {},
): Promise<MinigResult> {
  const res = await fetch("/api/minig", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(input),
    signal: opts.signal,
  });
  if (!res.ok || !res.body) {
    const err = await res.json().catch(() => ({}));
    throw new Error(err.error ?? `request failed (${res.status})`);
  }

  const reader = res.body.pipeThrough(new TextDecoderStream()).getReader();
  let buffer = "";
  let result: MinigResult | undefined;

  for (;;) {
    const { value, done } = await reader.read();
    if (done) break;
    buffer += value;
    let end: number;
    while ((end = buffer.indexOf("\n\n")) >= 0) {
      const block = buffer.slice(0, end);
      buffer = buffer.slice(end + 2);
      let name = "message";
      const data: string[] = [];
      for (const line of block.split("\n")) {
        if (line.startsWith(":")) continue; // ": ping"
        if (line.startsWith("event:")) name = line.slice(6).trim();
        else if (line.startsWith("data:")) data.push(line.slice(5).trimStart());
      }
      if (data.length === 0) continue;
      const parsed = JSON.parse(data.join("\n"));
      if (name === "final") result = parsed as MinigResult;
      else if (name === "error" && typeof parsed.error === "string") throw new Error(parsed.error);
      else opts.onEvent?.(name, parsed);
    }
  }
  if (!result) throw new Error("the stream ended without an answer");
  return result;
}
```

### 5.5 `app/page.tsx`

A minimal chat page: one conversation, a project folder, progress lines, Stop, and New chat. The answer is shown as plain text. If you render Markdown, use a library with raw HTML turned off and a sanitiser, because answers contain code and data written by other people ([client-integration.md §7.2](./client-integration.md#72-show-the-answer)).

```tsx
// app/page.tsx
"use client";

import { useEffect, useRef, useState } from "react";
import { runMinig } from "@/lib/minig-client";

type Message = { role: "user" | "agent"; text: string; progress?: string[]; failed?: boolean };

const newSession = () => crypto.randomUUID();

function load(key: string, fallback: string) {
  try {
    return localStorage.getItem(key) ?? fallback;
  } catch {
    return fallback;
  }
}
function save(key: string, value: string) {
  try {
    localStorage.setItem(key, value);
  } catch {}
}

export default function Chat() {
  const [sessionId, setSessionId] = useState("");
  const [workspace, setWorkspace] = useState("pg-v1");
  const [messages, setMessages] = useState<Message[]>([]);
  const [prompt, setPrompt] = useState("");
  const [busy, setBusy] = useState(false);
  const [healthy, setHealthy] = useState<boolean | null>(null);
  const abort = useRef<AbortController | null>(null);

  useEffect(() => {
    setSessionId(load("minig.session", newSession()));
    setWorkspace(load("minig.workspace", "pg-v1"));
    fetch("/api/minig/health").then((r) => r.json()).then((h) => setHealthy(h.ok)).catch(() => setHealthy(false));
  }, []);
  useEffect(() => { if (sessionId) save("minig.session", sessionId); }, [sessionId]);
  useEffect(() => save("minig.workspace", workspace), [workspace]);

  const updateLast = (change: (m: Message) => Message) =>
    setMessages((all) => [...all.slice(0, -1), change(all[all.length - 1])]);

  async function send(text: string) {
    if (!text.trim() || busy) return;
    setPrompt("");
    setBusy(true);
    setMessages((all) => [...all, { role: "user", text }, { role: "agent", text: "", progress: [] }]);
    abort.current = new AbortController();
    try {
      const result = await runMinig(
        { prompt: text, session_id: sessionId, workspace },
        {
          signal: abort.current.signal,
          onEvent: (name, data) => {
            if (name === "session" && typeof data.session_id === "string") setSessionId(data.session_id);
            if (name === "session" && data.workspace) updateLast((m) => ({ ...m, progress: [...(m.progress ?? []), `Working in ${data.workspace}`] }));
            if (["plan", "task_start", "tool_start", "task_done", "synthesizing", "error"].includes(name) && data.message) {
              updateLast((m) => ({ ...m, progress: [...(m.progress ?? []), data.message!] }));
            }
          },
        },
      );
      updateLast((m) => ({ ...m, text: result.output }));
    } catch (err) {
      const stopped = err instanceof DOMException && err.name === "AbortError";
      updateLast((m) => ({ ...m, failed: !stopped, text: stopped ? "Stopped." : `Failed: ${(err as Error).message}` }));
    } finally {
      setBusy(false);
      abort.current = null;
    }
  }

  return (
    <main style={{ maxWidth: 860, margin: "0 auto", padding: 16, fontFamily: "system-ui, sans-serif" }}>
      <header style={{ display: "flex", gap: 8, alignItems: "center", flexWrap: "wrap" }}>
        <strong>minig</strong>
        <span role="status">{healthy === null ? "checking…" : healthy ? "model ready" : "model not reachable"}</span>
        <label style={{ marginLeft: "auto" }}>
          Project{" "}
          <input value={workspace} onChange={(e) => setWorkspace(e.target.value)} disabled={busy} placeholder="pg-v1" />
        </label>
        <button onClick={() => { setSessionId(newSession()); setMessages([]); }} disabled={busy}>New chat</button>
      </header>

      <section style={{ margin: "16px 0" }}>
        {messages.map((m, i) => (
          <article key={i} style={{ margin: "12px 0" }}>
            <b>{m.role === "user" ? "You" : "minig"}</b>
            {m.progress && m.progress.length > 0 && (
              <details open={busy && i === messages.length - 1}>
                <summary>{m.progress.length} steps</summary>
                <ul>{m.progress.map((p, j) => <li key={j}>{p}</li>)}</ul>
              </details>
            )}
            <pre style={{ whiteSpace: "pre-wrap", color: m.failed ? "crimson" : undefined }}>
              {m.text || (busy && i === messages.length - 1 ? "Working… builds can take several minutes." : "")}
            </pre>
          </article>
        ))}
      </section>

      <form onSubmit={(e) => { e.preventDefault(); send(prompt); }} style={{ display: "flex", gap: 8 }}>
        <label htmlFor="prompt" style={{ position: "absolute", left: -9999 }}>Message</label>
        <textarea id="prompt" value={prompt} onChange={(e) => setPrompt(e.target.value)} rows={3} style={{ flex: 1 }}
          onKeyDown={(e) => { if (e.key === "Enter" && !e.shiftKey) { e.preventDefault(); send(prompt); } }} />
        {busy
          ? <button type="button" onClick={() => abort.current?.abort()}>Stop</button>
          : <button type="submit">Send</button>}
      </form>
      <p style={{ display: "flex", gap: 8 }}>
        <button onClick={() => send("yes")} disabled={busy}>Confirm plan</button>
        <button onClick={() => send("continue")} disabled={busy}>Continue</button>
        <button onClick={() => send("move on")} disabled={busy}>Move on</button>
      </p>
    </main>
  );
}
```

Run it:

```bash
npm run dev          # http://localhost:3000
```

---

## 6. Conversations

A conversation works as in a Zed thread, as long as every message carries the same `session_id` and `workspace`. Plans and history are saved in the project's `.minig/` folder only when the server runs with `MINIG_WORKSPACE_MODE=local` and `MINIG_ALLOW_WRITE=true`. Without them, every message is a new task.

1. **Ask for a build.** For example: "build a FastAPI service for the users table in blue_admin". The answer is the plan and asks you to confirm it.
2. **Confirm.** Send `yes`. The build then runs until it is done: failed files and setup commands are retried, then skipped so the rest can be built, all in one run. You see progress events throughout.
3. **Continue.** If the answer lists unfinished or skipped steps, send `continue` to try them again, or `move on` to leave the failed ones out. Messages such as "skip the psql step" or "go on with the next step" work too.
4. **New chat.** Use a new `session_id`. The project's history in `.minig/` stays, so a new chat can still continue an unfinished plan in that folder.

Some details:

- **One run per session at a time.** A new message in a session stops the run still going there, as in Zed. Different sessions can run side by side, but with llama.cpp started with `-np 1` they wait for each other.
- **Stop** aborts the browser's request. The route handler closes its connection, and minig cancels the run. Closing the tab does the same.
- **A broken stream cannot be resumed.** Sending the message again starts a new run in the same session. For a build, `continue` picks up where the plan stopped, because progress is saved in the project.
- The server forgets a session's scratch notes after 2 hours without messages. The plan and history in the project are kept.

---

## 7. Calling minig directly from the browser

Use this only when you are the only user, or everyone who can sign in is trusted. Without the route handler, nothing limits the request fields: any valid token can choose `allowed_tools`, `workspace_mode` and `llm_config`.

**minig settings:**

```bash
MINIG_CORS_ORIGINS=http://localhost:3000          # your app's origin(s), comma-separated
KEYCLOAK_CERTIFICATE_URL=https://keycloak.example.com/realms/<realm>/protocol/openid-connect/certs
KEYCLOAK_ISSUER=https://keycloak.example.com/realms/<realm>
KEYCLOAK_CLIENT_ID=<client>
# KEYCLOAK_REQUIRED_ROLE=minig-user
# leave MINIG_API_KEY unset, or keep it secret: it must never be in browser code
```

minig answers the browser's preflight `OPTIONS` request for the listed origins before it checks auth, and allows the `Authorization`, `Content-Type`, `Accept` and `Last-Event-ID` headers. Other origins get no CORS headers, so the browser blocks them. `*` is accepted but not recommended.

**The token:** the access token your app gets from Keycloak (for example from next-auth's Keycloak provider) must name `KEYCLOAK_CLIENT_ID` in `aud`, or have been issued to it (`azp`). If your Next.js app uses its own client, add an audience mapper in Keycloak that puts minig's client ID into `aud`.

**The call:** same as `runMinig` above, with these changes:

```ts
const res = await fetch(`${process.env.NEXT_PUBLIC_MINIG_URL}/v1/agent/stream`, {
  method: "POST",
  headers: { "Content-Type": "application/json", Authorization: `Bearer ${accessToken}` },
  body: JSON.stringify({ prompt, session_id, workspace }),
  signal,
});
```

`NEXT_PUBLIC_MINIG_URL` is fine to expose; it is only an address. The token expires, typically after 5 minutes, so refresh it before each message. minig checks the token when the request starts, so a run already going is not stopped when the token expires.

---

## 8. Zed and the web app together

You can keep using Zed while `minig serve` runs. Both talk to the same llama.cpp and db-introspect.

- llama.cpp started with `-np 1` serves one request at a time, so a Zed run and a web run wait for each other.
- **Do not build the same project from both at once.** They would write the same files and the same `.minig/` plan. One after the other is fine: a plan started in Zed can be continued from the web app, and the other way round.
- The server's port must not be one that another program already uses: llama.cpp is on 8080 and your v2-pg2 service is on 7500, so use 8090.

---

## 9. Security checklist

- [ ] `MINIG_SERVER_HOST=127.0.0.1`. With `MINIG_WORKSPACE_MODE=local` and `MINIG_ALLOW_WRITE=true`, a caller can write files and run setup commands in your projects.
- [ ] `MINIG_API_KEY` is set, long and random, and only in server-side env files (no `NEXT_PUBLIC_`).
- [ ] The route handler builds a new request with only `prompt`, `session_id` and `workspace`, and never forwards `llm_config` or `X-LLM-*` headers.
- [ ] The route handler checks the `Origin` header and that the user is signed in before anyone else can reach the app.
- [ ] `MINIG_WORKSPACE` is the narrowest folder that holds your projects. Requests cannot leave it, even through symlinks.
- [ ] Answers are shown as text, or as sanitised Markdown with images removed.
- [ ] `.env`, `minig-serve.env` and `.env.local` are in `.gitignore`.
- [ ] The `/v1/health` reply (local paths and URLs) is not passed to the browser.
- [ ] For direct browser calls only: `MINIG_CORS_ORIGINS` lists exact origins, and Keycloak is on.

The build gates still apply over HTTP: database clients, migrations and DDL in setup commands are refused, and a plan cannot use a port that another program already uses.

---

## 10. Troubleshooting

| What you see | Cause and fix |
|---|---|
| `minig is not reachable` (502) | `minig serve` is not running, or `MINIG_URL` has the wrong port. |
| 502 with `unauthorized` in the server log | `MINIG_API_KEY` differs between `minig-serve.env` and `.env.local`. |
| Health says the model is not reachable | llama.cpp is stopped, loading, or busy (with `-np 1`, a Zed run blocks it). |
| `workspace … does not exist inside the server workspace` | The folder name is relative to `MINIG_WORKSPACE`; check the spelling. |
| `this server has no local workspace` | The server started without `MINIG_WORKSPACE_MODE=local` or `--workspace-mode local`. |
| The agent plans but writes nothing | `MINIG_ALLOW_WRITE=true` is missing on the server. |
| "continue" starts a new task | A different `session_id` or `workspace` was sent, or the server runs without `MINIG_ALLOW_WRITE=true` (nothing is saved then). |
| Progress arrives all at once at the end | Something buffers the stream. Check that the route handler returns the `ReadableStream` directly, that `compress` is not gzip-buffering it (`compress: false` in `next.config.js`), and that nginx has `proxy_buffering off`. |
| The stream closes after about 60 seconds | A proxy dropped the connection. minig sends `: ping` every 15 s; check that every proxy in between passes it on. |
| The run continues after Stop | Some link in Browser → route handler → minig did not close. Check that `cancel()` in the route handler is reached and destroys the upstream request. |
| CORS error in the browser (section 7) | The page's exact origin (scheme, host and port) is not in `MINIG_CORS_ORIGINS`. |
| 401 with `invalid_token` (section 7) | The token is expired, from another realm, or not issued for `KEYCLOAK_CLIENT_ID`. |

---

## Related pages

- [client-integration.md](./client-integration.md): browser clients in general, nginx and systemd for going live.
- [agent-guide.md](./agent-guide.md): all settings, Keycloak protection, the build flow.
- [technical.md](./technical.md): how the server and the engine work.
