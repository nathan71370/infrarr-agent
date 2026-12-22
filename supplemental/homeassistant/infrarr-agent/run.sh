#!/bin/sh
# Turns the add-on's options into the agent's environment, then runs the agent.
set -eu

OPTIONS="${OPTIONS_FILE:-/data/options.json}"

KEY="$(jq -r '.key // ""' "$OPTIONS")"
if [ -z "$KEY" ]; then
  echo "The 'key' option is empty: paste the public key of the program that will query this agent." >&2
  exit 1
fi
export KEY

LISTEN="$(jq -r '.port // 45877' "$OPTIONS")"
export LISTEN

# The add-on's /data folder is kept across updates.
export DATA_DIR="${DATA_DIR:-/data}"

# The Supervisor mounts the Docker socket here.
if [ -z "${DOCKER_HOST:-}" ] && [ -S /run/docker.sock ] && [ ! -S /var/run/docker.sock ]; then
  export DOCKER_HOST=unix:///run/docker.sock
fi

# Home Assistant OS has no cron: without this the agent would list the crontab
# of its own image.
export SKIP_CRON=true

# Extra agent settings, one NAME=value per entry. KEY and LISTEN have their own
# options; names the schema would refuse are skipped here too.
count="$(jq -r '(.settings // []) | length' "$OPTIONS")"
i=0
while [ "$i" -lt "$count" ]; do
  name="$(jq -r ".settings[$i].name // \"\"" "$OPTIONS")"
  value="$(jq -r ".settings[$i].value // \"\"" "$OPTIONS")"
  i=$((i + 1))
  case "$name" in
    KEY | LISTEN | PORT | "" | [!A-Z]* | *[!A-Z0-9_]*)
      echo "Setting '$name' ignored." >&2
      continue
      ;;
  esac
  export "$name=$value"
done

exec /infrarr-agent
