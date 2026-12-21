#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
make build
mkdir -p artifacts
source scripts/lab-container.sh
AGENTBOX_LAB_BACKEND=containerd
AGENTBOX_LAB_SNAPSHOTTER=overlayfs
agentbox_lab_args
out=$(mktemp -d "$PWD/artifacts/startup.XXXXXXXX")
echo "实验日志 $out"
docker run --rm "${lab_args[@]}" \
    --mount "type=bind,src=$out,dst=/opt/agentbox/artifacts" \
    -e AGENTBOX_LAB_MODE=startup -e "AGENTBOX_WAVES=${AGENTBOX_WAVES:-30}" \
    -e "AGENTBOX_BURST=${AGENTBOX_BURST:-4}" \
    -e "AGENTBOX_SOAK=${AGENTBOX_SOAK:-0}" \
    agentbox-lab:local bash scripts/lab-entrypoint.sh
install -m 644 "$out/startup.json" "artifacts/startup.json"
