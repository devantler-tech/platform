#!/usr/bin/env bash
# Prove that a kagent run reaches only what it needs of kagent's controller.
#
# Runs reach the controller through Substrate's egress gateway. This checks the one rule of kagent's
# network policy that admits the gateway: the controller's port, POST, and the services a run calls.
# It runs the rule's own pattern against what must and what must not match, and checks that no other
# rule of the namespace admits the gateway or more than it should.
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
# Print one failure reason and stop.
fail() {
  printf 'FAIL: kagent gateway paths: %s\n' "$1" >&2
  exit 1
}
for tool in jq kubectl yq; do
  command -v "${tool}" >/dev/null || fail "${tool} is required"
done
work="$(mktemp -d)"
trap 'rm -rf "${work}"' EXIT
kubectl kustomize "${root}/k8s/bases/infrastructure/kagent" >"${work}/rendered.yaml"

# Every network policy of the namespace as JSON lines, with what its ingress admits.
policies="$(yq -o=json -I=0 'select((.kind == "CiliumNetworkPolicy" or .kind == "NetworkPolicy") and .metadata.namespace == "kagent")' "${work}/rendered.yaml")"
[[ -n "${policies}" ]] || fail 'the namespace has no network policy'
if jq -e 'select(.kind == "NetworkPolicy")' <<<"${policies}" >/dev/null; then
  fail 'a NetworkPolicy would be added to these rules'
fi
# The rules that could admit a pod of Substrate's namespace: they name it, or no namespace at all.
admitting="$(jq -c '.spec | ((.ingress // []) + [(.specs // [])[].ingress // [] | .[]])[] | select(
  ((.fromEndpoints // []) | any((.matchLabels["k8s:io.kubernetes.pod.namespace"] // "any") as $n | $n == "any" or $n == "ate-system"))
  or has("fromEntities") or has("fromCIDR") or has("fromCIDRSet")
  or ((has("fromEndpoints") or has("fromEntities") or has("fromCIDR") or has("fromCIDRSet")) | not))' <<<"${policies}")"
[[ "$(jq -s 'length' <<<"${admitting}")" == 1 ]] || fail "not exactly one rule admits the gateway: ${admitting}"
jq -e '(keys == ["fromEndpoints", "toPorts"])
  and .fromEndpoints == [{"matchLabels": {"app": "atenet-egress", "k8s:io.kubernetes.pod.namespace": "ate-system"}}]
  and (.toPorts | length == 1) and .toPorts[0].ports == [{"port": "8083", "protocol": "TCP"}]
  and (.toPorts[0].rules | keys == ["http"]) and (.toPorts[0].rules.http | length == 1)
  and (.toPorts[0].rules.http[0] | keys == ["method", "path"])' <<<"${admitting}" >/dev/null ||
  fail "the gateway's rule admits another peer, port or request: ${admitting}"
method="$(jq -r '.toPorts[0].rules.http[0].method' <<<"${admitting}")"
path="$(jq -r '.toPorts[0].rules.http[0].path' <<<"${admitting}")"
[[ "${method}" == '^POST$' ]] || fail "another method is admitted: ${method}"
[[ "${path}" == ^* && "${path}" == *'$' ]] || fail "the path is not anchored: ${path}"
for needed in BootstrapService/GetBootstrapConfig TaskStoreService/CreateTask TaskStoreService/UpdateTask TaskStoreService/GetTask TaskStoreService/ListTasks TaskStoreService/SettleTask; do
  grep -Eqx -- "${path}" <<<"/kagent.runtime.v1.${needed}" || fail "a run may not call ${needed}"
done
for refused in /kagent.api.v1.AgentService/UpdateAgent /kagent.api.v1.EgressPolicyService/UpdateEgressPolicy \
  /kagent.api.v1.ScheduledRunService/TriggerScheduledRun /kagent.runtime.v1.MemoryService/Delete \
  /grpc.reflection.v1.ServerReflection/ServerReflectionInfo /api/a2a/agentic-engineer/agentic-engineer / \
  /kagent.runtime.v1.TaskStoreService/../kagent.api.v1.AgentService/UpdateAgent \
  /kagent.runtime.v1.TaskStoreService/UpdateTask/kagent.api.v1.AgentService/UpdateAgent \
  '/kagent.runtime.v1.TaskStoreService/UpdateTask?x=/kagent.api.v1.AgentService/UpdateAgent' \
  /kagent.runtime.v1.TaskStoreService/ /kagentXruntime.v1.TaskStoreService/UpdateTask \
  /kagent.runtime.v1.TaskStoreService%2F..%2Fx //kagent.runtime.v1.TaskStoreService/UpdateTask; do
  if grep -Eqx -- "${path}" <<<"${refused}"; then fail "a run may call ${refused}"; fi
done
printf 'PASS: kagent gateway paths\n'
