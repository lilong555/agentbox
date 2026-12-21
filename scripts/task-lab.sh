#!/usr/bin/env bash
# A disposable AgentBox deployment and an isolated PostgreSQL cluster over Unix sockets.
set -euo pipefail
cd "$(dirname "$0")/.."
repo=$(pwd -P)
pg_bin=$(pg_config --bindir)
if [[ ! -x "$pg_bin/initdb" ]] || [[ $(id -u) == 0 ]]; then
    echo 'Run as a regular user with PostgreSQL server tools installed.' >&2
    exit 1
fi
make build
lab=$(mktemp -d /tmp/agentbox-tasks.XXXXXXXX)
container=''
cleanup() {
    if [[ -n "$container" ]]; then
        docker stop -t 60 "$container" >/dev/null 2>&1 || true
        docker rm "$container" >/dev/null 2>&1 || true
    fi
    if [[ -e "$lab/db/postmaster.pid" ]]; then
        "$pg_bin/pg_ctl" -D "$lab/db" -m fast -w stop >/dev/null
    fi
    rm -rf -- "$lab"
}
trap cleanup EXIT
mkdir "$lab/dbsocket" "$lab/gateway" "$lab/fixtures"
"$pg_bin/initdb" -D "$lab/db" -U agentbox -A trust --no-locale -E UTF8 >/dev/null
"$pg_bin/pg_ctl" -D "$lab/db" -l "$lab/pg.log" -o "-h '' -k $lab/dbsocket" -w start >/dev/null
container=$(docker run -d --privileged --cgroupns private --network none --pull never \
    -e AGENTBOX_LAB_MODE=serve -e AGENTBOX_LAB_PLATFORM=ptrace \
    -e "AGENTBOX_LAB_BACKEND=${AGENTBOX_LAB_BACKEND:-runsc}" \
    -e 'AGENTBOX_TASK_DSN=host=/run/taskdb user=agentbox dbname=postgres sslmode=disable' \
    -e PYTHONDONTWRITEBYTECODE=1 --tmpfs /opt/agentbox/artifacts \
    --mount "type=bind,src=$repo/bin,dst=/opt/agentbox/bin,readonly" \
    --mount "type=bind,src=$repo/.cache/rootfs.tar,dst=/opt/agentbox/.cache/rootfs.tar,readonly" \
    --mount "type=bind,src=$repo/scripts,dst=/opt/agentbox/scripts,readonly" \
    --mount "type=bind,src=$repo/tests,dst=/opt/agentbox/tests,readonly" \
    --mount "type=bind,src=$repo/deploy,dst=/opt/agentbox/deploy,readonly" \
    --mount "type=bind,src=$lab/dbsocket,dst=/run/taskdb,readonly" \
    --mount "type=bind,src=$lab/fixtures,dst=/task-data,readonly" \
    --mount "type=bind,src=$lab/gateway,dst=/run/taskbox" \
    agentbox-lab:local bash scripts/lab-entrypoint.sh)
bash scripts/wait-lab.sh "$container"
PYTHONDONTWRITEBYTECODE=1 python3 -u tests/task_flow.py "$lab" "$container" "$@"
