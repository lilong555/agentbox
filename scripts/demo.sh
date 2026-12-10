#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
make build
container=$(docker run -d --privileged --cgroupns=private \
  -e AGENTBOX_LAB_MODE=serve -e AGENTBOX_LAB_PLATFORM=ptrace \
  --mount "type=bind,src=$PWD,dst=/opt/agentbox" \
  agentbox-lab:local bash scripts/lab-entrypoint.sh)
trap 'docker stop -t 60 "$container" >/dev/null 2>&1 || true; docker rm "$container" >/dev/null 2>&1 || true' EXIT
for attempt in {1..600}; do
  if docker exec "$container" agentbox list >/dev/null 2>&1; then break; fi
  sleep .1
done
created=$(docker exec "$container" agentbox create --ttl 180)
printf '%s\n' "$created"
sandbox=$(python3 -c 'import json,sys; print(json.load(sys.stdin)["id"])' <<< "$created")
docker exec "$container" agentbox exec "$sandbox" -- /bin/sh -c 'id; uname -a; echo hello-agentbox'
docker exec "$container" agentbox exec "$sandbox" -- /usr/local/bin/python3 -c \
  'import urllib.request; print(urllib.request.urlopen("https://example.com/").read().decode())'
docker exec "$container" agentbox stats "$sandbox"
docker exec "$container" python3 examples/agent_tool.py
if [ -t 0 ]; then
  session_json=$(docker exec "$container" agentbox exec --pty --detach "$sandbox" -- /bin/sh)
  session=$(python3 -c 'import json,sys; print(json.load(sys.stdin)["id"])' <<< "$session_json")
  printf '交互终端：Ctrl+] 断开；exit 结束。\n'
  docker exec -it "$container" agentbox attach "$sandbox" "$session" || true
fi
docker exec "$container" agentbox stop "$sandbox"
