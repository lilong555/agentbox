#!/usr/bin/env bash
# Shared arguments for a disposable, offline Docker lab. Call from the repository root.
agentbox_lab_args() {
    local repo path
    repo=$(pwd -P)
    lab_args=(
        --privileged --network none --cgroupns private --pull never
        -e PYTHONDONTWRITEBYTECODE=1
        -e "AGENTBOX_LAB_BACKEND=${AGENTBOX_LAB_BACKEND:-containerd}"
        -e "AGENTBOX_LAB_PLATFORM=${AGENTBOX_LAB_PLATFORM:-ptrace}"
        -e "AGENTBOX_LAB_SNAPSHOTTER=${AGENTBOX_LAB_SNAPSHOTTER:-native}"
        -e "AGENTBOX_LAB_CREATORS=${AGENTBOX_LAB_CREATORS:-4}"
    )
    for path in bin .cache/rootfs.tar scripts tests deploy examples; do
        if [[ ! -e "$repo/$path" ]]; then
            echo "缺少 $path，请先执行 make lab。" >&2
            return 1
        fi
        lab_args+=(--mount "type=bind,src=$repo/$path,dst=/opt/agentbox/$path,readonly")
    done
    # OverlayFS upperdirs require a suitable backing filesystem. Anonymous volumes
    # are reclaimed by docker run --rm or docker rm -v.
    if [[ ${AGENTBOX_LAB_BACKEND:-containerd} == containerd ]]; then
        lab_args+=(--mount "type=volume,dst=/var/lib/agentbox-containerd,volume-nocopy")
    fi
}
