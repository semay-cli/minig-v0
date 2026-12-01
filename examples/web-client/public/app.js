// Browser client for the stream. EventSource cannot send a POST request, so
// this reads the stream with fetch.

// SSEParser turns text, cut at any point, into events.
export class SSEParser {
  #buffer = "";

  push(text) {
    this.#buffer += text;
    // Keep a last \r: the \n that belongs to it may still arrive.
    let keep = "";
    if (this.#buffer.endsWith("\r")) {
      keep = "\r";
      this.#buffer = this.#buffer.slice(0, -1);
    }
    const blocks = this.#buffer.replace(/\r\n?/g, "\n").split("\n\n");
    this.#buffer = blocks.pop() + keep;
    const events = [];
    for (const block of blocks) {
      let name = "message";
      const data = [];
      for (const line of block.split("\n")) {
        if (line === "" || line.startsWith(":")) continue; // a comment, such as a ping
        const at = line.indexOf(":");
        const field = at < 0 ? line : line.slice(0, at);
        const value = at < 0 ? "" : line.slice(at + 1).replace(/^ /, "");
        if (field === "event") name = value;
        if (field === "data") data.push(value);
      }
      if (data.length > 0) events.push({ name, data: JSON.parse(data.join("\n")) });
    }
    return events;
  }
}

// runAgent sends a prompt and calls onEvent(name, data) for each event. It
// returns the data of the final event. A stream that ends without one failed,
// whatever was shown before.
export async function runAgent(prompt, { signal, onEvent = () => {}, url = "/api/agent/stream", fetcher = fetch } = {}) {
  const response = await fetcher(url, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ prompt }),
    signal,
  });
  if (!response.ok) {
    // Failures before the stream starts are plain JSON.
    const body = await response.json().catch(() => ({}));
    throw new Error(body.error ?? `HTTP ${response.status}`);
  }
  const parser = new SSEParser();
  const reader = response.body.pipeThrough(new TextDecoderStream()).getReader();
  let final = null;
  for (;;) {
    const { value, done } = await reader.read();
    if (done) break;
    for (const event of parser.push(value)) {
      // Only an error event with "error" ends the run. One with "message"
      // is progress, such as a step that will be tried again.
      if (event.name === "error" && event.data.error) throw new Error(event.data.error);
      if (event.name === "final") final = event.data;
      else onEvent(event.name, event.data);
    }
  }
  if (!final) throw new Error("the connection closed before the answer arrived");
  return final;
}

function start() {
  const $ = (id) => document.getElementById(id);
  let abort = null;

  // textContent shows text as text. Answers hold database values, log lines,
  // and code, and any of them can contain HTML.
  const addStep = (text) => {
    const item = document.createElement("li");
    item.textContent = text;
    $("steps").append(item);
  };

  const show = {
    plan: (e) => addStep(e.message),
    task_start: (e) => addStep(`Step ${e.task_index}/${e.task_total}: ${e.message}`),
    tool_start: (e) => addStep(`Running: ${e.message}`),
    tool_result: (e) => addStep(`Result: ${e.message}`),
    error: (e) => addStep(`Problem: ${e.message}`),
    synthesizing: () => addStep("Writing the answer"),
  };

  $("form").addEventListener("submit", async (submit) => {
    submit.preventDefault();
    const prompt = $("prompt").value.trim();
    if (!prompt || abort) return;
    abort = new AbortController();
    $("send").disabled = true;
    $("stop").disabled = false;
    $("steps").replaceChildren();
    $("answer").textContent = "";
    $("status").textContent = "Working…";
    try {
      const result = await runAgent(prompt, {
        signal: abort.signal,
        onEvent: (name, data) => show[name]?.(data),
      });
      $("answer").textContent = result.output;
      // "completed" only means that the run ended. The answer itself says
      // what could not be checked.
      $("status").textContent = "Finished. Read the answer for anything that was not checked.";
    } catch (err) {
      $("status").textContent = err.name === "AbortError" ? "Stopped." : `Failed: ${err.message}`;
    } finally {
      abort = null;
      $("send").disabled = false;
      $("stop").disabled = true;
    }
  });
  $("stop").addEventListener("click", () => abort?.abort());
}

if (typeof document !== "undefined") start();
