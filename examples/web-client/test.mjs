// Run with: node --test examples/web-client/test.mjs
import assert from "node:assert/strict";
import http from "node:http";
import { once } from "node:events";
import { test } from "node:test";
import { setFlagsFromString } from "node:v8";
import { runInNewContext } from "node:vm";
import { createApp } from "./server.mjs";
import { runAgent, SSEParser } from "./public/app.js";

const listen = async (server) => {
  server.listen(0, "127.0.0.1");
  await once(server, "listening");
  return `http://127.0.0.1:${server.address().port}`;
};

// setup starts a stand-in for minig, and the backend in front of it.
async function setup(t, answer, options = {}) {
  const seen = [];
  const minig = http.createServer(async (req, res) => {
    let body = "";
    for await (const chunk of req) body += chunk;
    const call = { req, body: JSON.parse(body), closed: once(res, "close") };
    seen.push(call);
    await answer(res, call);
  });
  const minigURL = await listen(minig);
  const app = createApp({ minigURL, apiKey: "server-key", log: () => {}, ...options });
  const base = await listen(app);
  t.after(() => {
    for (const s of [app, minig]) {
      s.closeAllConnections();
      s.close();
    }
  });
  // A browser adds Origin by itself.
  const fetcher = (url, init) => fetch(base + url, { ...init, headers: { ...init.headers, Origin: base } });
  return { base, seen, fetcher };
}

const event = (name, data) => `event: ${name}\ndata: ${JSON.stringify(data)}\n\n`;

test("the parser handles text cut at any point", () => {
  const text = `: ping\n\n${event("plan", { message: "é" })}${event("final", { output: "a\nb" })}`;
  for (const source of [text, text.replaceAll("\n", "\r\n")]) {
    for (let size = 1; size < source.length; size++) {
      const parser = new SSEParser();
      const events = [];
      for (let i = 0; i < source.length; i += size) events.push(...parser.push(source.slice(i, i + size)));
      assert.deepEqual(events, [
        { name: "plan", data: { message: "é" } },
        { name: "final", data: { output: "a\nb" } },
      ], `pieces of ${size}`);
    }
  }
});

test("a run streams, and the browser cannot choose tools, mode, or model", async (t) => {
  const { base, seen, fetcher } = await setup(t, (res) => {
    res.writeHead(200, { "Content-Type": "text/event-stream" });
    res.write(event("plan", { message: "one" }));
    // A character cut between two chunks must survive.
    const bytes = Buffer.from(event("final", { output: "ሰላም" }));
    res.write(bytes.subarray(0, 40));
    setTimeout(() => res.end(bytes.subarray(40)), 20);
  });
  const events = [];
  const final = await runAgent("  hello ", { fetcher, onEvent: (name, data) => events.push([name, data.message]) });
  assert.equal(final.output, "ሰላም");
  assert.deepEqual(events, [["plan", "one"]]);

  const hostile = await fetch(`${base}/api/agent/stream`, {
    method: "POST",
    headers: { "Content-Type": "application/json", Origin: base, "X-LLM-Base-URL": "http://evil.test" },
    body: JSON.stringify({ prompt: "x", workspace_mode: "ephemeral", allowed_tools: ["workspace_terminal"], llm_config: { base_url: "http://evil.test" } }),
  });
  await hostile.text();
  for (const call of seen) {
    assert.deepEqual(Object.keys(call.body), ["prompt", "workspace_mode", "allowed_tools"]);
    assert.equal(call.body.workspace_mode, "none");
    assert.deepEqual(call.body.allowed_tools, ["db_graphql", "gitlab", "lgtm"]);
    assert.equal(call.req.headers.authorization, "Bearer server-key");
    assert.equal(call.req.headers["x-llm-base-url"], undefined);
  }
  assert.equal(seen[0].body.prompt, "hello");
});

test("unsafe or invalid requests never reach minig", async (t) => {
  const { base, seen } = await setup(t, (res) => res.end());
  const post = (headers, body) => fetch(`${base}/api/agent/stream`, { method: "POST", headers, body });
  const json = { "Content-Type": "application/json", Origin: base };
  const ok = JSON.stringify({ prompt: "x" });
  const statuses = [
    [403, await post({ ...json, Origin: "http://evil.test" }, ok)],
    [403, await post({ "Content-Type": "application/json" }, ok)],
    [415, await post({ ...json, "Content-Type": "text/plain" }, ok)],
    [400, await post(json, "{")],
    [400, await post(json, "null")],
    [400, await post(json, JSON.stringify({ prompt: " " }))],
    [400, await post(json, JSON.stringify({ prompt: "x".repeat(4001) }))],
    [413, await post(json, JSON.stringify({ prompt: "x".repeat(20000) }))],
    [404, await fetch(`${base}/../server.mjs`)],
    [404, await fetch(`${base}/constructor`)],
  ];
  for (const [want, res] of statuses) assert.equal(res.status, want);

  const rebound = await new Promise((resolve, reject) => {
    http.get(base, { headers: { Host: "evil.test" } }, (res) => resolve(res.resume())).on("error", reject);
  });
  assert.equal(rebound.statusCode, 421);

  const page = await fetch(base);
  assert.equal(page.status, 200);
  assert.match(page.headers.get("content-security-policy"), /script-src 'self'/);
  assert.equal((await page.text()).includes("server-key"), false);
  assert.equal(seen.length, 0);
});

