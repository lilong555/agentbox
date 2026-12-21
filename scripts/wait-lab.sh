#!/usr/bin/env bash
# docker exec would add a process to the cgroup while it is being delegated.
set -euo pipefail
container=$1
for _ in {1..300}; do
    if docker logs --tail 10 "$container" 2>&1 | grep -q 'agentbox ready'; then
        docker exec "$container" agentbox list >/dev/null
        exit 0
    fi
    if [[ $(docker inspect --format '{{.State.Running}}' "$container") != true ]]; then break; fi
    sleep .2
done
docker logs --tail 20 "$container" >&2
exit 1
