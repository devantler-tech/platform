#!/usr/bin/env bash
set -euo pipefail

version=29.10.1
digest=061642059fa7f2ed9b2f04a327a951cff4249585cf04b2661c2a6539197c9962
tools="$(mktemp -d)"
trap 'rm -rf -- "$tools"' EXIT

# The native image fixtures use OCI layers that the Bookworm Docker package
# cannot unpack. Install Docker's checked Linux release in the disposable pod.
curl -fsSL --retry 3 --connect-timeout 10 --max-time 120 \
  "https://download.docker.com/linux/static/stable/x86_64/docker-${version}.tgz" \
  -o "$tools/docker.tgz"
printf '%s  %s\n' "$digest" "$tools/docker.tgz" | sha256sum --check
tar -xzf "$tools/docker.tgz" -C "$tools"
install -m 0755 "$tools"/docker/* /usr/local/bin/
dockerd --version

buildx_version=v0.39.1
buildx_digest=903090816da68f8bc1a2ff5346dd163a5adacfce4548d003c75df42cd47a9bf4
curl -fsSL --retry 3 --connect-timeout 10 --max-time 120 \
  "https://github.com/docker/buildx/releases/download/${buildx_version}/buildx-${buildx_version}.linux-amd64" \
  -o "$tools/docker-buildx"
printf '%s  %s\n' "$buildx_digest" "$tools/docker-buildx" | sha256sum --check
install -D -m 0755 "$tools/docker-buildx" /usr/local/libexec/docker/cli-plugins/docker-buildx
docker buildx version
