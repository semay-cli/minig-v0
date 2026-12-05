# IDE and Python service setup

The full walkthrough of every mode (terminal, IDE, HTTP, triage, MCP) is [`agent-guide.md`](./agent-guide.md). This page is only the config you paste into an editor or a service.

`minig` is one binary with two modes.

- `minig acp` speaks the Agent Client Protocol on stdin/stdout. Zed, IntelliJ IDEA, and VS Code start it and pass `LLAMA_CPP_URL`, `LLAMA_CPP_API_KEY`, and `LLAMA_CPP_MODEL` in the process environment. File reads, writes, and terminal commands are delegated back to the IDE (`fs/read_text_file`, `fs/write_text_file`, `terminal/create`) so diffs and permission prompts stay in the editor.
- `minig serve` is a working-directory-free HTTP service (`workspace_mode=none`) for Python automation. Each request can override the llama.cpp server with `X-LLM-Base-URL`, `X-LLM-API-Key`, and `X-LLM-Model`.

Resolution order for the model endpoint, highest first:

1. HTTP headers or the request body's `llm_config` (serve only).
2. `LLAMA_CPP_URL`, `LLAMA_CPP_API_KEY`, `LLAMA_CPP_MODEL` from the IDE or the process environment.
3. `~/.config/minig/config.json`, then the built-in defaults (`http://127.0.0.1:8080`, model `local`).

Copy the JSON samples from [`configs/ide/`](../configs/ide/) into the files named below. Replace the binary path and the `<…>` placeholders with your own values; [the table below](#the-settings-in-these-samples) says what each setting does.

## Zed

Merge this into `~/.config/zed/settings.json`. The matching fragment is [`configs/ide/zed.settings.json`](../configs/ide/zed.settings.json).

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
        "MINIG_ALLOW_WRITE": "true",
        "MINIG_DB_GRAPHQL_URL": "http://localhost:9500",
        "MINIG_DB_GRAPHQL_TOKEN_URL": "https://keycloak.example.com/realms/<realm>/protocol/openid-connect/token",
        "MINIG_DB_GRAPHQL_CLIENT_ID": "<service-account-client-id>",
        "MINIG_DB_GRAPHQL_CLIENT_SECRET": "<client-secret>",
        "MINIG_DB_GRAPHQL_SCOPE": "",
        "MINIG_DB_GRAPHQL_ALLOW_INSECURE_HTTP": "false",
        "MINIG_DB_GRAPHQL_TLS_INSECURE_SKIP_VERIFY": "",
        "MINIG_DB_GRAPHQL_TLS_CA_FILE": "",
        "MINIG_GITLAB_URL": "",
        "MINIG_GITLAB_TOKEN": "",
        "MINIG_GITLAB_PROJECTS": "",
        "MINIG_GRAFANA_URL": "",
        "MINIG_GRAFANA_TOKEN": "",
        "MINIG_MAX_AUTHOR_PASSES": "0",
        "MINIG_TLS_INSECURE_SKIP_VERIFY": "false",
        "MINIG_TLS_CA_FILE": ""
      }
    }
  }
}
```

Leave `LLAMA_CPP_API_KEY` empty when `llama-server` has no token. Set it when the server expects `Authorization: Bearer`.

### The settings in these samples

The three files carry the same `env` block. **An empty value means "not set"**, so you can leave optional lines in place.

| Setting | Sample value | What to do |
|---|---|---|
| `LLAMA_CPP_URL` | `http://127.0.0.1:8080` | Your llama.cpp server. |
| `LLAMA_CPP_API_KEY` | empty | Set it only when `llama-server` was started with `--api-key`. |
| `LLAMA_CPP_MODEL` | `local` | The model name sent to llama.cpp. |
| `MINIG_ALLOW_WRITE` | `true` | `minig acp` writes by default; `false` gives a read-only session (history and `/compact` are then off). |
| `MINIG_DB_GRAPHQL_URL` | `http://localhost:9500` | The db-introspect GraphQL service; `off` removes the `db_graphql` tool. |
| `MINIG_DB_GRAPHQL_TOKEN_URL` | Keycloak token endpoint | **The service has Keycloak on:** fill in this line and the two below, and minig gets and renews its own tokens. **It has no Keycloak:** empty all three. |
| `MINIG_DB_GRAPHQL_CLIENT_ID` | `<service-account-client-id>` | A confidential Keycloak client with Service accounts roles enabled. |
| `MINIG_DB_GRAPHQL_CLIENT_SECRET` | `<client-secret>` | Its secret. Or leave this empty and set `MINIG_DB_GRAPHQL_CLIENT_SECRET_FILE` to a file that holds it. |
| `MINIG_DB_GRAPHQL_SCOPE` | empty | Only if your realm needs a scope. |
| `MINIG_DB_GRAPHQL_ALLOW_INSECURE_HTTP` | `false` | `true` only for an `http://` Keycloak on a trusted internal network (localhost is always allowed). |
| `MINIG_DB_GRAPHQL_TLS_INSECURE_SKIP_VERIFY` | empty | `true` turns certificate verification off for the GraphQL service and its token endpoint; empty follows `MINIG_TLS_INSECURE_SKIP_VERIFY`. |
| `MINIG_DB_GRAPHQL_TLS_CA_FILE` | empty | A PEM file with the CA that signed their certificates (a private CA). Verification stays on. |
| `MINIG_GITLAB_URL` / `_TOKEN` / `_PROJECTS` | empty | Fill in to give minig the `gitlab` tool (read-only token; projects as full paths, comma-separated). |
| `MINIG_GRAFANA_URL` / `_TOKEN` | empty | Fill in to give minig the `lgtm` tool (Loki, Tempo, Mimir through Grafana). |
| `MINIG_MAX_AUTHOR_PASSES` | `0` | `0` keeps an approved build going until it is done; a number caps the passes. |
| `MINIG_TLS_INSECURE_SKIP_VERIFY` | `false` | `true` turns certificate verification off for every connection that has no setting of its own (Keycloak, GraphQL, GitLab, Grafana, llama.cpp, web pages, webhooks, local checks, the browser). |
| `MINIG_TLS_CA_FILE` | empty | A PEM CA bundle trusted by every connection that has no CA file of its own, for example a company proxy's CA. |

