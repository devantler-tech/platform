#!/usr/bin/env bash
set -euo pipefail

base="$1"
controller_dir=$(mktemp -d)
trap 'rm -rf -- "$controller_dir"' EXIT

shellcheck -x scripts/build-controller-helm.sh scripts/guard-controller-helm-profile.sh \
  scripts/prepare-helm-render-input-capture.sh scripts/flux-render.lib.sh \
  scripts/guard-helm-post-renderers.sh scripts/tests/test-guard-helm-post-renderers.sh
export CONTROLLER_HELM="$controller_dir/helm"
bash scripts/build-controller-helm.sh "$CONTROLLER_HELM"
bash scripts/tests/test-guard-helm-post-renderers.sh

kube_version="$(yq -er '.spec.cluster.kubernetesVersion | select(tag == "!!str" and . != "")' ksail.prod.yaml)"
base_kube_version="$(git show "${base}:ksail.prod.yaml" | yq -er '.spec.cluster.kubernetesVersion | select(tag == "!!str" and . != "")')"
bash scripts/guard-helm-post-renderers.sh --flux-version 2.9.6 --release whoami/whoami \
  --kube-version "$kube_version" k8s
bash scripts/guard-helm-post-renderers.sh --flux-version 2.9.6 --base "$base" \
  --base-kube-version "$base_kube_version" --kube-version "$kube_version" k8s

echo 'PASS: Helm post-renderer fixtures, Whoami chart, and changed releases verified'
