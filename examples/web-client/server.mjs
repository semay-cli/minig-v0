// A small backend between a browser and minig. It needs Node 20 or newer and
// no packages. See docs/client-integration.md.
//
// It listens on this computer only and has no user login, so do not expose it
// as it is: add your own sign-in where currentUser() is called.
//
//   MINIG_URL      http://127.0.0.1:8090   where "minig serve" listens
//   MINIG_API_KEY  (required)              the key minig was started with
//   PORT           3000
import http from "node:http";
import https from "node:https";
import { readFile } from "node:fs/promises";
import { pathToFileURL } from "node:url";

// The browser sends only a prompt. Everything that decides what minig may do
// is set here. Do not copy these fields from a request: workspace_mode
// "ephemeral" can run shell commands, and llm_config can send the model key
// to another server.
const READ_ONLY_TOOLS = ["db_graphql", "gitlab", "lgtm"];
const MAX_PROMPT = 4000;
const MAX_BODY = 16 * 1024;
const SECURITY_HEADERS = {
  "Content-Security-Policy": "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'",
  "X-Content-Type-Options": "nosniff",
  "Referrer-Policy": "no-referrer",
  "Cache-Control": "no-store",
};
const FILES = {
  "/": ["index.html", "text/html; charset=utf-8"],
  "/app.js": ["app.js", "text/javascript; charset=utf-8"],
  "/style.css": ["style.css", "text/css; charset=utf-8"],
};

// Replace this with your own sign-in. Return null to refuse the request.
function currentUser(_req) {
  return { id: "local" };
}

function sendJSON(res, status, body) {
  res.writeHead(status, { ...SECURITY_HEADERS, "Content-Type": "application/json" });
  res.end(JSON.stringify(body));
}

async function readBody(req) {
  const chunks = [];
  let size = 0;
  for await (const chunk of req) {
    size += chunk.length;
    if (size > MAX_BODY) throw Object.assign(new Error("the request is too large"), { status: 413 });
    chunks.push(chunk);
  }
  try {
    return JSON.parse(Buffer.concat(chunks).toString("utf8"));
  } catch {
    throw Object.assign(new Error("the request is not valid JSON"), { status: 400 });
  }
}

// callMinig starts a run. It uses http.request instead of fetch: after memory
// cleanup, fetch can stop listening to its abort signal, and then a stopped
// run goes on. Destroying the returned request always closes the connection.
function callMinig(url, apiKey, body) {
  const request = (url.protocol === "https:" ? https : http).request(url, {
    method: "POST",
    agent: false, // one connection for each run
    headers: {
      "Content-Type": "application/json",
      "Content-Length": Buffer.byteLength(body),
      Authorization: `Bearer ${apiKey}`,
    },
  });
  const response = new Promise((resolve, reject) => {
    request.on("response", resolve);
    request.on("error", reject);
    request.on("close", () => reject(new Error("the connection closed")));
  });
  request.end(body);
  return { request, response };
}

