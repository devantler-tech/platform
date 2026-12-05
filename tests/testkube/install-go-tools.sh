#!/usr/bin/env bash
set -euo pipefail

scripts=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
destination=${1:-/usr/local/bin}
mkdir -p "$destination"
bash "$scripts/install-jq.sh" "$destination"

kubectl_version=v1.36.2
kubectl_checksum=1e9045ec32bea85da43de85f0065358529ea7c7a152eca78154fba5b58c27d82
helm_version=v4.3.1
helm_checksum=0403a88ae20913d11b10a2467b50087721fea7581736da6b9d3992f5357fe54b
yq_version=v4.54.1
yq_checksum=8e34fc298390875de416e6a4afcb8cabeceb25d9aa8506c1a2f9353cf702ea5f
scratch=$(mktemp -d)
trap 'rm -rf -- "$scratch"' EXIT

curl -fsSL --retry 3 --connect-timeout 10 --max-time 120 \
  "https://dl.k8s.io/release/$kubectl_version/bin/linux/amd64/kubectl" -o "$scratch/kubectl"
printf '%s  %s\n' "$kubectl_checksum" "$scratch/kubectl" | sha256sum --check
install "$scratch/kubectl" "$destination/kubectl"
"$destination/kubectl" version --client

curl -fsSL --retry 3 --connect-timeout 10 --max-time 120 \
  "https://get.helm.sh/helm-$helm_version-linux-amd64.tar.gz" -o "$scratch/helm.tar.gz"
printf '%s  %s\n' "$helm_checksum" "$scratch/helm.tar.gz" | sha256sum --check
tar -xzf "$scratch/helm.tar.gz" -C "$scratch" linux-amd64/helm
install "$scratch/linux-amd64/helm" "$destination/helm"
"$destination/helm" version --short

curl -fsSL --retry 3 --connect-timeout 10 --max-time 120 \
  "https://github.com/mikefarah/yq/releases/download/$yq_version/yq_linux_amd64" -o "$scratch/yq"
printf '%s  %s\n' "$yq_checksum" "$scratch/yq" | sha256sum --check
install "$scratch/yq" "$destination/yq"
"$destination/yq" --version
