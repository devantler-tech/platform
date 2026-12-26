#!/usr/bin/env bash
set -euo pipefail

# Pins the exact scope, patch shape and least-privilege grants of the policy
# that adds the two C-0211 fields to Longhorn's existing controllers (#3946,
# #3918).

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
readonly repo_root
readonly infrastructure="${repo_root}/k8s/providers/hetzner/infrastructure"
readonly policy="${infrastructure}/cluster-policies/add-existing-longhorn-baseline-context.yaml"
readonly fixtures="${repo_root}/tests/add-existing-longhorn-baseline-context"

# Fail closed. On bash 3.2 a `set -e` abort runs the EXIT trap with $? already
# 0, so a trap that only cleans up turns an aborted run into a green one.
completed=0
work="$(mktemp -d)"
cleanup() {
  rm -rf "${work}"
  if [[ "${completed}" != 1 ]]; then
    printf 'FAIL: aborted before completion\n' >&2
    exit 1
  fi
}
trap cleanup EXIT

fail() {
  printf 'FAIL: %s\n' "$1" >&2
  exit 1
}

grep -Fq 'cluster-policies/add-existing-longhorn-baseline-context.yaml' "${infrastructure}/kustomization.yaml" ||
  fail 'the prod infrastructure layer must deploy the policy'

# --- Scope: never reach beyond the named controllers -----------------------
readonly expected_scope='{"namespaceSelector":{"matchLabels":{"kubernetes.io/metadata.name":"longhorn-system"}},"resourceRules":[{"apiGroups":["apps"],"apiVersions":["v1"],"operations":["CREATE","UPDATE"],"resources":["deployments"],"resourceNames":["csi-attacher","csi-provisioner","csi-resizer","csi-snapshotter"]},{"apiGroups":["apps"],"apiVersions":["v1"],"operations":["CREATE","UPDATE"],"resources":["daemonsets"],"resourceNames":["longhorn-csi-plugin","engine-image-ei-493e04e7"]}]}'
[[ "$(yq -o=json -I=0 '.spec.matchConstraints' "${policy}")" == "${expected_scope}" ]] ||
  fail 'the policy must match exactly the named longhorn-system controllers'
[[ "$(yq -o=json -I=0 '.spec.evaluation.mutateExisting' "${policy}")" == '{"enabled":true}' ]] ||
  fail 'the policy must run against the already-created controllers'
[[ "$(yq '.spec.targetMatchConstraints' "${policy}")" == 'null' ]] ||
  fail 'the existing controllers must be selected by the same match'
[[ "$(yq '.spec.failurePolicy' "${policy}")" == 'Ignore' ]] ||
  fail 'the policy must fail open so a Kyverno outage cannot block Longhorn reconciliation'

# --- Shape: only add, and never a privilege, user or group field -----------
expressions="$(yq '[.spec.variables[].expression, .spec.mutations[].jsonPatch.expression] | join("\n")' "${policy}")"
[[ "$(grep -oE 'op: "[a-z]+"' <<<"${expressions}" | sort -u)" == 'op: "add"' ]] ||
  fail 'the policy must only add fields, never remove or replace one'
[[ "$(yq '[.spec.mutations[].patchType] | join(",")' "${policy}")" == 'JSONPatch' ]] ||
  fail 'the policy must carry one JSON Patch mutation'
if grep -Eq 'runAsUser|runAsGroup|runAsNonRoot|fsGroup[^C]|privileged|allowPrivilegeEscalation|capabilities' <<<"${expressions}"; then
  fail 'the policy must never supply a privilege, user or group field'
fi

