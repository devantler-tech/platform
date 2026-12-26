#!/usr/bin/env bash
set -euo pipefail

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
repo_root="$(cd "${script_dir}/../.." && pwd)"
readonly script_dir repo_root
readonly policies_dir="${repo_root}/k8s/providers/hetzner/infrastructure/cluster-policies"
readonly policy="${policies_dir}/remove-longhorn-registrar-prestop.yaml"
readonly longhorn_dir="${repo_root}/k8s/providers/hetzner/infrastructure/controllers/longhorn"
readonly helm_release="${longhorn_dir}/helm-release.yaml"
readonly fixtures="${repo_root}/tests/longhorn-registrar-prestop/resources.yaml"
readonly grant_name="kyverno:background-controller:mutate-longhorn-csi-plugin"
readonly expected_chart_version="1.13.0"

fail() {
  printf 'FAIL: %s\n' "$1" >&2
  exit 1
}

[[ -f "${policy}" ]] || fail 'the exact policy must exist'

# This workaround is intentionally coupled to the upstream Longhorn release
# whose generated DaemonSet carries the impossible /bin/sh hook. A chart bump
# must re-evaluate whether upstream fixed it instead of retaining stale mutation.
[[ "$(yq -r '.spec.chart.spec.version' "${helm_release}")" == "${expected_chart_version}" ]] ||
  fail "the workaround must be re-evaluated before changing Longhorn ${expected_chart_version}"
[[ "$(yq -r '.metadata.annotations."platform.devantler.tech/longhorn-chart-version"' "${policy}")" == "${expected_chart_version}" ]] ||
  fail 'the policy must declare the reviewed Longhorn chart version'

readonly expected_scope='{"namespaceSelector":{"matchLabels":{"kubernetes.io/metadata.name":"longhorn-system"}},"resourceRules":[{"apiGroups":["apps"],"apiVersions":["v1"],"operations":["CREATE","UPDATE"],"resources":["daemonsets"],"resourceNames":["longhorn-csi-plugin"]}]}'
[[ "$(yq -o=json -I=0 '.spec.matchConstraints' "${policy}")" == "${expected_scope}" ]] ||
  fail 'the policy must match only longhorn-system/DaemonSet/longhorn-csi-plugin'
[[ "$(yq -o=json -I=0 '.spec.evaluation.mutateExisting' "${policy}")" == '{"enabled":true}' ]] ||
  fail 'the policy must run against the existing DaemonSet'
[[ "$(yq -r '.spec.targetMatchConstraints' "${policy}")" == 'null' ]] ||
  fail 'the existing DaemonSet must be selected by the same match'
[[ "$(yq -r '.spec.failurePolicy' "${policy}")" == 'Ignore' ]] ||
  fail 'the policy must fail open so a Kyverno outage cannot block Longhorn reconciliation'
[[ "$(yq -r '.spec.mutations[].jsonPatch.expression' "${policy}" | grep -oE 'op: "[a-z]+"')" == 'op: "remove"' ]] ||
  fail 'the policy must carry exactly one operation, a removal'

out_dir="$(mktemp -d)"
trap 'rm -rf "${out_dir}"' EXIT
if ! kyverno apply "${policy}" --resource "${fixtures}" --output "${out_dir}" --remove-color >"${out_dir}/apply.log" 2>&1; then
  sed -n '1,80p' "${out_dir}/apply.log" >&2
  fail 'kyverno apply must evaluate the policy'
fi

