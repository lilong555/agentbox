#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
test "$(uname -m)" = x86_64 || { echo 'The bundled lab targets Linux x86_64.' >&2; exit 1; }
mkdir -p .cache bin artifacts
archive=.cache/gvisor.tar.zstd
expected=8550a08e09926743e0973073ee0b15d2af3fb32e749dbf4b892c7cd76bdd9d5f57c43faffb602bd8e663c5c4004505c1e11281790fbbbe3fa00b5f34e4604aaf
if [ ! -f "$archive" ]; then
  curl --fail --location --retry 3 --max-time 180 \
    https://storage.googleapis.com/gvisor/releases/release/20261130.0/x86_64/gvisor.tar.zstd \
    --output "$archive.tmp"
  mv "$archive.tmp" "$archive"
fi
printf '%s  %s\n' "$expected" "$archive" | sha512sum --check
GOBIN="$PWD/bin" go install github.com/containernetworking/plugins/plugins/main/ptp@v1.6.2 \
  github.com/containernetworking/plugins/plugins/ipam/host-local@v1.6.2
GOBIN="$PWD/bin" CGO_ENABLED=0 go install github.com/containerd/containerd/v2/cmd/containerd@v2.2.1 \
  github.com/containerd/containerd/v2/cmd/ctr@v2.2.1
image='python@sha256:e48f59cdba69a3cbd9ed2cf0f348d90d45a8d350d98134cf1070bc106ee9ed90'
if ! docker image inspect "$image" >/dev/null 2>&1; then docker pull "$image"; fi
if [ ! -s .cache/rootfs.tar ]; then
  container=$(docker create "$image")
  trap 'docker rm -f "$container" >/dev/null 2>&1 || true' EXIT
  docker export --output .cache/rootfs.tar.tmp "$container"
  docker rm "$container" >/dev/null
  trap - EXIT
  mv .cache/rootfs.tar.tmp .cache/rootfs.tar
fi
docker build --build-arg "BASE_IMAGE=$image" -t agentbox-lab:local -f deploy/lab.Dockerfile .
make build