test("one run at a time; stopping in the browser cancels the run", async (t) => {
  const { seen, fetcher } = await setup(t, (res) => {
    res.writeHead(200);
    res.write(event("plan", { message: "working" }));
  }, { pingMs: 10 });
  const abort = new AbortController();
  const started = Promise.withResolvers?.() ?? (() => {
    const d = {};
    d.promise = new Promise((resolve) => (d.resolve = resolve));
    return d;
  })();
  const run = runAgent("long", { fetcher, signal: abort.signal, onEvent: started.resolve });
  await started.promise;
  await assert.rejects(runAgent("second", { fetcher }), /another run is in progress/);
  await new Promise((resolve) => setTimeout(resolve, 50)); // some pings arrive
  abort.abort();
  await assert.rejects(run, { name: "AbortError" });
  await seen[0].closed; // minig sees the connection close
  assert.equal(seen.length, 1);

  // The place is free again.
  const again = new AbortController();
  const restarted = new Promise((resolve) => {
    const tryAgain = () => runAgent("third", { fetcher, signal: again.signal, onEvent: resolve }).catch((err) => {
      if (/in progress/.test(err.message)) setTimeout(tryAgain, 10);
    });
    tryAgain();
  });
  await restarted;
  again.abort();
});

// Seen with a real server: after memory cleanup, stopping no longer reached
// minig, its run went on, and every later request got 429.
test("stopping still works after memory cleanup", async (t) => {
  setFlagsFromString("--expose-gc");
  const collect = runInNewContext("gc");
  const { base, seen } = await setup(t, (res) => {
    res.writeHead(200);
    res.write(event("plan", { message: "working" }));
  });
  const pause = (ms) => new Promise((resolve) => setTimeout(resolve, ms));
  for (let run = 1; run <= 4; run++) {
    const status = await new Promise((resolve, reject) => {
      const req = http.request(`${base}/api/agent/stream`, {
        method: "POST",
        agent: false,
        headers: { "Content-Type": "application/json", Origin: base },
      }, (res) => {
        res.on("error", () => {}); // stopping ends it early
        res.once("data", async () => {
          for (let i = 0; i < 3; i++) {
            await pause(10);
            collect();
          }
          resolve(res.statusCode);
          req.destroy();
        });
      });
      req.on("error", reject);
      req.end(JSON.stringify({ prompt: "x" }));
    });
    assert.equal(status, 200, `run ${run}`);
    await seen[run - 1].closed; // minig sees the connection close
    await pause(20);
  }
});

test("failures are reported, and internal details stay on the server", async (t) => {
  let answer;
  const { fetcher } = await setup(t, (res) => answer(res), { maxRunMs: 150 });
  answer = (res) => res.writeHead(400).end('{"error":"secret http://10.0.0.5"}');
  await assert.rejects(runAgent("x", { fetcher }), (err) => /did not accept/.test(err.message) && !err.message.includes("10.0.0.5"));
  answer = (res) => res.writeHead(200).end(event("error", { error: "the model is down" }));
  await assert.rejects(runAgent("x", { fetcher }), /the model is down/);
  answer = (res) => res.writeHead(200).end(event("error", { kind: "error", message: "retrying" }) + event("final", { output: "ok" }));
  assert.equal((await runAgent("x", { fetcher })).output, "ok");
  answer = (res) => res.writeHead(200).end(event("plan", { message: "then nothing" }));
  await assert.rejects(runAgent("x", { fetcher }), /closed before the answer/);
  answer = (res) => {
    res.writeHead(200);
    res.write(event("plan", { message: "x" }));
    setTimeout(() => res.destroy(), 20);
  };
  await assert.rejects(runAgent("x", { fetcher }), /connection to the agent failed/);
  answer = (res) => {
    res.writeHead(200);
    res.write(event("plan", { message: "slow" }));
  };
  await assert.rejects(runAgent("x", { fetcher }), /took too long/);
  answer = () => {}; // no headers at all
  await assert.rejects(runAgent("x", { fetcher }), /took too long/);
});
