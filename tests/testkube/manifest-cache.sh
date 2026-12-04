#!/usr/bin/env bash
set -euo pipefail

node=platform-testkube-control-plane
node_directory=/var/local/platform-testkube
cache=${2:-"$HOME/.cache/ksail/kubeconform"}

# Only the disposable Kind control plane receives these files. The workflow
# mounts the reviewed binary read-only and writes only the schema cache.
case "${1:-}" in
  stage)
    test "$KUBE_CONTEXT" = kind-platform-testkube
    mkdir -p "$cache"
    docker exec "$node" mkdir -p "$node_directory/kubeconform"
    docker cp "$(command -v ksail)" "$node:$node_directory/ksail"
    docker cp "$cache/." "$node:$node_directory/kubeconform/"
    ;;
  collect)
    test "$KUBE_CONTEXT" = kind-platform-testkube
    docker cp "$node:$node_directory/kubeconform/." "$cache/"
    ;;
  *)
    echo 'Usage: manifest-cache.sh stage|collect [cache-directory]' >&2
    exit 2
    ;;
esac
