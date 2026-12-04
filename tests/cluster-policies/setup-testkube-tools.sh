#!/usr/bin/env bash
# Install the validated toolchain in the disposable Testkube policy container.
set -euo pipefail

apt-get update
apt-get install -y --no-install-recommends shellcheck
bash tests/testkube/install-jq.sh
GOBIN=/usr/local/bin go install github.com/mikefarah/yq/v4@v4.54.1
yq --version

downloads=$(mktemp -d)
trap 'rm -rf -- "$downloads"' EXIT

kubectl_version=v1.36.2
kubectl_sha256=1e9045ec32bea85da43de85f0065358529ea7c7a152eca78154fba5b58c27d82
curl -fsSL --retry 3 --connect-timeout 10 --max-time 120 \
  "https://dl.k8s.io/release/$kubectl_version/bin/linux/amd64/kubectl" -o "$downloads/kubectl"
printf '%s  %s\n' "$kubectl_sha256" "$downloads/kubectl" | sha256sum --check
install "$downloads/kubectl" /usr/local/bin/kubectl
kubectl version --client

GITHUB_OUTPUT="$downloads/kyverno-version" bash .github/scripts/kyverno-version.sh
release=$(sed -n 's/^release=//p' "$downloads/kyverno-version")
[[ "$release" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]]
archive="kyverno-cli_${release}_linux_x86_64.tar.gz"
release_url="https://github.com/kyverno/kyverno/releases/download/$release"
curl -fsSL --retry 3 --connect-timeout 10 --max-time 120 \
  "$release_url/checksums.txt" -o "$downloads/checksums.txt"
curl -fsSL --retry 3 --connect-timeout 10 --max-time 120 \
  "$release_url/$archive" -o "$downloads/$archive"
checksum=$(awk -v archive="$archive" '$2 == archive { print $1 }' "$downloads/checksums.txt")
[[ "$checksum" =~ ^[0-9a-f]{64}$ ]]
printf '%s  %s\n' "$checksum" "$downloads/$archive" | sha256sum --check
tar -xzf "$downloads/$archive" -C "$downloads" kyverno
install "$downloads/kyverno" /usr/local/bin/kyverno
kyverno version
