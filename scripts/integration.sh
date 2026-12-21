#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
mkdir -p artifacts
# shellcheck source=scripts/lab-container.sh
source scripts/lab-container.sh
agentbox_lab_args
run_dir=$(mktemp -d "$PWD/artifacts/lab.XXXXXXXX")
echo "验收日志 $run_dir"
docker run --rm "${lab_args[@]}" \
  -e AGENTBOX_RUNSC_DEBUG=1 \
  --mount "type=bind,src=$run_dir,dst=/opt/agentbox/artifacts" \
  agentbox-lab:local bash scripts/lab-entrypoint.sh
for report in "$run_dir"/integration*.json; do
    install -m 644 "$report" "artifacts/${report##*/}"
done
