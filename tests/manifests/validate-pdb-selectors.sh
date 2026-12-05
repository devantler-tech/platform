#!/usr/bin/env bash
set -euo pipefail

base=$1
[[ "$base" =~ ^[a-f0-9]{40}$ ]]
git cat-file -e "${base}^{commit}"
temp_dir=$(mktemp -d)
trap 'rm -rf "$temp_dir"' EXIT

shellcheck -x scripts/flux-render.lib.sh scripts/prepare-helm-render-input-capture.sh \
  scripts/guard-pdb-selector-match.sh scripts/tests/test-guard-pdb-selector-match.sh
CONTROLLER_HELM="$temp_dir/controller-helm"
export CONTROLLER_HELM
bash scripts/build-controller-helm.sh "$CONTROLLER_HELM"
bash scripts/tests/test-guard-pdb-selector-match.sh

kube_version=$(yq -er '.spec.cluster.kubernetesVersion | select(tag == "!!str" and . != "")' ksail.prod.yaml)
base_kube_version=$(git show "${base}:ksail.prod.yaml" |
  yq -er '.spec.cluster.kubernetesVersion | select(tag == "!!str" and . != "")')
bash scripts/guard-pdb-selector-match.sh --base "$base" --base-kube-version "$base_kube_version" \
  --kube-version "$kube_version" k8s
echo 'PASS: PodDisruptionBudget selectors verified against the recorded base'
