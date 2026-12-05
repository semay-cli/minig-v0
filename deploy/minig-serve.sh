#!/usr/bin/env bash
# minig-serve.sh: run `minig serve` in the foreground with settings from an
# env file. Used by deploy/minigctl; systemd and Docker read the same file.
#
#   deploy/minig-serve.sh [env-file]     (default ~/.config/minig/minig.env)
set -euo pipefail

env_file="${1:-${MINIG_ENV_FILE:-$HOME/.config/minig/minig.env}}"
if [[ ! -r "$env_file" ]]; then
  echo "minig-serve: no settings file at $env_file; copy deploy/minig.env.example there" >&2
  exit 1
fi

# Read NAME=value lines literally, the way systemd and docker --env-file do:
# nothing in a value is expanded or run.
while IFS= read -r line || [[ -n "$line" ]]; do
  line="${line%$'\r'}"
  [[ -z "${line//[[:space:]]/}" || "$line" =~ ^[[:space:]]*# ]] && continue
  if [[ ! "$line" =~ ^([A-Za-z_][A-Za-z0-9_]*)=(.*)$ ]]; then
    echo "minig-serve: ignoring a line in $env_file that is not NAME=value" >&2
    continue
  fi
  export "${BASH_REMATCH[1]}=${BASH_REMATCH[2]}"
done < "$env_file"

bin="${MINIG_BIN:-$(command -v minig || true)}"
[[ -z "$bin" && -x "$HOME/go/bin/minig" ]] && bin="$HOME/go/bin/minig"
if [[ -z "$bin" || ! -x "$bin" ]]; then
  echo "minig-serve: minig not found; run 'go install ./cmd/minig' or set MINIG_BIN" >&2
  exit 1
fi

# A server other machines can reach must require a key or a token.
host="${MINIG_SERVER_HOST:-0.0.0.0}"
auth="$(printf '%s' "${MINIG_AUTH_ENABLED:-}" | tr '[:upper:]' '[:lower:]')"
if [[ "$host" != "127.0.0.1" && "$host" != "localhost" && "$host" != "::1" ]]; then
  if [[ "$auth" == "false" || "$auth" == "0" || "$auth" == "f" ]]; then
    echo "minig-serve: MINIG_AUTH_ENABLED=false with MINIG_SERVER_HOST=$host lets anyone on the network run the agent; use 127.0.0.1, or run 'minig serve' directly behind a gateway that checks callers" >&2
    exit 1
  fi
  if [[ -z "${MINIG_API_KEY:-}" && -z "${KEYCLOAK_CERTIFICATE_URL:-}" ]]; then
    echo "minig-serve: MINIG_SERVER_HOST=$host is reachable from other machines; set MINIG_API_KEY or Keycloak first" >&2
    exit 1
  fi
fi

exec "$bin" serve