query_daemonset() {
  local namespace="$1" name="$2" expression="$3"
  local value
  value="$(yq -r ea "select(.kind == \"DaemonSet\" and .metadata.namespace == \"${namespace}\" and .metadata.name == \"${name}\") | ${expression}" "${out_dir}"/*.yaml)"
  [[ -n "${value}" ]] || fail "rendered DaemonSet ${namespace}/${name} must be present"
  printf '%s\n' "${value}"
}

[[ "$(query_daemonset longhorn-system longhorn-csi-plugin '(.spec.template.spec.containers[] | select(.name == "node-driver-registrar") | .lifecycle.preStop)')" == 'null' ]] ||
  fail 'the generated Longhorn registrar pre-stop hook must be absent after mutation'
[[ "$(query_daemonset longhorn-system longhorn-csi-plugin '(.spec.template.spec.containers[] | select(.name == "longhorn-csi-plugin") | .lifecycle.preStop.exec.command | join(" "))')" == '/bin/sh -c rm -f /csi//*' ]] ||
  fail 'the valid Longhorn manager pre-stop hook must remain unchanged'
[[ "$(query_daemonset tenant-control longhorn-csi-plugin '(.spec.template.spec.containers[] | select(.name == "node-driver-registrar") | .lifecycle.preStop.exec.command | join(" "))')" == '/bin/sh -c keep-wrong-namespace' ]] ||
  fail 'the same DaemonSet name in another namespace must remain unchanged'
[[ "$(query_daemonset longhorn-system unrelated-csi-plugin '(.spec.template.spec.containers[] | select(.name == "node-driver-registrar") | .lifecycle.preStop.exec.command | join(" "))')" == '/bin/sh -c keep-wrong-name' ]] ||
  fail 'another DaemonSet in longhorn-system must remain unchanged'

rendered="$(mktemp)"
trap 'rm -rf "${out_dir}"; rm -f "${rendered}"' EXIT
kubectl kustomize "${longhorn_dir}" >"${rendered}" || fail 'the Longhorn controller layer must render'

cluster_writers="$(yq -r '
  select(.kind == "ClusterRole")
  | select([.rules[]?
      | select([.apiGroups[]? | select(test("^(apps|\\*)$"))] | length > 0)
      | select([.resources[]? | select(test("^(daemonsets|\\*)$"))] | length > 0)
      | select([.verbs[]? | select(test("^(create|delete|deletecollection|patch|update|\\*)$"))] | length > 0)
    ] | length > 0)
  | .metadata.name
' "${rendered}")" || fail 'the rendered cluster roles must be readable'
[[ -z "${cluster_writers}" ]] ||
  fail 'the Longhorn layer must not grant Kyverno cluster-wide DaemonSet writes'

[[ "$(yq -r "select(.kind == \"Role\" and .metadata.name == \"${grant_name}\") | .metadata.namespace" "${rendered}")" == 'longhorn-system' ]] ||
  fail 'the background mutation grant must be a namespaced Longhorn Role'
[[ "$(yq -r "select(.kind == \"Role\" and .metadata.name == \"${grant_name}\") | .rules[0].apiGroups | join(\",\")" "${rendered}")" == 'apps' ]] ||
  fail 'the mutation Role must grant only the apps API group'
[[ "$(yq -r "select(.kind == \"Role\" and .metadata.name == \"${grant_name}\") | .rules[0].resources | join(\",\")" "${rendered}")" == 'daemonsets' ]] ||
  fail 'the mutation Role must grant only DaemonSets'
[[ "$(yq -r "select(.kind == \"Role\" and .metadata.name == \"${grant_name}\") | .rules[0].resourceNames | join(\",\")" "${rendered}")" == 'longhorn-csi-plugin' ]] ||
  fail 'the mutation Role must grant only the generated Longhorn CSI DaemonSet'
[[ "$(yq -r "select(.kind == \"Role\" and .metadata.name == \"${grant_name}\") | .rules[0].verbs | sort | join(\",\")" "${rendered}")" == 'get,patch,update' ]] ||
  fail 'the mutation Role must grant only get, patch, and update'
[[ "$(yq -r "select(.kind == \"RoleBinding\" and .metadata.name == \"${grant_name}\") | .roleRef.kind + \":\" + .roleRef.name" "${rendered}")" == "Role:${grant_name}" ]] ||
  fail 'the RoleBinding must reference the namespaced mutation Role'
[[ "$(yq -r "select(.kind == \"RoleBinding\" and .metadata.name == \"${grant_name}\") | .subjects | length" "${rendered}")" == '1' ]] ||
  fail 'the RoleBinding must have exactly one subject'
[[ "$(yq -r "select(.kind == \"RoleBinding\" and .metadata.name == \"${grant_name}\") | .subjects[0] | .kind + \":\" + .namespace + \":\" + .name" "${rendered}")" == 'ServiceAccount:kyverno:kyverno-background-controller' ]] ||
  fail 'the RoleBinding must bind only the Kyverno background controller'

grep -Fq 'scripts/tests/test-longhorn-registrar-prestop-policy.sh' "${repo_root}/.github/workflows/ci.yaml" ||
  fail 'CI must execute the Longhorn registrar regression test'

echo 'Longhorn registrar hook removal is exact, version-coupled, least-privilege, and preserves near misses.'