export function createApp({
  minigURL,
  apiKey,
  port,
  maxRuns = 1, // a llama.cpp server started with -np 1 runs one at a time
  maxRunMs = 20 * 60 * 1000,
  pingMs = 15 * 1000,
  log = console.error,
}) {
  let active = 0;

  async function stream(req, res) {
    // Another website can make a browser send requests here. It cannot send
    // JSON with this page's origin.
    if (req.headers.origin !== `http://${req.headers.host}`) return sendJSON(res, 403, { error: "wrong origin" });
    if (!/^application\/json\b/i.test(req.headers["content-type"] ?? "")) return sendJSON(res, 415, { error: "send JSON" });
    if (!currentUser(req)) return sendJSON(res, 401, { error: "sign in first" });

    const body = await readBody(req);
    const prompt = typeof body?.prompt === "string" ? body.prompt.trim() : "";
    if (!prompt || prompt.length > MAX_PROMPT) {
      return sendJSON(res, 400, { error: `the prompt must have 1 to ${MAX_PROMPT} characters` });
    }
    if (active >= maxRuns) return sendJSON(res, 429, { error: "another run is in progress; try again when it ends" });

    active++;
    // Closing the connection to minig cancels its run. That happens when the
    // browser stops or leaves, and when a run takes too long.
    let timedOut = false;
    let timer;
    let ping;
    let call;
    const stop = () => call?.request.destroy();
    try {
      call = callMinig(
        new URL("/v1/agent/stream", minigURL),
        apiKey,
        JSON.stringify({ prompt, workspace_mode: "none", allowed_tools: READ_ONLY_TOOLS }),
      );
      timer = setTimeout(() => {
        timedOut = true;
        stop();
      }, maxRunMs);
      res.on("close", stop);
      if (res.destroyed) stop(); // the browser left while its request was read
      const upstream = await call.response;
      if (upstream.statusCode !== 200) {
        // minig's own message can name internal addresses: log it, do not show it.
        let detail = "";
        for await (const chunk of upstream) if (detail.length < 500) detail += chunk;
        log(`minig answered HTTP ${upstream.statusCode}: ${detail.slice(0, 500)}`);
        return sendJSON(res, 502, { error: "the agent did not accept the request; see the server log" });
      }
      res.writeHead(200, {
        ...SECURITY_HEADERS,
        "Content-Type": "text/event-stream; charset=utf-8",
        "X-Accel-Buffering": "no", // nginx would hold events back
      });
      res.flushHeaders();
      // minig can be silent for minutes while the model works, and a proxy
      // closes a silent connection. A comment may only go between events.
      let betweenEvents = true;
      ping = setInterval(() => {
        if (betweenEvents) res.write(": ping\n\n");
      }, pingMs);
      let tail = "";
      for await (const chunk of upstream) {
        tail = (tail + chunk.toString("latin1")).slice(-2);
        betweenEvents = tail === "\n\n";
        if (!res.write(chunk)) {
          await new Promise((resolve) => {
            const done = () => {
              res.off("drain", done);
              res.off("close", done);
              resolve();
            };
            res.on("drain", done);
            res.on("close", done);
            if (res.destroyed) done();
          });
        }
      }
      res.end();
    } catch (err) {
      if (!res.destroyed || timedOut) {
        if (!timedOut) log(`minig request failed: ${err?.code ?? err?.message}`);
        const error = timedOut ? "the run took too long and was stopped" : "the connection to the agent failed";
        if (!res.headersSent) sendJSON(res, timedOut ? 504 : 502, { error });
        else res.end(`\n\nevent: error\ndata: ${JSON.stringify({ error })}\n\n`);
      }
    } finally {
      clearTimeout(timer);
      clearInterval(ping);
      stop();
      active--;
    }
  }

  return http.createServer(async (req, res) => {
    try {
      // Without this check, a website whose name is made to point to this
      // computer could read the answers (DNS rebinding).
      const listening = port ?? req.socket.localPort;
      if (![`127.0.0.1:${listening}`, `localhost:${listening}`].includes(req.headers.host)) {
        return sendJSON(res, 421, { error: "unknown host" });
      }
      const path = new URL(req.url, "http://localhost").pathname;
      if (req.method === "POST" && path === "/api/agent/stream") return await stream(req, res);
      const file = req.method === "GET" && Object.hasOwn(FILES, path) ? FILES[path] : null;
      if (!file) return sendJSON(res, 404, { error: "not found" });
      const content = await readFile(new URL(`./public/${file[0]}`, import.meta.url));
      res.writeHead(200, { ...SECURITY_HEADERS, "Content-Type": file[1] });
      res.end(content);
    } catch (err) {
      if (!err.status) log(err);
      if (!res.headersSent) sendJSON(res, err.status ?? 500, { error: err.status ? err.message : "internal error" });
      else res.destroy();
    }
  });
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  const apiKey = process.env.MINIG_API_KEY?.trim();
  if (!apiKey) {
    console.error("Set MINIG_API_KEY to the key that minig serve was started with.");
    process.exit(1);
  }
  const port = Number(process.env.PORT ?? 3000);
  const minigURL = process.env.MINIG_URL ?? "http://127.0.0.1:8090";
  createApp({ minigURL, apiKey, port }).listen(port, "127.0.0.1", () => {
    console.log(`Open http://127.0.0.1:${port} (minig at ${minigURL})`);
  });
}
