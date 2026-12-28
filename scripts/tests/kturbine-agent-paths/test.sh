#!/usr/bin/env bash
# Shows in a throwaway cluster that KTurbine reaches its own agents in kagent and nothing else there.
#
# It applies the two network policies production uses, as rendered from this repository. The controller
# is a stand-in that answers every path, so each refusal comes from the policies. That kagent refuses
# another agent's task at an agent's own address is covered by kagent's own tests
# (go/core/internal/a2agateway, TestGatewayTaskRoutingAndAgentIsolation).
#
# Needs Docker, kubectl, yq and KSail. It makes the cluster and deletes it again.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")"
root="$(cd ../../.. && pwd)"
kubeconfig="${PWD}/cluster/kubeconfig"
work="$(mktemp -d)"
trap '(cd cluster && ksail cluster delete --force --kubeconfig "${kubeconfig}") || true; rm -rf "${work}"' EXIT

# With its own kubeconfig on every call, it can never touch another cluster.
k() { (cd cluster && ksail workload "$@" --kubeconfig "${kubeconfig}" --context kind-kturbine-paths); }

# Start a caller with a name and a label, and keep its answers in a file of that name.
ask() {
  local state=''
  sed -e "s/NAME/$1/" -e "s/LABEL/$2/" caller.yaml >"${work}/$1.yaml"
  k apply -f "${work}/$1.yaml"
  for _ in $(seq 90); do
    state="$(k get pod "$1" -n kturbine -o 'jsonpath={.status.phase}')"
    case "${state}" in Succeeded | Failed) break ;; esac
    sleep 2
  done
  k logs "$1" -n kturbine | grep -E '^([0-9]{3} |end$)' >"${work}/$1"
  printf '== %s (%s)\n' "$1" "${state}"
  cat "${work}/$1"
  [[ "${state}" == Succeeded && "$(tail -n 1 "${work}/$1")" == end ]]
}

kubectl kustomize "${root}/k8s/providers/hetzner/infrastructure" | yq '
  select(.kind == "CiliumNetworkPolicy" and
    ((.metadata.namespace == "kagent" and .metadata.name == "allow-kagent") or
     (.metadata.namespace == "kturbine" and .metadata.name == "allow-kturbine")))' >"${work}/policies.yaml"
[[ "$(grep -c '^kind: CiliumNetworkPolicy$' "${work}/policies.yaml")" == 2 ]]
calls="$(yq -r 'select(.kind == "ConfigMap") | .data.calls' pods.yaml | grep -c .)"

(cd cluster && ksail cluster create --kubeconfig "${kubeconfig}")
for namespace in kagent kturbine; do
  printf 'apiVersion: v1\nkind: Namespace\nmetadata:\n  name: %s\n---\n' "${namespace}"
done >"${work}/namespaces.yaml"
k apply -f "${work}/namespaces.yaml"
k apply -f "${PWD}/pods.yaml"
k wait --for=condition=Ready pod/controller -n kagent --timeout=180s

# First without the policies: a call that fails now would prove nothing when it fails later. The server
# answers the path that climbs out with a redirect, so that one arrives too. In a new cluster the address of
# a service can need a moment, so this one is asked again until every call arrives.
arrived=0
for try in $(seq 6); do
  ask "open-${try}" kturbine
  arrived="$(grep -cE '^(200|301) ' "${work}/open-${try}" || true)"
  [[ "${arrived}" == "${calls}" ]] && break
  sleep 10
done
[[ "${arrived}" == "${calls}" ]]

k apply -f "${work}/policies.yaml"
# New rules need a moment to reach the node.
sleep 20
ask ruled kturbine
[[ "$(grep '^200 ' "${work}/ruled")" == '200 POST /agents/agentic-engineer/kturbine-claude-low
200 POST /agents/agentic-engineer/kturbine-claude-medium
200 POST /agents/agentic-engineer/kturbine-claude-closed-low
200 POST /agents/agentic-engineer/kturbine-claude-closed-medium' ]]
# Cilium answers a path with an encoded slash with a redirect to the plain one, which it judges again.
# So that call never arrives either.
[[ "$(grep '^307 ' "${work}/ruled")" == '307 POST /agents/agentic-engineer/kturbine-claude-low%2F
307 POST /agents/agentic-engineer%2Fkturbine-claude-low' ]]
[[ "$(grep -c '^403 ' "${work}/ruled")" == "$((calls - 6))" ]]

# Another Pod of the engine's namespace reaches nothing in kagent.
ask stranger nobody
[[ "$(grep -c '^000 ' "${work}/stranger")" == "${calls}" ]]
echo 'PASS: KTurbine reaches its own agents only'
