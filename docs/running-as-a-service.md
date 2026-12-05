# Running minig as a service

Three ways to keep `minig serve` running, from simplest to most isolated:

| Way | Good for | Files |
|---|---|---|
| [1. Bash, in the background](#1-bash-in-the-background) | Trying it out, a laptop | `deploy/minigctl`, `deploy/minig-serve.sh` |
| [2. systemd user service](#2-systemd-user-service) | Your own machine, every day: starts at login or boot, restarts on failure | `deploy/minig.service` |
| [3. Docker](#3-docker) | A fixed toolset, a separate machine, or keeping the agent's commands out of your own account | `Dockerfile`, `compose.yaml` |

All three read the same settings file, so you can switch between them.

---

## 0. Settings and binary

```bash
cd /home/bushu/Documents/Enviroment/mcp-pg/minig-v0
go install ./cmd/minig                       # ~/go/bin/minig

mkdir -p ~/.config/minig
cp deploy/minig.env.example ~/.config/minig/minig.env
chmod 600 ~/.config/minig/minig.env
$EDITOR ~/.config/minig/minig.env
```

The file is one `NAME=value` per line, with **no quotes, no `export` and no comment after a value**. systemd and `docker --env-file` read values literally, and `minig-serve.sh` reads them the same way, so a secret with `$` or `#` in it stays intact.

The settings you will most likely change:

| Setting | Value |
|---|---|
| `MINIG_WORKSPACE` | The folder that holds your projects, such as `/home/bushu/Documents/Enviroment/agent-pg`. Requests can pick any folder inside it. |
| `MINIG_API_KEY` | `openssl rand -hex 32`. Every caller but `/v1/health` must send it. |
| `MINIG_AUTH_ENABLED` | Empty: authorization on when a key or Keycloak is set. `false`: off, nothing checked. `true`: refuse to start without a key or Keycloak. |
| `MINIG_SERVER_PORT` | `8090`. Not 8080 (llama.cpp) and not 7500 (v2-pg2). |
| `MINIG_DB_GRAPHQL_*` | The database service, and its Keycloak client if it has one. |

## The log

Wherever it runs, `minig serve` writes to stderr: the startup line, errors, and **one line per request**:

```
2026-12-05T13:06:25+03:00 POST /v1/agent/stream 200 41s from=127.0.0.1 session=web-1 run=run-ab12… result=ok
2026-12-05T13:06:25+03:00 GET /v1/tools 401 0s from=127.0.0.1
```

- `result` is set for agent runs: `ok`, `error`, or `canceled` (the caller went away, or a newer turn in the same session replaced it). A stream always answers `200` first, so `result` is what tells a failed run from a finished one.
- Successful `/v1/health` calls are left out, because health probes call it often.
- The line holds no prompt, answer, query string, header or key.
- `MINIG_ACCESS_LOG=false` turns these lines off. `MINIG_DEBUG_PLAN=1` (plans and step verdicts) and `MINIG_DEBUG_WORKER=1` (model replies; `2` adds prompts) add much more detail.

| Run with | Read the log |
|---|---|
| `deploy/minigctl` | `deploy/minigctl logs`, or `~/.local/state/minig/serve.log` |
| `deploy/minig-serve.sh` | the terminal (add `2>&1 \| tee -a ~/.local/state/minig/serve.log` to keep a copy) |
| systemd | `journalctl --user -u minig -f` |
| Docker | `docker logs -f minig` |

All other settings are described in the [agent guide](./agent-guide.md). Empty values mean "not set".

---

## 1. Bash, in the background

`deploy/minigctl` starts `minig serve` with `nohup`, keeps its process id, and writes its output to a log file:

```bash
deploy/minigctl start      # minig started (pid 12345); log: ~/.local/state/minig/serve.log
deploy/minigctl status     # running, plus the /v1/health answer
deploy/minigctl logs       # follow the log (Ctrl-C to stop following)
deploy/minigctl restart    # after go install, or after changing the settings
deploy/minigctl stop
```

- A settings file in another place: `deploy/minigctl start /path/to/minig.env`, or set `MINIG_ENV_FILE`.
- A binary that is not `minig` on the `PATH` or `~/go/bin/minig`: set `MINIG_BIN=/path/to/minig`.
- It stops only the process it started (the id in `~/.local/state/minig/serve.pid`, checked to be `minig`), never other programs.
- It does not start again after a reboot, and it does not restart minig if it crashes. Use systemd for that.

To run in the foreground instead, for example in a `tmux` window: `deploy/minig-serve.sh`. Ctrl-C stops it.

Both scripts refuse to start when `MINIG_SERVER_HOST` lets other machines in (for example `0.0.0.0`) and neither `MINIG_API_KEY` nor Keycloak is set.

---

## 2. systemd user service

A user service runs as you, so it can read and build the projects in your home folder, and it needs no root to install.

```bash
mkdir -p ~/.config/systemd/user
cp deploy/minig.service ~/.config/systemd/user/
systemctl --user daemon-reload
systemctl --user enable --now minig
```

Day to day:

```bash
systemctl --user status minig
journalctl --user -u minig -f              # the log
systemctl --user restart minig             # after go install or a settings change
systemctl --user disable --now minig       # stop it and stop starting it
```

**Keep it running after you log out, and start it at boot:** by default, user services stop when your last session ends.

```bash
sudo loginctl enable-linger "$USER"
```

**What the unit does:** it reads `~/.config/minig/minig.env` and runs `~/go/bin/minig serve`. It restarts minig 5 seconds after a crash, blocks privilege escalation (`NoNewPrivileges`), and limits minig with the commands it runs to 2 GB of memory and 512 processes. Change `ExecStart` if your binary is elsewhere, and the limits if your builds need more.

**Updating minig:** `go install ./cmd/minig && systemctl --user restart minig`.

**For a machine shared by several people,** run it as a system service under its own user instead. See [client-integration.md §11](./client-integration.md#systemd). That user then needs access to the projects folder.

---

## 3. Docker

### 3.1 The image

The [`Dockerfile`](../Dockerfile) builds a static `minig` in a Go image, then copies it into Debian slim. The runtime image also has the tools the agent uses while it builds projects: `git`, `python3` with `venv` and `pip`, and `curl`. Two optional build arguments add more:

| Build argument | Adds | Needed for |
|---|---|---|
| `WITH_NODE=true` | Node.js and npm | JavaScript and TypeScript projects |
| `WITH_BROWSER=true` | Chromium (started with `--no-sandbox`, as containers require) | `browser_check` and UI builds |

minig runs as a user with **your** user and group ids (`UID`, `GID`), so files the agent writes into your projects belong to you. `tini` runs as process 1, so Ctrl-C and `docker stop` reach minig, and the processes the agent starts are cleaned up.

```bash
docker build -t minig:local --build-arg UID=$(id -u) --build-arg GID=$(id -g) .
# with Node and Chromium:
docker build -t minig:local --build-arg UID=$(id -u) --build-arg GID=$(id -g) \
  --build-arg WITH_NODE=true --build-arg WITH_BROWSER=true .
```

### 3.2 Run it with `docker run`

llama.cpp (`127.0.0.1:8080`) and db-introspect (`127.0.0.1:9500`) run on your machine and listen only on `127.0.0.1`. A container on Docker's normal network cannot reach those addresses, so use **host networking** (Linux). The container then shares the host's addresses: it reaches both services as before, and minig listens on the host's `127.0.0.1:8090`.

```bash
PROJECTS=/home/bushu/Documents/Enviroment/agent-pg

docker run -d --name minig \
  --network host \
  --env-file ~/.config/minig/minig.env \
  -e MINIG_WORKSPACE="$PROJECTS" \
  -v "$PROJECTS:$PROJECTS" \
  --restart unless-stopped \
  --memory 2g --pids-limit 512 \
  --security-opt no-new-privileges:true \
  minig:local
```

- **The projects folder is mounted at the same path** as on the host, so paths in prompts and in saved plans (`.minig/`) mean the same thing inside and outside the container, and Zed and the container can continue each other's plans.
- **Only the mounted folder is visible** to the agent. That is the main reason to use Docker: commands the agent runs while it builds cannot touch the rest of your home folder.
- **A private CA:** mount it and point the setting at it: `-v /etc/ssl/private-ca.pem:/etc/minig/ca.pem:ro -e MINIG_TLS_CA_FILE=/etc/minig/ca.pem`.

```bash
docker logs -f minig
curl -s http://127.0.0.1:8090/v1/health
docker restart minig        # after a settings change
docker rm -f minig          # remove it
```

**Updating:** rebuild the image, then `docker rm -f minig` and run it again.

### 3.3 Run it with Docker Compose

[`compose.yaml`](../compose.yaml) is the same setup:

```bash
cp deploy/minig.env.example minig.env          # in the repo folder; fill it in
export MINIG_PROJECTS=/home/bushu/Documents/Enviroment/agent-pg
docker compose up -d --build
docker compose logs -f minig
docker compose down
```

For Node and Chromium: `MINIG_WITH_NODE=true MINIG_WITH_BROWSER=true docker compose up -d --build`. With user ids other than 1000: `MINIG_UID=$(id -u) MINIG_GID=$(id -g) docker compose up -d --build`.

Add `minig.env` to `.gitignore`. `.dockerignore` already keeps every `.env` file out of the image.

### 3.4 Without host networking

On macOS or Windows, or when you do not want host networking, use Docker's normal network. Then:

1. llama.cpp and db-introspect must listen on an address the container can reach (`--host 0.0.0.0`, protected by a firewall), not only `127.0.0.1`.
2. minig must listen on `0.0.0.0` inside the container, so it needs a key.
3. A llama.cpp URL that is not `127.0.0.1` needs `MINIG_ALLOW_REMOTE_LLM=true`.

```bash
docker run -d --name minig \
  --add-host host.docker.internal:host-gateway \
  -p 127.0.0.1:8090:8090 \
  --env-file ~/.config/minig/minig.env \
  -e MINIG_SERVER_HOST=0.0.0.0 \
  -e MINIG_API_KEY="$(openssl rand -hex 32)" \
  -e LLAMA_CPP_URL=http://host.docker.internal:8080 \
  -e MINIG_ALLOW_REMOTE_LLM=true \
  -e MINIG_DB_GRAPHQL_URL=http://host.docker.internal:9500 \
  -e MINIG_WORKSPACE=/home/bushu/Documents/Enviroment/agent-pg \
  -v /home/bushu/Documents/Enviroment/agent-pg:/home/bushu/Documents/Enviroment/agent-pg \
  minig:local
```

`-p 127.0.0.1:8090:8090` still publishes the port only on the host's loopback address. Keep the generated key: callers need it.

### 3.5 The health check

The image checks `GET /v1/health` every 30 seconds and counts **any** HTTP answer as healthy. minig answers `503` there while llama.cpp is loading or busy with another request, and that is not a reason to restart minig. `docker ps` shows `unhealthy` only when minig itself stops answering.

---

## 4. Checking it works

```bash
curl -s http://127.0.0.1:8090/v1/health
# {"model":"local","status":"healthy",...}       "unhealthy" = llama.cpp is down, loading or busy

curl -s -o /dev/null -w '%{http_code}\n' http://127.0.0.1:8090/v1/tools
# 401: the key is required

curl -sN http://127.0.0.1:8090/v1/agent/stream \
  -H "Authorization: Bearer <MINIG_API_KEY>" -H 'Content-Type: application/json' \
  -d '{"prompt":"What is this project about?","workspace":"pg-v1","session_id":"svc-check-1"}'
```

To use it from a web app, see [nextjs-frontend.md](./nextjs-frontend.md).

## 5. Troubleshooting

| What you see | Cause and fix |
|---|---|
| `no settings file at …` | Copy `deploy/minig.env.example` to `~/.config/minig/minig.env`. |
| `minig not found` | `go install ./cmd/minig`, or set `MINIG_BIN`. For systemd, fix `ExecStart`. |
| `is reachable from other machines; set MINIG_API_KEY or Keycloak first` | Set a key, or keep `MINIG_SERVER_HOST=127.0.0.1`. |
| `listen on 127.0.0.1:8090: address already in use` | Another minig is running (`deploy/minigctl status`, `systemctl --user status minig`, `docker ps`), or pick another port. |
| systemd: `Failed to load environment files` | The path in `EnvironmentFile` is wrong, or the file is not readable. |
| The service stops when you log out | `sudo loginctl enable-linger "$USER"`. |
| Docker: health says llama.cpp is unreachable | Without `--network host`, `127.0.0.1` is the container itself; see section 3.4. |
| Docker: files in the projects are owned by another user | Build with `--build-arg UID=$(id -u) --build-arg GID=$(id -g)`. |
| Docker: `python3 -m venv` or `npm` is missing in a build | Rebuild with `WITH_NODE=true`; for other runtimes, add them to the `apt-get install` line of the Dockerfile. |
| A setting has no effect | Values are literal: remove quotes and comments after values in `minig.env`. |
