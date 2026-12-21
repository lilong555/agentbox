#!/usr/bin/env bash
# Optional argument: a separate checkout from which to build the daemon.
set -euo pipefail
cd "$(dirname "$0")/.."
source scripts/lab-container.sh
AGENTBOX_LAB_BACKEND=containerd
AGENTBOX_LAB_SNAPSHOTTER=overlayfs
agentbox_lab_args
mkdir -p artifacts
out=$(mktemp -d "$PWD/artifacts/rollback.XXXXXXXX")
trap 'rm -f -- "$out/agentbox"' EXIT
echo "实验日志 $out"
target=${1:-$PWD}
CGO_ENABLED=0 go build -C "$target" -mod=readonly -trimpath -o "$out/agentbox" ./cmd/agentbox
docker run --rm "${lab_args[@]}" \
    --mount "type=bind,src=$out/agentbox,dst=/test-agentbox,readonly" \
    --mount "type=bind,src=$out,dst=/opt/agentbox/artifacts" \
    -e AGENTBOX_LAB_MODE=rollback -e "AGENTBOX_TRIALS=${AGENTBOX_TRIALS:-3}" \
    agentbox-lab:local bash scripts/lab-entrypoint.sh
install -m 644 "$out/rollback.json" artifacts/rollback.json