# --- Behaviour: every controller, compared whole ---------------------------
# Prints each controller from the given files as one canonical JSON line.
controllers() {
  yq -N -o=json -I=0 'select(.kind == "Deployment" or .kind == "DaemonSet")' "$@" | jq -cS . | sort
}
apply() { # <resources> <out>
  mkdir "$2"
  if ! kyverno apply "${policy}" --resource "$1" --output "$2" --remove-color >"$2.log" 2>&1; then
    sed -n '1,80p' "$2.log" >&2
    fail 'kyverno apply must evaluate the policy'
  fi
  controllers "$2"/*.yaml >"$2.json"
}
controllers "${fixtures}/resources.yaml" >"${work}/before.json"
controllers "${fixtures}/expected.yaml" >"${work}/expected.json"
apply "${fixtures}/resources.yaml" "${work}/after"
diff "${work}/expected.json" "${work}/after.json" ||
  fail 'the policy must produce exactly the expected controllers'

# The expected file itself: five controllers change. csi-resizer already has
# both, and every near miss stays as it was.
changed="$(comm -13 "${work}/before.json" "${work}/expected.json" | jq -r '.metadata.namespace + "/" + .metadata.name' | sort | paste -sd, -)"
[[ "${changed}" == 'longhorn-system/csi-attacher,longhorn-system/csi-provisioner,longhorn-system/csi-snapshotter,longhorn-system/engine-image-ei-493e04e7,longhorn-system/longhorn-csi-plugin' ]] ||
  fail "unexpected set of changed controllers: ${changed}"

# Convergence: a second pass changes nothing.
{
  yq 'select(.kind == "Namespace")' "${fixtures}/resources.yaml"
  printf -- '---\n'
  cat "${fixtures}/expected.yaml"
} >"${work}/again.yaml"
apply "${work}/again.yaml" "${work}/again"
diff "${work}/expected.json" "${work}/again.json" ||
  fail 'a controller that has both fields must not be patched again'

# --- Grants: namespaced, pinned by name, no cluster-wide writes ------------
kubectl kustomize "${infrastructure}/controllers/longhorn" >"${work}/rendered.yaml" ||
  fail 'the Longhorn controller layer must render'
cluster_writers="$(yq -r '
  select(.kind == "ClusterRole")
  | select([.rules[]?
      | select([.apiGroups[]? | select(test("^(apps|\\*)$"))] | length > 0)
      | select([.resources[]? | select(test("^(deployments|daemonsets|\\*)$"))] | length > 0)
      | select([.verbs[]? | select(test("^(create|delete|deletecollection|patch|update|\\*)$"))] | length > 0)
    ] | length > 0)
  | .metadata.name
' "${work}/rendered.yaml")" || fail 'the rendered cluster roles must be readable'
[[ -z "${cluster_writers}" ]] ||
  fail 'the Longhorn layer must not grant Kyverno cluster-wide controller writes'

yq -N -o=json -I=0 'select(.kind == "Role" or .kind == "RoleBinding")' "${work}/rendered.yaml" >"${work}/grants.json"
check_grant() { # <name> <resource> <comma-separated object names>
  local grant="kyverno:background-controller:$1"
  jq -es --arg grant "${grant}" --arg resource "$2" --arg names "$3" '
    map(select(.kind == "Role" and .metadata.name == $grant)) | length == 1 and (.[0] |
      .metadata.namespace == "longhorn-system" and (.rules | length) == 1 and (.rules[0] |
        .apiGroups == ["apps"] and .resources == [$resource] and
        ((.resourceNames // []) | sort) == ($names | split(",")) and
        (.verbs | sort) == ["get", "patch", "update"]))' "${work}/grants.json" >/dev/null ||
    fail "the Role ${grant} must grant get, patch and update on exactly $3"
  jq -es --arg grant "${grant}" '
    map(select(.kind == "RoleBinding" and .metadata.name == $grant)) | length == 1 and (.[0] |
      .metadata.namespace == "longhorn-system" and .roleRef.kind == "Role" and .roleRef.name == $grant and
      (.subjects | map([.kind, .namespace, .name])) == [["ServiceAccount", "kyverno", "kyverno-background-controller"]])' \
    "${work}/grants.json" >/dev/null ||
    fail "the RoleBinding ${grant} must bind only the Kyverno background controller"
}
check_grant mutate-csi-sidecars deployments csi-attacher,csi-provisioner,csi-resizer,csi-snapshotter
check_grant mutate-longhorn-csi-plugin daemonsets longhorn-csi-plugin
check_grant mutate-longhorn-engine-image daemonsets engine-image-ei-493e04e7

grep -Fq 'bash scripts/tests/test-add-existing-longhorn-baseline-context.sh' "${repo_root}/.github/workflows/ci.yaml" ||
  fail 'CI must execute this test'

completed=1
echo 'The Longhorn baseline-context policy is exact, additive, convergent, and uses pinned grants.'
