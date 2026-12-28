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
output=$(mktemp)
ci_policy_dir=$(mktemp -d k8s/ci-image-policy.XXXXXXXX)
trap 'rm -rf -- "$ci_policy_dir" "$output"' EXIT
yq '.metadata.name = "ci-disallow-floating-image-tags" | .spec.validationActions = ["Deny"]' \
  "$policy" >"$ci_policy_dir/policy.yaml"
cat >"$ci_policy_dir/kustomization.yaml" <<'YAML'
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
  - policy.yaml
YAML

# KSail downloads the schemas it has not saved yet, and one download that still fails after its own
# three attempts fails the whole run. That dropped good changes from the merge queue (#5012), so
# only that failure is tried again. Schemas that did arrive are saved, so each run asks for fewer.
attempts=3
validate() {
  local config=$1 attempt status
  for ((attempt = 1; ; attempt++)); do
    status=0
    # CI selects its own policy evaluation independently of cluster admission.
    ksail --config "$config" workload validate --require-flux-workloads --kyverno-policies=true \
      2>&1 | tee "$output" || status=$?
    if ((status == 0 || attempt == attempts)) ||
      ! grep -qE 'failed downloading schema .* giving up after [0-9]+ attempt' "$output"; then
      return "$status"
    fi
    printf 'A schema download failed. Validating %s again in %s seconds (run %s of %s).\n' \
      "$config" "$((attempt * 15))" "$((attempt + 1))" "$attempts" >&2
    sleep "$((attempt * 15))"
  done
}

for config in "${configs[@]}"; do
  validate "$config"
done