If the token endpoint values are left as the `<…>` placeholders, every database call fails with a login error, so fill them in or empty them. Instead of a client, you can set `MINIG_DB_GRAPHQL_AUTH` to a whole `Authorization` value, such as `Bearer <token>`, but such a token stops working when it expires.

The [agent guide](./agent-guide.md#logging-in-with-client-credentials) explains the Keycloak client setup, and [TLS certificate verification](./agent-guide.md#tls-certificate-verification) lists the prefix for each kind of connection. For debugging, add `"MINIG_DEBUG_WORKER": "1"` or `"MINIG_DEBUG_PLAN": "1"` to `env`.

### minig's own config file

[`configs/minig/config.json`](../configs/minig/config.json) is a sample `~/.config/minig/config.json`. It is read by every mode before the environment, which overrides it. It holds the model, the server and Keycloak settings for `minig serve`, and the limits. The data-source settings above exist only as environment variables.

## IntelliJ IDEA and other JetBrains IDEs

Write [`configs/ide/jetbrains.acp.json`](../configs/ide/jetbrains.acp.json) to `~/.jetbrains/acp.json`. `command` has to be the absolute path of the `minig` binary (`args` is `["acp"]`); `go env GOPATH` shows where `go install` put it.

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
        "MINIG_ALLOW_WRITE": "true",
        "MINIG_DB_GRAPHQL_URL": "http://localhost:9500",
        "MINIG_DB_GRAPHQL_TOKEN_URL": "https://keycloak.example.com/realms/<realm>/protocol/openid-connect/token",
        "MINIG_DB_GRAPHQL_CLIENT_ID": "<service-account-client-id>",
        "MINIG_DB_GRAPHQL_CLIENT_SECRET": "<client-secret>",
        "MINIG_DB_GRAPHQL_SCOPE": "",
        "MINIG_DB_GRAPHQL_ALLOW_INSECURE_HTTP": "false",
        "MINIG_DB_GRAPHQL_TLS_INSECURE_SKIP_VERIFY": "",
        "MINIG_DB_GRAPHQL_TLS_CA_FILE": "",
        "MINIG_GITLAB_URL": "",
        "MINIG_GITLAB_TOKEN": "",
        "MINIG_GITLAB_PROJECTS": "",
        "MINIG_GRAFANA_URL": "",
        "MINIG_GRAFANA_TOKEN": "",
        "MINIG_MAX_AUTHOR_PASSES": "0",
        "MINIG_TLS_INSECURE_SKIP_VERIFY": "false",
        "MINIG_TLS_CA_FILE": ""
      }
    }
  }
}
```

## VS Code

Merge [`configs/ide/vscode.settings.json`](../configs/ide/vscode.settings.json) into VS Code `settings.json` for an ACP client that launches an agent server:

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
        "MINIG_ALLOW_WRITE": "true",
        "MINIG_DB_GRAPHQL_URL": "http://localhost:9500",
        "MINIG_DB_GRAPHQL_TOKEN_URL": "https://keycloak.example.com/realms/<realm>/protocol/openid-connect/token",
        "MINIG_DB_GRAPHQL_CLIENT_ID": "<service-account-client-id>",
        "MINIG_DB_GRAPHQL_CLIENT_SECRET": "<client-secret>",
        "MINIG_DB_GRAPHQL_SCOPE": "",
        "MINIG_DB_GRAPHQL_ALLOW_INSECURE_HTTP": "false",
        "MINIG_DB_GRAPHQL_TLS_INSECURE_SKIP_VERIFY": "",
        "MINIG_DB_GRAPHQL_TLS_CA_FILE": "",
        "MINIG_GITLAB_URL": "",
        "MINIG_GITLAB_TOKEN": "",
        "MINIG_GITLAB_PROJECTS": "",
        "MINIG_GRAFANA_URL": "",
        "MINIG_GRAFANA_TOKEN": "",
        "MINIG_MAX_AUTHOR_PASSES": "0",
        "MINIG_TLS_INSECURE_SKIP_VERIFY": "false",
        "MINIG_TLS_CA_FILE": ""
      }
    }
  }
}
```

