#!/usr/bin/env bash
# Pins what the three namespace-default policies give a namespace, which
# namespaces they leave alone, and that deleting a policy never deletes what it
# generated: those objects include the default-deny network policies (#4999).
#
# `kyverno test` has no row for a namespace that a generate rule leaves alone, so
# this compares everything the Kyverno CLI generates.

set -euo pipefail

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
readonly root_dir
work="$(mktemp -d)"
readonly work
trap 'rm -rf "${work}"' EXIT

fail() {
  printf 'FAIL: %s\n' "$1" >&2
  exit 1
}

# Reads YAML documents and prints one sorted line per object, without the other metadata
# that Kyverno adds.
objects() {
  yq -o=json -I=0 'select(.kind != null)' | jq -cS '{kind, apiVersion, namespace: .metadata.namespace, name: .metadata.name, spec,
    labels: (.metadata.labels // {} | {"generate.kyverno.io/policy-namespace", "generate.kyverno.io/rule-name"})}' | LC_ALL=C sort
}

# True when no generated object goes away with the policy. Reads the policy as JSON.
keeps_objects() {
  jq -e '
    if .kind == "GeneratingPolicy" then .spec.evaluation.orphanDownstreamOnPolicyDelete.enabled == true
    else [.spec.rules[] | .generate.orphanDownstreamOnPolicyDelete == true] | length > 0 and all end
  ' >/dev/null
}

# Negative controls: one rule that deletes its objects must be enough to fail.
for losing in \
  '{"kind":"ClusterPolicy","spec":{"rules":[]}}' \
  '{"kind":"ClusterPolicy","spec":{"rules":[{"generate":{"orphanDownstreamOnPolicyDelete":true}},{"generate":{}}]}}' \
  '{"kind":"GeneratingPolicy","spec":{"evaluation":{"synchronize":{"enabled":true}}}}'; do
  ! keeps_objects <<<"${losing}" || fail "the check accepted a policy that deletes its objects: ${losing}"
done

rendered="$(kubectl kustomize "${root_dir}/k8s/bases/infrastructure/cluster-policies")"

check() {
  local policy="$1" kinds="$2" namespace expected generated
  shift 2
  yq "select(.kind == \"*Policy\" and .metadata.name == \"${policy}\")" <<<"${rendered}" >"${work}/policy.yaml"
  [[ "$(yq ea '[select(.kind != null)] | length' "${work}/policy.yaml")" == 1 ]] || fail "${policy}: the bundle must hold exactly one policy with this name"
  yq -o=json -I=0 '.' "${work}/policy.yaml" | keeps_objects || fail "${policy}: every rule must keep its objects when the policy is deleted"

  : >"${work}/namespaces.yaml"
  for namespace in team-a "$@"; do
    printf -- '---\napiVersion: v1\nkind: Namespace\nmetadata:\n  name: %s\n  labels:\n    kubernetes.io/metadata.name: %s\n' "${namespace}" "${namespace}" >>"${work}/namespaces.yaml"
  done
  rm -rf "${work}/generated"
  kyverno apply "${work}/policy.yaml" --resource "${work}/namespaces.yaml" -o "${work}/generated" >"${work}/log" 2>&1 ||
    {
      cat "${work}/log" >&2
      fail "${policy}: kyverno apply failed"
    }
  generated="$(cat "${work}"/generated/*.yaml | objects)"
  expected="$(yq "select(.kind == (\"${kinds}\" | split(\",\") | .[]))" "${root_dir}/scripts/tests/namespace-defaults/expected.yaml" | objects)"
  [[ -n "${expected}" ]] || fail "${policy}: no expected objects"
  diff <(printf '%s\n' "${expected}") <(printf '%s\n' "${generated}") >&2 ||
    fail "${policy}: team-a must get exactly the expected objects, and $* none (< expected, > generated)"
}

system=(kube-system kube-public kube-node-lease)
check add-default-deny CiliumNetworkPolicy,NetworkPolicy "${system[@]}"
check add-default-limitrange LimitRange "${system[@]}" flux-system longhorn-system
check add-ns-quota ResourceQuota "${system[@]}" flux-system observability longhorn-system velero

echo 'PASS: namespaces get the expected defaults, and deleting a policy keeps them.'
