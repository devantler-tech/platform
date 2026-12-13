#!/usr/bin/env bash
# Validate every Flux overlay and enforce the cluster's Audit policy in CI.
set -euo pipefail

cd "$(dirname "${BASH_SOURCE[0]}")/.."

configs=(ksail.yaml ksail.prod.yaml)
configured=()
for config in "${configs[@]}"; do
  yq -e '.spec.workload.sourceDirectory == "k8s"' "$config" >/dev/null
  overlay=$(yq -er '.spec.workload.kustomizationFile' "$config")
  configured+=("$overlay")
done

discovered=()
for manifest in k8s/clusters/*/{kustomization.yaml,kustomization.yml,Kustomization}; do
  [[ -f $manifest ]] || continue
  overlay=${manifest%/*}
  overlay=${overlay#k8s/}
  [[ $overlay != clusters/base ]] || continue
  discovered+=("$overlay")
done
if [[ ${#discovered[@]} -eq 0 ]] ||
  [[ $(printf '%s\n' "${configured[@]}" | LC_ALL=C sort) != $(printf '%s\n' "${discovered[@]}" | LC_ALL=C sort -u) ]]; then
  printf 'KSail configurations must cover every Flux overlay once.\nConfigured:\n' >&2
  printf '  %s\n' "${configured[@]}" >&2
  printf 'Discovered:\n' >&2
  printf '  %s\n' "${discovered[@]}" >&2
  exit 1
fi

policy=k8s/bases/infrastructure/cluster-policies/best-practices/disallow-floating-image-tags.yaml
yq -e '.kind == "ValidatingPolicy" and .metadata.name == "disallow-floating-image-tags"' "$policy" >/dev/null

# KSail discovers policies across the source tree. Put the enforcing copy in
# its own unreferenced kustomization and leave the admission policy as authored.
ci_policy_dir=$(mktemp -d k8s/ci-image-policy.XXXXXXXX)
trap 'rm -rf -- "$ci_policy_dir"' EXIT
yq '.metadata.name = "ci-disallow-floating-image-tags" | .spec.validationActions = ["Deny"]' \
  "$policy" >"$ci_policy_dir/policy.yaml"
cat >"$ci_policy_dir/kustomization.yaml" <<'YAML'
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
  - policy.yaml
YAML

for config in "${configs[@]}"; do
  # CI selects its own policy evaluation independently of cluster admission.
  ksail --config "$config" workload validate --require-flux-workloads --kyverno-policies=true
done
