#!/usr/bin/env bash
set -euo pipefail

helm_version=v4.3.1
helm_checksum=0403a88ae20913d11b10a2467b50087721fea7581736da6b9d3992f5357fe54b
tools_dir=$(mktemp -d)
trap 'rm -rf -- "$tools_dir"' EXIT

curl -fsSL --retry 3 --connect-timeout 10 --max-time 120 \
  "https://get.helm.sh/helm-$helm_version-linux-amd64.tar.gz" -o "$tools_dir/helm.tar.gz"
printf '%s  %s\n' "$helm_checksum" "$tools_dir/helm.tar.gz" | sha256sum --check
tar -xzf "$tools_dir/helm.tar.gz" -C "$tools_dir" linux-amd64/helm
install "$tools_dir/linux-amd64/helm" /usr/local/bin/helm
helm version --short
