#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
mkdir -p artifacts
docker run --rm --privileged --cgroupns=private \
  -e AGENTBOX_RUNSC_DEBUG=1 \
  -e "AGENTBOX_LAB_PLATFORM=${AGENTBOX_LAB_PLATFORM:-ptrace}" \
  --mount "type=bind,src=$PWD,dst=/opt/agentbox" \
  agentbox-lab:local bash scripts/lab-entrypoint.sh