## After setup: what the editor gets

- **Project folder.** minig starts from the folder the editor sends with `session/new`. A directory named in the prompt, or a nearby folder that holds a minig plan, takes over, and the chat shows `Working in <path>`.
- **Slash commands.** `/help`, `/tools`, `/status`, `/plan`, `/verify`, `/resume`, `/clear`, `/agentmd`, and `/compact` appear in the editor's command menu. `/agentmd` writes `AGENTS.md` through the editor, so you see it as a normal file write.
- **Sessions.** Tasks are recorded in the project's `.minig/history.json` with the chat's session id. `continue` resumes this chat's unfinished task (or the latest unfinished one in the project), and a follow-up starts from the earlier task's `COMPACT_CONTEXT`.
- **Writes.** `minig acp` turns writes on. Set `"MINIG_ALLOW_WRITE": "false"` in `env` for a read-only session; history and `/compact` are then off as well.
- **Updates.** After rebuilding or reinstalling `minig`, restart the agent server (or the editor). A running `minig acp` keeps using the old binary.
- **Debugging.** Add `"MINIG_DEBUG_WORKER": "1"` (worker replies) or `"2"` (replies and prompts), or `"MINIG_DEBUG_PLAN": "1"` (plans and step verdicts), to `env`. The output goes to the agent's stderr log in the editor.

## Python services

Start the headless service from any directory. It does not scan `.git` or the working tree.

```bash
export MINIG_API_KEY="change-me"          # optional service-to-service bearer token
export LLAMA_CPP_URL="http://127.0.0.1:8080"
export LLAMA_CPP_MODEL="local"
minig serve --host 0.0.0.0 --port 8080
```

A caller can still point a single request at a different llama.cpp server:

```bash
curl -s http://127.0.0.1:8080/v1/triage \
  -H "Authorization: Bearer change-me" \
  -H "Content-Type: application/json" \
  -H "X-LLM-Base-URL: http://10.0.0.8:8080" \
  -H "X-LLM-API-Key: llama-token" \
  -H "X-LLM-Model: qwen2.5-coder" \
  -d '{
    "service_name": "checkout",
    "anomaly_window": "5m",
    "logs": "ERROR pool exhausted",
    "alert_webhook_url": "https://hooks.example/alerts"
  }'
```

`examples/python_sre_client.py` shows the same flow with `POST /v1/agent/run` and `POST /v1/triage`, including `response_schema` so `structured_output` is ready for the caller's ticket or paging code.

`POST /v1/agent/stream` emits `text/event-stream` events named `plan`, `tool_start`, `tool_result`, `token`, `final`, and `error`.

`minig mcp` exposes the same built-in tools over MCP stdio (`initialize`, `tools/list`, `tools/call`) without starting an external MCP server.
