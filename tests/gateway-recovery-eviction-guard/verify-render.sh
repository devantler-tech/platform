#!/usr/bin/env bash
# Verify the offline eviction policy and its lookup paths, then check production renders.
set -euo pipefail

fixture="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
root="$(cd "${fixture}/../.." && pwd)"
policy=bind-gateway-recovery-eviction-owner
export KUBECONFIG=/dev/null

fail() {
  printf 'FAIL: %s\n' "$1" >&2
  exit 1
}

rendered="$(kubectl kustomize "${fixture}/overlay")"
yq ea -o=json '[.]' <<<"${rendered}" |
  jq -e --arg policy "${policy}" '
    length == 1 and (.[0] |
      .kind == "ClusterPolicy" and .metadata.name == $policy and
      .spec.background == false and .spec.webhookConfiguration.failurePolicy == "Fail" and
      (.spec.rules | length) == 1 and
      (.spec.rules[0] |
        keys == ["context", "match", "name", "validate"] and .validate.failureAction == "Enforce" and
        .match.any == [{
          resources: {kinds: ["Pod/eviction"], operations: ["CREATE"], namespaces: ["kube-system"]},
          subjects: [{kind: "ServiceAccount", name: "gateway-controller-recovery", namespace: "kube-system"}]
        }] and
        [.context[] | select(.apiCall) | [.name, (.apiCall.method // "GET"), .apiCall.default]] ==
          [["targetPod", "GET", {}], ["replicaSet", "GET", {}], ["operatorDeployment", "GET", {}]]))' >/dev/null ||
  fail 'the opt-in must render one fail-closed validating policy with three read-only lookups'

lookup_path() {
  LOOKUP="$1" yq -er '.spec.rules[0].context[] | select(.name == strenv(LOOKUP)) | .apiCall.urlPath' <<<"${rendered}"
}

assert_name_lookup() {
  local lookup="$1" prefix="$2" data="$3" expected="$4" path expression name
  path="$(lookup_path "${lookup}")"
  [[ "${path}" == "${prefix}{{ "*" }}" ]] || fail "${lookup} does not read the intended API collection"
  expression="${path#"${prefix}{{ "}"
  expression="${expression%" }}"}"
  name="$(kyverno jp query -c "${expression}" <<<"${data}" |
    awk 'found {print} /^# / {found = 1}' | jq -er 'strings')"
  [[ "${name}" == "${expected}" ]] || fail "${lookup} does not bind to the expected name"
}

assert_name_lookup targetPod /api/v1/namespaces/kube-system/pods/ \
  '{"request":{"name":"admission-target","object":{"metadata":{"name":"body-name"}}}}' admission-target
assert_name_lookup targetPod /api/v1/namespaces/kube-system/pods/ '{"request":{}}' _invalid
assert_name_lookup replicaSet /apis/apps/v1/namespaces/kube-system/replicasets/ \
  '{"podControllers":[{"name":"controlling-replicaset"}]}' controlling-replicaset
assert_name_lookup replicaSet /apis/apps/v1/namespaces/kube-system/replicasets/ '{"podControllers":[]}' _invalid
[[ "$(lookup_path operatorDeployment)" == /apis/apps/v1/namespaces/kube-system/deployments/cilium-operator ]] ||
  fail 'the lookup must read the fixed Cilium operator Deployment'

for overlay in k8s/clusters/prod k8s/clusters/prod/bootstrap k8s/providers/hetzner/bootstrap \
  k8s/providers/hetzner/infrastructure k8s/providers/hetzner/infrastructure/controllers k8s/providers/hetzner/apps; do
  kubectl kustomize "${root}/${overlay}" | POLICY="${policy}" yq ea -e '[select(.metadata.name == strenv(POLICY))] | length == 0' >/dev/null ||
    fail "${overlay} did not render or includes the proof policy"
done

printf 'PASS: scoped opt-in policy, lookup paths, and no production activation\n'
