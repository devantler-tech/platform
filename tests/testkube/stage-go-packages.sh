#!/usr/bin/env bash
set -euo pipefail

test "$KUBE_CONTEXT" = kind-platform-testkube
node=platform-testkube-control-plane
node_packages=/var/local/platform-testkube/go-packages
runner_scripts=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
image=docker.io/library/golang:1.26.11-bookworm@sha256:66c04b389c4b0a2e0f0d51f3a37de0109650887a321b2a3b8cd9f573d7490a01
grep -Fxq "    image: $image" tests/testkube/workflows/go-regressions.yaml
docker exec "$node" mkdir -p "$node_packages"

# Resolve and verify packages in the monitored runner network. The package
# resolver uses the same Debian image as the TestWorkflow.
docker run --rm --network host \
  --mount "type=bind,source=$runner_scripts,target=/runner-scripts,readonly" "$image" \
  bash -euo pipefail -c '
    rm -f /etc/apt/apt.conf.d/docker-clean
    apt-get -o Acquire::Retries=3 -o APT::Update::Error-Mode=any update >&2
    apt-get -o Acquire::Retries=3 install --download-only -y --no-install-recommends \
      age docker.io gawk shellcheck zip >&2
    shopt -s nullglob
    archives=(/var/cache/apt/archives/*.deb)
    lists=(/var/lib/apt/lists/*_InRelease /var/lib/apt/lists/*_Packages*)
    ((${#archives[@]} > 0 && ${#lists[@]} > 0))
    bundle=$(mktemp -d)
    mkdir "$bundle/archives" "$bundle/lists"
    cp -- "${archives[@]}" "$bundle/archives/"
    cp -- "${lists[@]}" "$bundle/lists/"
    bash /runner-scripts/install-go-tools.sh "$bundle/bin" >&2
    cd "$bundle"
    sha256sum archives/* lists/* bin/* > SHA256SUMS
    tar -cf - SHA256SUMS archives lists bin
  ' | docker cp - "$node:$node_packages/"
docker exec "$node" ls "$node_packages/archives"
