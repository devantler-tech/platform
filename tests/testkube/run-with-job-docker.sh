#!/usr/bin/env bash
# Own the Docker daemon for one native test step in a disposable Testkube pod.
set -euo pipefail

if (($# == 0)); then
  echo 'usage: run-with-job-docker.sh COMMAND [ARG...]' >&2
  exit 2
fi

if [[ "$PWD" != /data/repo || ! -d /data/artifacts ]]; then
  echo 'The job Docker daemon requires a Testkube checkout and artifact directory' >&2
  exit 2
fi

# Use the containerd image store for OCI fixtures and its copying snapshotter
# inside the nested container's filesystem.
daemon_options=(
  --host=unix:///var/run/docker.sock
  --feature containerd-snapshotter=true
  --storage-driver=native
  --userland-proxy-path=/usr/local/bin/docker-proxy
)
case "${TESTKUBE_DOCKER_NETWORK_MODE:-disabled}" in
  disabled) daemon_options+=(--iptables=false --bridge=none) ;;
  # The mail fixtures create their own internal Docker networks in this pod.
  internal-fixtures) ;;
  *)
    echo 'Unknown Testkube job Docker network mode' >&2
    exit 2
    ;;
esac

groupadd --force docker
useradd --create-home --groups docker platform-test
chown -R platform-test:platform-test /data/repo /data/artifacts
dockerd "${daemon_options[@]}" >/data/artifacts/docker.log 2>&1 &
daemon_pid=$!
trap 'kill "$daemon_pid" 2>/dev/null || true; wait "$daemon_pid" 2>/dev/null || true' EXIT

for ((attempt = 0; attempt < 30; attempt++)); do
  if runuser --user platform-test -- docker info >/dev/null 2>&1; then
    break
  fi
  kill -0 "$daemon_pid"
  sleep 1
done
runuser --user platform-test -- docker info --format '{{.ServerVersion}}' >&2
runuser --user platform-test -- env GOPATH=/home/platform-test/go "$@"
