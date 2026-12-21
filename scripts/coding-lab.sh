#!/usr/bin/env bash
# The trusted supervisor and model run on the host. The lab has no external network.
set -euo pipefail
cd "$(dirname "$0")/.."
source scripts/lab-container.sh
AGENTBOX_LAB_BACKEND=${AGENTBOX_LAB_BACKEND:-containerd}
AGENTBOX_LAB_SNAPSHOTTER=${AGENTBOX_LAB_SNAPSHOTTER:-overlayfs}
agentbox_lab_args
make build
mkdir -p artifacts
flask=false
for arg in "$@"; do
    if [[ "$arg" == --flask ]]; then flask=true; fi
done
if [[ -n "${AGENTBOX_PYTHON:-}" ]]; then
    python=("$AGENTBOX_PYTHON")
elif command -v uv >/dev/null; then
    python=(uv run --no-project --python '>=3.10' --with mcp==1.30.0)
    if $flask; then python+=(--with duckdb==1.5.6); fi
    python+=(python)
else
    if [[ ! -x .cache/coding-venv/bin/python ]]; then python3 -m venv .cache/coding-venv; fi
    python=(.cache/coding-venv/bin/python)
    "${python[@]}" -m pip install -q mcp==1.30.0
    if $flask; then "${python[@]}" -m pip install -q duckdb==1.5.6; fi
fi
if $flask; then
    "${python[@]}" tests/flask_cases.py download
    lab_args+=(-e AGENTBOX_FLASK=1 --mount "type=bind,src=$PWD/.cache/coding,dst=/wheels,readonly")
fi
tmp=$(mktemp -d /tmp/agentbox-code.XXXXXXXX)
container=''
cleanup() {
    if [[ -n "$container" ]]; then
        docker stop -t 60 "$container" >/dev/null 2>&1 || true
        docker rm -v "$container" >/dev/null 2>&1 || true
    fi
    rm -rf -- "$tmp"
}
trap cleanup EXIT
container=$(docker run -d "${lab_args[@]}" -e AGENTBOX_LAB_MODE=serve \
    --tmpfs /opt/agentbox/artifacts \
    --mount "type=bind,src=$tmp,dst=/tasks,readonly" \
    agentbox-lab:local bash scripts/lab-entrypoint.sh)
bash scripts/wait-lab.sh "$container"
PYTHONDONTWRITEBYTECODE=1 "${python[@]}" -u tests/coding_flow.py "$tmp" "$container" "$@"
