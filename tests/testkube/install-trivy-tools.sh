#!/usr/bin/env bash
set -euo pipefail

apt-get update
apt-get install -y --no-install-recommends gawk shellcheck
bash tests/testkube/install-jq.sh
GOBIN=/usr/local/bin go install github.com/mikefarah/yq/v4@v4.54.1

downloads=$(mktemp -d)
trap 'rm -rf "$downloads"' EXIT

# Match the scanner's required version and the published Linux release digest.
version=0.74.0
digest=2ae6fe3ee734b7fdf11335663e18c75ea12dccc76062f09f164a3b0f8be4371a
archive="$downloads/trivy.tar.gz"
curl -fsSL --retry 3 --connect-timeout 10 --max-time 120 \
  "https://github.com/aquasecurity/trivy/releases/download/v$version/trivy_${version}_Linux-64bit.tar.gz" \
  -o "$archive"
printf '%s  %s\n' "$digest" "$archive" | sha256sum --check
tar -xzf "$archive" -C "$downloads" trivy
install "$downloads/trivy" /usr/local/bin/trivy
trivy --version
