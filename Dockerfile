# syntax=docker/dockerfile:1
#
# minig serve in a container. Build:
#   docker build -t minig:local --build-arg UID=$(id -u) --build-arg GID=$(id -g) .
# Optional tools for the projects the agent builds:
#   --build-arg WITH_NODE=true      Node.js and npm (JavaScript projects)
#   --build-arg WITH_BROWSER=true   Chromium (browser_check, UI builds)
# Run: see docs/running-as-a-service.md, or compose.yaml.

ARG GO_VERSION=1.27.4

FROM golang:${GO_VERSION}-bookworm AS build
WORKDIR /src
COPY go.mod ./
RUN go mod download
COPY *.go ./
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/minig ./cmd/minig

FROM debian:bookworm-slim
ARG WITH_NODE=false
ARG WITH_BROWSER=false
# The agent runs these while it builds and checks projects.
RUN set -eux; \
    apt-get update; \
    apt-get install -y --no-install-recommends ca-certificates curl git tini \
        python3 python3-venv python3-pip; \
    if [ "$WITH_NODE" = "true" ]; then apt-get install -y --no-install-recommends nodejs npm; fi; \
    if [ "$WITH_BROWSER" = "true" ]; then \
        apt-get install -y --no-install-recommends chromium fonts-liberation; \
        # Chrome's sandbox needs privileges a container does not have.
        printf '#!/bin/sh\nexec /usr/bin/chromium --no-sandbox "$@"\n' > /usr/local/bin/chromium; \
        chmod 755 /usr/local/bin/chromium; \
    fi; \
    rm -rf /var/lib/apt/lists/*

# The same ids as your user, so files the agent writes into mounted
# projects belong to you.
ARG UID=1000
ARG GID=1000
RUN groupadd -g "$GID" minig && useradd -m -u "$UID" -g "$GID" -s /bin/bash minig

COPY --from=build /out/minig /usr/local/bin/minig

# Defaults for host networking (docker run --network host): the model and
# the database service are reached at the host's own addresses.
ENV LLAMA_CPP_URL=http://127.0.0.1:8080 \
    MINIG_DB_GRAPHQL_URL=http://127.0.0.1:9500 \
    MINIG_SERVER_HOST=127.0.0.1 \
    MINIG_SERVER_PORT=8090 \
    MINIG_WORKSPACE=/workspace \
    MINIG_WORKSPACE_MODE=local \
    MINIG_ALLOW_WRITE=true

USER minig
WORKDIR /workspace
EXPOSE 8090

# Any HTTP answer means minig is up; /v1/health returns 503 while the model
# is busy or loading, which is not a reason to restart minig.
HEALTHCHECK --interval=30s --timeout=10s --start-period=15s --retries=3 \
    CMD curl -s -o /dev/null --max-time 8 "http://127.0.0.1:${MINIG_SERVER_PORT}/v1/health" || exit 1

ENTRYPOINT ["/usr/bin/tini", "--", "/usr/local/bin/minig"]
CMD ["serve"]
