#!/usr/bin/env bash
# A disposable AgentBox deployment and an isolated PostgreSQL cluster over Unix sockets.
set -euo pipefail
cd "$(dirname "$0")/.."
source scripts/lab-container.sh
pg_bin=$(pg_config --bindir)
if [[ ! -x "$pg_bin/initdb" ]] || [[ $(id -u) == 0 ]]; then
    echo 'Run as a regular user with PostgreSQL server tools installed.' >&2
    exit 1
fi
make build
AGENTBOX_LAB_BACKEND=${AGENTBOX_LAB_BACKEND:-runsc}
agentbox_lab_args
lab=$(mktemp -d /tmp/agentbox-tasks.XXXXXXXX)
container=''
cleanup() {
    if [[ -n "$container" ]]; then
        docker stop -t 60 "$container" >/dev/null 2>&1 || true
        docker rm -v "$container" >/dev/null 2>&1 || true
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
container=$(docker run -d "${lab_args[@]}" \
    -e AGENTBOX_LAB_MODE=serve \
    -e 'AGENTBOX_TASK_DSN=host=/run/taskdb user=agentbox dbname=postgres sslmode=disable' \
    --tmpfs /opt/agentbox/artifacts \
    --mount "type=bind,src=$lab/dbsocket,dst=/run/taskdb,readonly" \
    --mount "type=bind,src=$lab/fixtures,dst=/task-data,readonly" \
    --mount "type=bind,src=$lab/gateway,dst=/run/taskbox" \
    agentbox-lab:local bash scripts/lab-entrypoint.sh)
bash scripts/wait-lab.sh "$container"
PYTHONDONTWRITEBYTECODE=1 python3 -u tests/task_flow.py "$lab" "$container" "$@"
