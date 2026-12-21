#!/usr/bin/env bash
# Run against any prepared checkout, including an older AgentBox build.
set -euo pipefail
script_dir=$(cd -- "$(dirname "$0")" && pwd -P)
cd -- "${1:-$script_dir/..}"
repo_dir=$(pwd -P)
for item in go.mod bin/ctr bin/containerd bin/ptp bin/host-local .cache/rootfs.tar scripts/lab-entrypoint.sh tests/integration.py; do
    if [[ ! -f "$item" ]]; then
        echo "缺少 $item，请确认仓库位置并在仓库执行 make lab。" >&2
        exit 1
    fi
done

docker image inspect agentbox-lab:local --format 'lab={{.Id}}'
git rev-parse HEAD
lab_build=$(mktemp -d)
trap 'rm -rf -- "$lab_build"' EXIT
CGO_ENABLED=0 go build -mod=readonly -trimpath -o "$lab_build/agentbox" ./cmd/agentbox
sha256sum "$lab_build/agentbox"
cp --reflink=auto bin/ctr bin/containerd bin/ptp bin/host-local "$lab_build/"

docker run --rm --pull=never --privileged --network none --cgroupns private -i \
    --tmpfs /opt/agentbox/artifacts \
    -e AGENTBOX_RUNSC_DEBUG=1 -e AGENTBOX_LAB_MODE=benchmark \
    -e AGENTBOX_LAB_BACKEND=containerd -e AGENTBOX_LAB_PLATFORM=ptrace \
    -e PYTHONDONTWRITEBYTECODE=1 \
    --mount "type=bind,src=$lab_build,dst=/opt/agentbox/bin,readonly" \
    --mount "type=bind,src=$repo_dir/.cache/rootfs.tar,dst=/opt/agentbox/.cache/rootfs.tar,readonly" \
    --mount "type=bind,src=$repo_dir/deploy,dst=/opt/agentbox/deploy,readonly" \
    --mount "type=bind,src=$script_dir/../tests,dst=/opt/agentbox/tests,readonly" \
    --mount "type=bind,src=$script_dir,dst=/opt/agentbox/scripts,readonly" \
    agentbox-lab:local bash scripts/lab-entrypoint.sh
