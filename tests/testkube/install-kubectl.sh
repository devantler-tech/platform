#!/usr/bin/env bash
set -euo pipefail

# Use the binary verified by Platform's production authorization gate.
kubectl_version=v1.36.2
kubectl_checksum=1e9045ec32bea85da43de85f0065358529ea7c7a152eca78154fba5b58c27d82
tools_dir=$(mktemp -d)
trap 'rm -rf -- "$tools_dir"' EXIT

curl -fsSL --retry 3 --connect-timeout 10 --max-time 120 \
  "https://dl.k8s.io/release/$kubectl_version/bin/linux/amd64/kubectl" -o "$tools_dir/kubectl"
printf '%s  %s\n' "$kubectl_checksum" "$tools_dir/kubectl" | sha256sum --check
install "$tools_dir/kubectl" /usr/local/bin/kubectl
