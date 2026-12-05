#!/usr/bin/env bash
# Use a recent jq in the Testkube Go suites for the same JSON checks as Actions.
set -euo pipefail

version=1.8.2
digest=b1c22172dd303f3be49e935aa56aa48a8b7a46e0bc838b4997d3bb451495870f
destination=${1:-/usr/local/bin}
download=$(mktemp)
trap 'rm -f -- "$download"' EXIT

curl -fsSL --retry 3 --connect-timeout 10 --max-time 120 \
  "https://github.com/jqlang/jq/releases/download/jq-$version/jq-linux-amd64" -o "$download"
printf '%s  %s\n' "$digest" "$download" | sha256sum --check
install "$download" "$destination/jq"
"$destination/jq" --version
